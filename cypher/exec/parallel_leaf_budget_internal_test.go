package exec

// parallel_leaf_budget_internal_test.go — white-box gates for the morsel leaves'
// governor registration (rmp #2125), their budget-1 serial plan and their
// once-per-worker sub-plan (rmp #2209), and the aggregate leaf's column-major
// consumption (rmp #2208).
//
// White-box (package exec) because the obligations are about WHEN the leaves touch
// the governor and HOW often they build a sub-plan, neither of which shows in the
// rows they emit.

import (
	"context"
	"runtime"
	"sort"
	"sync/atomic"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// leafWalker yields ids [0,n). onWalk, when set, runs once at the first id, while
// the leaf is collecting its input. serial, when set, makes it a [serialPlanner].
type leafWalker struct {
	n       int
	walks   int
	visited int // ids handed to the walk callback, summed over walks
	onWalk  func()
}

func (w *leafWalker) WalkNodeIDs(fn func(graph.NodeID) bool) {
	w.walks++
	for i := 0; i < w.n; i++ {
		if i == 0 && w.onWalk != nil {
			w.onWalk()
		}
		w.visited++
		if !fn(graph.NodeID(i)) {
			return
		}
	}
}

// serialLeafWalker is a leafWalker whose serial plan emits the single marker row
// {-1}, a row no morsel path can produce, so a test can tell which path ran.
type serialLeafWalker struct {
	*leafWalker
	built int
}

func (w *serialLeafWalker) SerialPlan() (Operator, error) {
	w.built++
	return NewStaticRows([]Row{{expr.IntegerValue(-1)}}), nil
}

// idRowSub is a morsel sub-plan emitting one row {id, id} per morsel id — two
// columns, so an aggregate can read a count and a max argument. Wrapped in
// rebindIDRowSub it implements [morselRebinder].
type idRowSub struct {
	ids    []graph.NodeID
	i      int
	closes *atomic.Int64
}

func (s *idRowSub) Init(context.Context) error { s.i = 0; return nil }
func (s *idRowSub) Next(out *Row) (bool, error) {
	if s.i >= len(s.ids) {
		return false, nil
	}
	v := expr.IntegerValue(int64(s.ids[s.i]))
	*out = Row{v, v}
	s.i++
	return true, nil
}
func (s *idRowSub) Close() error { s.closes.Add(1); return nil }

type rebindIDRowSub struct{ *idRowSub }

func (s rebindIDRowSub) RebindMorsel(ids []graph.NodeID) { s.ids = ids }

// idRowFactory returns a factory over idRowSub that counts its builds and closes.
func idRowFactory(rebind bool, builds, closes *atomic.Int64) func([]graph.NodeID) (Operator, error) {
	return func(ids []graph.NodeID) (Operator, error) {
		builds.Add(1)
		sub := &idRowSub{ids: ids, closes: closes}
		if rebind {
			return rebindIDRowSub{sub}, nil
		}
		return sub, nil
	}
}

// leafCase builds one of the three morsel leaves over w with gov.
type leafCase struct {
	name  string
	build func(w nodeWalker, gov *ParallelGovernor) Operator
}

func leafCases() []leafCase {
	var b, c atomic.Int64
	return []leafCase{
		{"project", func(w nodeWalker, gov *ParallelGovernor) Operator {
			return NewParallelScanProject(w, idRowFactory(true, &b, &c), 2, gov)
		}},
		{"count", func(w nodeWalker, gov *ParallelGovernor) Operator {
			return NewParallelCountScan(w, 2, gov)
		}},
		{"aggregate", func(w nodeWalker, gov *ParallelGovernor) Operator {
			return NewParallelAggregateScan(w, AggInputFactory(idRowFactory(true, &b, &c)), 0, []AggReducerKind{ReduceCount}, 2, gov)
		}},
	}
}

// TestParallelLeaves_RegisterBeforeWalk proves each leaf counts itself in flight
// BEFORE it collects its input (rmp #2125), which is what lets queries started
// together see each other when they compute their budgets after the walk.
func TestParallelLeaves_RegisterBeforeWalk(t *testing.T) {
	defer goleak.VerifyNone(t)
	for _, lc := range leafCases() {
		t.Run(lc.name, func(t *testing.T) {
			gov := &ParallelGovernor{}
			seen := int64(-1)
			w := &leafWalker{n: 8}
			w.onWalk = func() { seen = gov.inflight.Load() }
			op := lc.build(w, gov)
			if _, err := Drain(context.Background(), op); err != nil {
				t.Fatalf("drain: %v", err)
			}
			if seen != 1 {
				t.Fatalf("in-flight count during the walk = %d, want 1: the leaf must register "+
					"before collecting its input", seen)
			}
			if got := gov.inflight.Load(); got != 0 {
				t.Fatalf("in-flight count after Close = %d, want 0", got)
			}
		})
	}
}

// TestParallelLeaves_SerialPlanAtBudgetOne proves each leaf runs its source's serial
// plan when the governor grants one worker (rmp #2209, #2125): before the walk, when
// the budget is already one (no input is collected at all); during it, when other
// leaves register while it walks (the walk is abandoned at its first budget check);
// and after a walk too short to reach that check.
func TestParallelLeaves_SerialPlanAtBudgetOne(t *testing.T) {
	defer goleak.VerifyNone(t)
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	for _, lc := range leafCases() {
		t.Run(lc.name+"/before-walk", func(t *testing.T) {
			gov := &ParallelGovernor{}
			gov.inflight.Store(4) // four other leaves in flight: budget 4/5 → 1
			w := &serialLeafWalker{leafWalker: &leafWalker{n: 64}}
			assertSerialMarker(t, lc.build(w, gov))
			if w.walks != 0 {
				t.Fatalf("the leaf walked its input %d times; at budget 1 it must collect nothing", w.walks)
			}
			if got := gov.inflight.Load(); got != 4 {
				t.Fatalf("in-flight count after Close = %d, want 4", got)
			}
		})
		t.Run(lc.name+"/mid-walk", func(t *testing.T) {
			// Peers register as the walk starts; the leaf must abandon the walk at its
			// first budget check, collectFirstCheck ids in (rmp #3193), rather than
			// collect all 3*collectCheckEvery ids.
			gov := &ParallelGovernor{}
			w := &serialLeafWalker{leafWalker: &leafWalker{n: 3 * collectCheckEvery}}
			w.onWalk = func() { gov.inflight.Add(4) }
			assertSerialMarker(t, lc.build(w, gov))
			if w.visited != collectFirstCheck+1 {
				t.Fatalf("the walk visited %d ids; it must stop at the first budget check (%d)",
					w.visited, collectFirstCheck+1)
			}
			gov.inflight.Add(-4)
			if got := gov.inflight.Load(); got != 0 {
				t.Fatalf("in-flight count after Close = %d, want 0", got)
			}
		})
		t.Run(lc.name+"/after-walk", func(t *testing.T) {
			gov := &ParallelGovernor{}
			w := &serialLeafWalker{leafWalker: &leafWalker{n: 64}}
			w.onWalk = func() { gov.inflight.Add(4) } // four leaves register mid-walk
			assertSerialMarker(t, lc.build(w, gov))
			if w.walks != 1 {
				t.Fatalf("the leaf walked its input %d times, want 1", w.walks)
			}
			gov.inflight.Add(-4)
			if got := gov.inflight.Load(); got != 0 {
				t.Fatalf("in-flight count after Close = %d, want 0", got)
			}
		})
	}
}

func assertSerialMarker(t *testing.T, op Operator) {
	t.Helper()
	rows, err := Drain(context.Background(), op)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if len(rows) != 1 || len(rows[0]) != 1 || rows[0][0] != expr.Value(expr.IntegerValue(-1)) {
		t.Fatalf("rows = %v, want the serial plan's marker row [-1]", rows)
	}
}

// TestParallelLeaves_SubplanBuiltOncePerWorker proves a rebindable sub-plan is built
// once per WORKER and re-pointed at every further morsel (rmp #2209), and that a
// non-rebindable one is still built once per morsel, both returning every row and
// closing every tree they build.
func TestParallelLeaves_SubplanBuiltOncePerWorker(t *testing.T) {
	defer goleak.VerifyNone(t)
	const (
		n       = 64
		morsel  = 2 // 32 morsels
		workers = 4
	)
	prev := runtime.GOMAXPROCS(workers)
	defer runtime.GOMAXPROCS(prev)

	for _, rebind := range []bool{true, false} {
		var builds, closes atomic.Int64
		ops := map[string]Operator{
			"project":   NewParallelScanProject(&leafWalker{n: n}, idRowFactory(rebind, &builds, &closes), morsel, nil),
			"aggregate": NewParallelAggregateScan(&leafWalker{n: n}, AggInputFactory(idRowFactory(rebind, &builds, &closes)), 0, []AggReducerKind{ReduceCount, ReduceMax}, morsel, nil),
		}
		for name, op := range ops {
			builds.Store(0)
			closes.Store(0)
			rows, err := Drain(context.Background(), op)
			if err != nil {
				t.Fatalf("%s rebind=%v: drain: %v", name, rebind, err)
			}
			checkIDRows(t, name, rows, n)
			b := builds.Load()
			if rebind && b > workers {
				t.Fatalf("%s: %d sub-plan builds for %d workers; a rebindable sub-plan must be built once per worker", name, b, workers)
			}
			if !rebind && b != n/morsel {
				t.Fatalf("%s: %d sub-plan builds, want one per morsel (%d) for a non-rebindable sub-plan", name, b, n/morsel)
			}
			if c := closes.Load(); c != b {
				t.Fatalf("%s rebind=%v: %d builds but %d closes", name, rebind, b, c)
			}
		}
	}
}

// checkIDRows checks a projection emitted ids [0,n) as a multiset, or an
// aggregate emitted count n and max n-1.
func checkIDRows(t *testing.T, name string, rows []Row, n int) {
	t.Helper()
	if name == "aggregate" {
		if len(rows) != 1 || rows[0][0] != expr.Value(expr.IntegerValue(n)) || rows[0][1] != expr.Value(expr.IntegerValue(n-1)) {
			t.Fatalf("aggregate rows = %v, want [[%d %d]]", rows, n, n-1)
		}
		return
	}
	got := make([]int, 0, len(rows))
	for _, r := range rows {
		got = append(got, int(r[0].(expr.IntegerValue)))
	}
	sort.Ints(got)
	if len(got) != n {
		t.Fatalf("project emitted %d rows, want %d", len(got), n)
	}
	for i, v := range got {
		if v != i {
			t.Fatalf("project rows = %v, want ids 0..%d", got, n-1)
		}
	}
}

// chunkSub is a column-major morsel sub-plan: a [ChunkProducer] emitting vals[id]
// for each morsel id in one column, the shape the planner's columnar
// pre-projection gives the aggregate leaf.
type chunkSub struct {
	vals map[graph.NodeID]expr.Value
	ids  []graph.NodeID
	i    int
}

func (s *chunkSub) Init(context.Context) error { s.i = 0; return nil }
func (s *chunkSub) Next(*Row) (bool, error) {
	panic("chunkSub: the aggregate leaf must consume a ChunkProducer through FillChunk")
}
func (s *chunkSub) Close() error                       { return nil }
func (s *chunkSub) NewOutputChunk(capacity int) *Chunk { return NewDynamicChunk(capacity, 1) }
func (s *chunkSub) FillChunk(dst *Chunk, maxRows int) (int, error) {
	n := 0
	for n < maxRows && s.i < len(s.ids) {
		dst.PutValue(0, s.vals[s.ids[s.i]])
		s.i++
		n++
	}
	return n, nil
}

// TestParallelAggregateScan_ChunkFoldMatchesRowFold proves the column-major fold
// (rmp #2208) is byte-identical to the row fold: same count, same min/max
// representative. Every second morsel is all-integer, so the unboxed int64 step
// runs, and the others carry NULLs and floats tying integers under Compare
// (2^53 as int and as float), so the switch from the unboxed best to the boxed one
// and the lowest-index tie-break are both exercised.
func TestParallelAggregateScan_ChunkFoldMatchesRowFold(t *testing.T) {
	defer goleak.VerifyNone(t)
	big := int64(1) << 53
	vals := map[graph.NodeID]expr.Value{}
	const n = 32
	for i := 0; i < n; i++ {
		id := graph.NodeID(i)
		switch {
		case (i/4)%2 == 0:
			vals[id] = expr.IntegerValue(big + int64(i%3))
		case i%4 == 1:
			vals[id] = expr.Null
		default:
			vals[id] = expr.FloatValue(float64(big))
		}
	}
	vals[5] = expr.IntegerValue(big) // ties the floats at 2^53, seen before most of them
	reducers := []AggReducerKind{ReduceCount, ReduceMin, ReduceMax, ReduceCountStar}

	rowFactory := func(ids []graph.NodeID) (Operator, error) {
		rows := make([]Row, len(ids))
		for i, id := range ids {
			v := vals[id]
			rows[i] = Row{v, v, v, expr.BoolValue(true)}
		}
		return &aggRowSlice{rows: rows}, nil
	}
	chunkFactory := func(ids []graph.NodeID) (Operator, error) {
		return &fourColChunkSub{chunkSub{vals: vals, ids: ids}}, nil
	}
	for _, gomax := range []int{1, 4} {
		prev := runtime.GOMAXPROCS(gomax)
		rowOp := NewParallelAggregateScan(&leafWalker{n: n}, rowFactory, 0, reducers, 4, nil)
		chunkOp := NewParallelAggregateScan(&leafWalker{n: n}, chunkFactory, 0, reducers, 4, nil)
		rowRows, err := Drain(context.Background(), rowOp)
		if err != nil {
			t.Fatalf("row drain: %v", err)
		}
		chunkRows, err := Drain(context.Background(), chunkOp)
		runtime.GOMAXPROCS(prev)
		if err != nil {
			t.Fatalf("chunk drain: %v", err)
		}
		assertRowsEqual(t, "chunk fold vs row fold", renderAggResult(chunkRows), renderAggResult(rowRows))
	}
}

// fourColChunkSub emits the value three times and the count(*) sentinel, the
// layout of [count(v), min(v), max(v), count(*)] arguments.
type fourColChunkSub struct{ chunkSub }

func (s *fourColChunkSub) NewOutputChunk(capacity int) *Chunk { return NewDynamicChunk(capacity, 4) }
func (s *fourColChunkSub) FillChunk(dst *Chunk, maxRows int) (int, error) {
	n := 0
	for n < maxRows && s.i < len(s.ids) {
		v := s.vals[s.ids[s.i]]
		dst.PutValue(0, v)
		dst.PutValue(1, v)
		dst.PutValue(2, v)
		dst.PutValue(3, expr.BoolValue(true))
		s.i++
		n++
	}
	return n, nil
}

// TestCollectNodeIDs_CheckSchedule pins where the input walk re-reads its budget
// (rmp #3193): densely at the start, where a leaf that started alone sees its
// peers register, then every collectCheckEvery ids.
func TestCollectNodeIDs_CheckSchedule(t *testing.T) {
	want := []int{collectFirstCheck, 512, 1024, 2048, collectCheckEvery, 2 * collectCheckEvery, 3 * collectCheckEvery}
	next := 0
	for i, w := range want {
		next = nextCollectCheck(next)
		if next != w {
			t.Fatalf("check %d at %d ids, want %d", i+1, next, w)
		}
	}
}

// TestParallelLeaves_PoolInputBuffer proves each leaf returns its input buffer to
// the governor's pool when it closes, and that a walk abandoned for the serial
// plan returns it at once (rmp #3193), so neither leaves a whole-input id slice to
// the garbage collector.
func TestParallelLeaves_PoolInputBuffer(t *testing.T) {
	defer goleak.VerifyNone(t)
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	// The race detector makes sync.Pool drop a quarter of its Puts at random, so
	// each case retries; twenty consecutive drops have probability 4^-20.
	const n, tries = 3 * collectCheckEvery, 20
	for _, lc := range leafCases() {
		t.Run(lc.name+"/completed", func(t *testing.T) {
			for range tries {
				gov := &ParallelGovernor{}
				if _, err := Drain(context.Background(), lc.build(&leafWalker{n: n}, gov)); err != nil {
					t.Fatalf("drain: %v", err)
				}
				if b, ok := gov.idBufs.Get().(*idBuf); ok {
					if cap(b.ids) < n {
						t.Fatalf("pooled buffer holds %d ids, want the %d collected", cap(b.ids), n)
					}
					return
				}
			}
			t.Fatal("Close must return the input buffer to the pool")
		})
		t.Run(lc.name+"/abandoned", func(t *testing.T) {
			for range tries {
				gov := &ParallelGovernor{}
				w := &serialLeafWalker{leafWalker: &leafWalker{n: n}}
				w.onWalk = func() { gov.inflight.Add(4) }
				assertSerialMarker(t, lc.build(w, gov))
				if _, ok := gov.idBufs.Get().(*idBuf); ok {
					return
				}
			}
			t.Fatal("an abandoned walk must return its buffer to the pool")
		})
	}
}

// TestResultSet_DrivesSerialDelegate proves a ResultSet whose root leaf runs its
// serial plan pulls rows from that plan directly (rmp #3194), while Close still
// reaches the leaf, which deregisters from the governor.
func TestResultSet_DrivesSerialDelegate(t *testing.T) {
	defer goleak.VerifyNone(t)
	prev := runtime.GOMAXPROCS(4)
	defer runtime.GOMAXPROCS(prev)

	var b, c atomic.Int64
	gov := &ParallelGovernor{}
	gov.inflight.Store(4) // budget 4/5 → 1: the leaf runs its serial plan
	w := &serialLeafWalker{leafWalker: &leafWalker{n: 64}}
	leaf := NewParallelScanProject(w, idRowFactory(true, &b, &c), 2, gov)
	rs := Run(context.Background(), leaf, []string{"v"})
	if rs.drive == Operator(leaf) || rs.drive != leaf.serial {
		t.Fatalf("drive = %T, want the leaf's serial plan", rs.drive)
	}
	var rows int
	for rs.Next() {
		if got := rs.Row()[0]; got != expr.Value(expr.IntegerValue(-1)) {
			t.Fatalf("row = %v, want the serial marker", got)
		}
		rows++
	}
	if err := rs.Err(); err != nil || rows != 1 {
		t.Fatalf("rows = %d, err = %v; want 1 marker row", rows, err)
	}
	if err := rs.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got := gov.inflight.Load(); got != 4 {
		t.Fatalf("in-flight count after Close = %d, want 4: Close must reach the leaf", got)
	}

	// On the morsel path the leaf itself is driven.
	gov2 := &ParallelGovernor{}
	leaf2 := NewParallelScanProject(&leafWalker{n: 64}, idRowFactory(true, &b, &c), 2, gov2)
	rs2 := Run(context.Background(), leaf2, []string{"v"})
	if rs2.drive != Operator(leaf2) {
		t.Fatalf("drive = %T, want the leaf on its morsel path", rs2.drive)
	}
	for rs2.Next() {
	}
	if err := rs2.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}
