package largerthanram

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/csrfile"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestMain fails the package when a test leaves a goroutine behind: the paged
// store owns background goroutines (evictor, write-back, prefetch, purge,
// checkpointer, metrics publisher) that every close must stop.
func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// overheadBytes is the fixed overhead the memory bound allows above the
// budget: the Go runtime and the test binary, goroutine stacks (1 024 workers
// in the widest concurrency level), the Cypher engine's unbudgeted structures
// (plan cache, registries) and the oracle's per-call working sets.
const overheadBytes = 64 << 20

// levels are the goroutine counts of the concurrency phase (CLAUDE.md
// "Proven, never presumed": 1, 8, 64, 256, 1024).
var levels = []int{1, 8, 64, 256, 1024}

// opsPerLevel is the number of operations each concurrency level runs,
// spread over its goroutines (at least 2 each).
const opsPerLevel = 2048

// suite is the state the ordered phases of TestLargerThanRAM share.
type suite struct {
	dir   string
	o     *store.Opened[string, float64]
	eng   *cypher.Engine
	acct  *memtrack.Account // the store's shared budget, algorithm runs
	ids   []graph.NodeID    // ids[i]: node id of paper i
	index map[graph.NodeID]int
	pairs []int64 // last committed v of each writer's pair (0: none)
	mem   *sampler
}

// TestLargerThanRAM proves the sprint 382 goal on a store at least sixteen
// times its page cache, held on a real disk: every read, write and search
// equals the generator's oracle, the process's memory stays within the
// budget plus a fixed overhead, the cache faults and evicts, nothing fails
// with ErrCacheExhausted, opening reads fewer than 1 % of the store's pages
// (D29), and a kill -9 during writes and a checkpoint loses no acknowledged
// commit and tears none.
//
// The phases run in order on one store; a later phase relies on what an
// earlier one wrote (the pairs of the concurrency phase are checked after the
// crash recovery).
func TestLargerThanRAM(t *testing.T) {
	testlayers.RequireSoak(t)
	ctx := t.Context()
	s := &suite{dir: filepath.Join(t.TempDir(), "store")}

	start := time.Now()
	load(ctx, t, s.dir)
	u, err := storeSize(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	ratio := float64(u.data) / cacheBytes
	t.Logf("load: %d papers in %v; data files %d MiB, WAL %d MiB, data/cache %.1f", papers, time.Since(start).Round(time.Millisecond), u.data>>20, u.wal>>20, ratio)
	if ratio < minRatio {
		t.Fatalf("data files %d MiB are %.1f× the %d MiB cache, below %d×: raise papers", u.data>>20, ratio, cacheBytes>>20, minRatio)
	}
	storePages := u.data / pagefile.PageSize
	debug.FreeOSMemory() // return the load's heap before the bound is sampled

	mem := startSampler()
	defer mem.stop()
	s.mem = mem

	s.openServing(t, storePages, "cold reopen")
	c0 := sampleCache(s.o)
	if err := s.prepare(ctx); err != nil {
		t.Fatal(err)
	}
	for _, ph := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"PointReads", s.pointReads},
		{"Expand1to3Hops", s.expand},
		{"LabelScans", s.labelScans},
		{"IndexSeeks", s.indexSeeks},
		{"WritesWithConcurrentReaders", s.concurrency},
		{"ClassAOverCursors", s.classA},
		{"ClassBCProjection", s.classBC},
		{"CSRFileExport", s.export},
	} {
		t.Run(ph.name, ph.run)
		logMemory(t, ph.name, mem)

	}
	d := sampleCache(s.o).sub(c0)
	t.Logf("workload cache: faults=%d hits=%d pages_read=%d evictions=%d cooperative=%d exhausted=%d",
		d.faults, d.hits, d.pagesRead, d.evictions, d.cooperative, d.exhausted)
	if d.faults == 0 || d.evictions+d.cooperative == 0 {
		t.Errorf("faults %d, evictions %d+%d: the workload did not exceed the cache", d.faults, d.evictions, d.cooperative)
	}
	if d.exhausted != 0 {
		t.Errorf("ErrCacheExhausted returned %d times under budgeted concurrency", d.exhausted)
	}
	s.closeServing(t)

	t.Run("KillAndRecover", s.killAndRecover)
	t.Run("CgroupMemoryMax", func(t *testing.T) { cgroupRun(t, s.dir) })

	peak := mem.stop()
	t.Logf("memory: sampled peak %d MiB (bound %d MiB = budget %d MiB + overhead %d MiB)",
		peak>>20, (budgetBytes+overheadBytes)>>20, budgetBytes>>20, overheadBytes>>20)
	switch {
	case raceEnabled:
		t.Log("memory bound not asserted under -race: the race detector's shadow memory lies outside the budget")
	case peak == 0:
		t.Log("memory bound not asserted: no process-memory probe on this platform")
	case peak > budgetBytes+overheadBytes:
		t.Errorf("peak memory %d MiB exceeds budget + overhead %d MiB", peak>>20, (budgetBytes+overheadBytes)>>20)
	}
}

// openServing opens the store with the serving cache and budget, asserts the
// open read fewer than 1 % of storePages (D29) and builds the engine.
func (s *suite) openServing(t *testing.T, storePages uint64, what string) {
	t.Helper()
	start := time.Now()
	o, err := openStore(t.Context(), s.dir)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	s.o = o
	t.Cleanup(func() { s.closeServing(t) })
	read := sampleCache(o).pagesRead
	if out := o.PagedRecovery(); out != nil {
		t.Logf("%s recovery: checkpoint found %v, redo %d bytes of WAL, %+v", what, out.CheckpointFound, out.End-out.RedoLSN, out.Stats)
	}
	t.Logf("%s: %v, %d page reads of %d store pages (%.3f %%)", what, time.Since(start).Round(time.Millisecond),
		read, storePages, 100*float64(read)/float64(storePages))
	if read*100 >= storePages {
		t.Fatalf("%s read %d of %d store pages: not below 1 %% (D29)", what, read, storePages)
	}
	s.eng = cypher.NewEngineWithOpened(o)
}

// closeServing closes the engine and the store; it is idempotent.
func (s *suite) closeServing(t *testing.T) {
	t.Helper()
	if s.o == nil {
		return
	}
	var err error
	if s.eng != nil {
		err = s.eng.Close()
	}
	if err := errors.Join(err, closeStore(s.o)); err != nil {
		t.Errorf("close: %v", err)
	}
	s.o, s.eng, s.acct = nil, nil, nil
}

// prepare resolves every paper's node id and opens the algorithm account.
func (s *suite) prepare(ctx context.Context) error {
	v, release := pagedView(s.o)
	defer release()
	if v == nil {
		return errors.New("the store's read view is not a paged view")
	}
	s.ids = make([]graph.NodeID, papers)
	s.index = make(map[graph.NodeID]int, papers)
	for i := range papers {
		id, ok, err := v.NodeIDOf(ctx, paperKey(i))
		if err != nil || !ok {
			return fmt.Errorf("node id of paper %d: %v %w", i, ok, err)
		}
		s.ids[i], s.index[id] = id, i
	}
	a, err := s.o.Paged().SharedMemoryBudget().Account("largerthanram")
	if err != nil {
		return err
	}
	s.acct = a
	s.pairs = make([]int64, slices.Max(levels))
	return nil
}

// checkPaper reports how props differ from paper i's (nil: they match). The
// concurrency phase's v property is ignored.
func checkPaper(props map[string]lpg.PropertyValue, i int) error {
	id, ok1 := props[propID].Int64()
	ti, ok2 := props[propTitle].String()
	y, ok3 := props[propYear].Int64()
	ab, ok4 := props[propAbstract].String()
	if !ok1 || !ok2 || !ok3 || !ok4 || id != int64(i) || ti != title(i) || y != year(i) || ab != abstract(i) {
		return fmt.Errorf("paper %d: properties differ from the generator (id %v ok %v %v %v %v)", i, id, ok1, ok2, ok3, ok4)
	}
	return nil
}

// pointReads reads random papers' properties and labels.
func (s *suite) pointReads(t *testing.T) {
	ctx := t.Context()
	g := s.o.Graph()
	rng := newRand(1, 1)
	for range 2000 {
		i := rng.IntN(papers)
		props, err := g.NodePropertiesCtx(ctx, paperKey(i))
		if err != nil {
			t.Fatalf("paper %d: %v", i, err)
		}
		if err := checkPaper(props, i); err != nil {
			t.Fatal(err)
		}
		labels, err := g.NodeLabelsCtx(ctx, paperKey(i))
		if err != nil {
			t.Fatal(err)
		}
		want := []string{labelPaper}
		if highlighted(i) {
			want = append(want, labelHighlight)
		}
		slices.Sort(labels)
		slices.Sort(want)
		if !slices.Equal(labels, want) {
			t.Fatalf("paper %d labels %v, want %v", i, labels, want)
		}
	}
}

// expand checks 1-hop neighbourhoods through graph.View and 1..3-hop
// variable-length expansions through Cypher against the generator.
func (s *suite) expand(t *testing.T) {
	ctx := t.Context()
	rng := newRand(2, 2)
	v, err := s.o.Graph().View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	var buf []int
	for range 200 {
		i := rng.IntN(papers)
		var got []int
		for k := range v.Neighbours(ctx, paperKey(i)) {
			j, err := strconv.Atoi(strings.TrimPrefix(k, "p"))
			if err != nil {
				t.Fatalf("neighbour key %q", k)
			}
			got = append(got, j)
		}
		if err := v.Err(); err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		if buf = citations(i, buf); !slices.Equal(got, buf) {
			t.Fatalf("paper %d cites %v, want %v", i, got, buf)
		}
	}
	for hops := 1; hops <= 3; hops++ {
		q := fmt.Sprintf("MATCH (p:Paper {id: $i})-[:CITES*1..%d]->(q:Paper) RETURN DISTINCT q.id", hops)
		for range 10 {
			i := papers/2 + rng.IntN(papers/2)
			want := reach(i, hops)
			got := make(map[int]bool, len(want))
			err := drain(ctx, s.eng, q, map[string]expr.Value{"i": expr.IntegerValue(i)}, func(row []expr.Value) error {
				id, ok := row[0].(expr.IntegerValue)
				if !ok {
					return fmt.Errorf("q.id %v", row[0])
				}
				got[int(id)] = true
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(want) {
				t.Fatalf("%d hops from %d: %d papers, want %d", hops, i, len(got), len(want))
			}
			for j := range want {
				if !got[j] {
					t.Fatalf("%d hops from %d: paper %d missing", hops, i, j)
				}
			}
		}
	}
}

// labelScans checks two label scans: the :Highlight papers (a small label)
// and every :Paper (the whole node file), against the generator's count and
// id sum.
func (s *suite) labelScans(t *testing.T) {
	ctx := t.Context()
	var hc, hs int64
	for i := 0; i < papers; i += highlightEvery {
		hc++
		hs += int64(i)
	}
	for _, c := range []struct {
		q          string
		count, sum int64
	}{
		{"MATCH (h:Highlight) RETURN count(h), sum(h.id)", hc, hs},
		{"MATCH (p:Paper) WHERE p.year >= 0 RETURN count(p), sum(p.id)", papers, int64(papers) * (papers - 1) / 2},
	} {
		plan, err := s.eng.Explain(c.q, nil)
		if err != nil {
			t.Fatal(err)
		}
		// The paged engine's label scan is PagedNodeScan (NodeByLabelScan
		// in the logical plan).
		if !strings.Contains(plan, "PagedNodeScan") && !strings.Contains(plan, "NodeByLabelScan") {
			t.Fatalf("%s: plan has no label scan:\n%s", c.q, plan)
		}
		var got []expr.Value
		if err := drain(ctx, s.eng, c.q, nil, func(row []expr.Value) error { got = row; return nil }); err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0] != expr.IntegerValue(c.count) || got[1] != expr.IntegerValue(c.sum) {
			t.Fatalf("%s = %v, want [%d %d]", c.q, got, c.count, c.sum)
		}
	}
}

// indexSeeks checks that :Paper(id) lookups seek the index and return the
// generator's title and year.
func (s *suite) indexSeeks(t *testing.T) {
	ctx := t.Context()
	const q = "MATCH (p:Paper {id: $i}) RETURN p.title, p.year"
	plan, err := s.eng.Explain(q, map[string]expr.Value{"i": expr.IntegerValue(1)})
	if err != nil {
		t.Fatal(err)
	}
	// The ordered index answers an equality as a one-value range.
	if !strings.Contains(plan, "NodeByIndexSeek") && !strings.Contains(plan, "NodeByIndexRangeScan [range=1..1]") {
		t.Fatalf("plan has no index seek:\n%s", plan)
	}
	rng := newRand(3, 3)
	for range 500 {
		i := rng.IntN(papers)
		rows := 0
		err := drain(ctx, s.eng, q, map[string]expr.Value{"i": expr.IntegerValue(i)}, func(row []expr.Value) error {
			rows++
			if row[0] != expr.StringValue(title(i)) || row[1] != expr.IntegerValue(year(i)) {
				return fmt.Errorf("paper %d: %v", i, row)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if rows != 1 {
			t.Fatalf("paper %d: %d rows", i, rows)
		}
	}
}

// pairOf returns the two papers writer w sets together.
func pairOf(w int) (a, b int) { return 2*w + 1, 2*w + 2 }

const (
	pairWrite = "MATCH (a:Paper {id: $a}) MATCH (b:Paper {id: $b}) SET a.v = $v, b.v = $v"
	pairRead  = "MATCH (a:Paper {id: $a}) MATCH (b:Paper {id: $b}) RETURN a.v, b.v, a.title, b.title"
)

// errList collects the first errors of concurrent workers.
type errList struct {
	mu   sync.Mutex
	errs []error
}

func (l *errList) add(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.errs) < 8 {
		l.errs = append(l.errs, err)
	}
}

func (l *errList) err() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return errors.Join(l.errs...)
}

// concurrency runs each level: g goroutines that write their own pair of papers
// (one Cypher statement sets both) and read random pairs (both values must be
// equal: a statement sees all of a commit or none of it) and random papers
// (the generator's values), while one checkpoint runs under the load.
func (s *suite) concurrency(t *testing.T) {
	for li, g := range levels {
		t.Run(strconv.Itoa(g), func(t *testing.T) {
			ctx := t.Context()
			ck := s.o.Paged().Components().Checkpoint
			before := ck.Stats()
			per := max(2, opsPerLevel/g)
			var errs errList
			var done atomic.Int64
			var wg sync.WaitGroup
			start := time.Now()
			ckErr := make(chan error, 1)
			go func() {
				// The checkpoint starts once a quarter of the level's
				// operations have run, so that it overlaps the load.
				for done.Load() < int64(g*per/4) && ctx.Err() == nil && errs.err() == nil {
					time.Sleep(time.Millisecond)
				}
				ckErr <- ck.TriggerCtx(ctx)
			}()
			midDone := make(chan struct{})
			go func() {
				defer close(midDone)
				if os.Getenv(heapProfileEnv) == "" {
					return
				}
				for done.Load() < int64(g*per/2) && ctx.Err() == nil && errs.err() == nil {
					time.Sleep(time.Millisecond)
				}
				writeHeapProfile(t, strconv.Itoa(g)+"-mid")
			}()
			for w := range g {
				wg.Go(func() {
					rng := newRand(uint64(li), uint64(w))
					for k := range per {
						var err error
						if k%4 == 0 {
							err = s.writePair(ctx, w, int64(li+1)<<32|int64(k+1))
						} else {
							err = s.readPair(ctx, rng.IntN(g), rng.IntN(papers))
						}
						if err != nil {
							errs.add(fmt.Errorf("worker %d op %d: %w", w, k, err))
							return
						}
						done.Add(1)
					}
				})
			}
			wg.Wait()
			<-midDone
			if err := <-ckErr; err != nil {
				errs.add(fmt.Errorf("checkpoint under load: %w", err))
			}
			if err := errs.err(); err != nil {
				t.Fatal(err)
			}
			after := ck.Stats()
			t.Logf("%d goroutines: %d ops in %v; checkpoints %d→%d, pages flushed %d", g, done.Load(),
				time.Since(start).Round(time.Millisecond), before.Checkpoints, after.Checkpoints, after.PagesFlushed-before.PagesFlushed)
			logMemory(t, fmt.Sprintf("%d goroutines", g), s.mem)
			writeHeapProfile(t, strconv.Itoa(g))
			if after.Checkpoints <= before.Checkpoints || after.Failures != before.Failures {
				t.Fatalf("checkpoint under load: checkpoints %d→%d, failures %d→%d (%s)",
					before.Checkpoints, after.Checkpoints, before.Failures, after.Failures, after.LastError)
			}
		})
	}
	// Every pair holds its writer's last committed value.
	if err := s.checkPairs(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// writePair sets writer w's pair to v, retrying a serialization conflict.
func (s *suite) writePair(ctx context.Context, w int, v int64) error {
	a, b := pairOf(w)
	params := map[string]expr.Value{"a": expr.IntegerValue(a), "b": expr.IntegerValue(b), "v": expr.IntegerValue(v)}
	for attempt := 0; ; attempt++ {
		err := drainTx(ctx, s.eng, pairWrite, params)
		if err == nil {
			s.pairs[w] = v // w is written by its own goroutine only
			return nil
		}
		if !errors.Is(err, mvcc.ErrSerializationConflict) || attempt == 100 {
			return err
		}
	}
}

// readPair reads pair r (both values equal) and paper i (the generator's).
func (s *suite) readPair(ctx context.Context, r, i int) error {
	a, b := pairOf(r)
	rows := 0
	err := drain(ctx, s.eng, pairRead, map[string]expr.Value{"a": expr.IntegerValue(a), "b": expr.IntegerValue(b)}, func(row []expr.Value) error {
		rows++
		if row[0].String() != row[1].String() {
			return fmt.Errorf("pair %d: a.v %v and b.v %v differ: a statement saw part of a commit", r, row[0], row[1])
		}
		if row[2] != expr.StringValue(title(a)) || row[3] != expr.StringValue(title(b)) {
			return fmt.Errorf("pair %d: titles %v %v", r, row[2], row[3])
		}
		return nil
	})
	if err != nil {
		return err
	}
	if rows != 1 {
		return fmt.Errorf("pair %d: %d rows", r, rows)
	}
	props, err := s.o.Graph().NodePropertiesCtx(ctx, paperKey(i))
	if err != nil {
		return err
	}
	return checkPaper(props, i)
}

// checkPairs checks that every pair holds the value its writer last committed.
func (s *suite) checkPairs(ctx context.Context) error {
	for w, want := range s.pairs {
		a, b := pairOf(w)
		var got []expr.Value
		err := drain(ctx, s.eng, pairRead, map[string]expr.Value{"a": expr.IntegerValue(a), "b": expr.IntegerValue(b)}, func(row []expr.Value) error {
			got = row
			return nil
		})
		if err != nil {
			return err
		}
		if want == 0 {
			continue // a pair no level wrote
		}
		if len(got) != 4 || got[0] != expr.IntegerValue(want) || got[1] != expr.IntegerValue(want) {
			return fmt.Errorf("pair %d = %v, want v %d on both", w, got, want)
		}
	}
	return nil
}

// sourceAt returns the cursor-source and projection inputs of a pinned
// snapshot of the store, and its release.
func (s *suite) sourceAt(t *testing.T) (storecsr.Source[float64], func()) {
	t.Helper()
	v, release := pagedView(s.o)
	if v == nil {
		t.Fatal("the store's read view is not a paged view")
	}
	return storecsr.Source[float64]{Kernel: v.PagedKernel(), Snapshot: v.PagedSnapshot(), Decode: decodeWeight}, release
}

func decodeWeight(b []byte) (float64, error) {
	w, _, err := txn.NewFloat64WeightCodec().Decode(b)
	return w, err
}

// classA runs frontier-local algorithms over the store's cursors at one
// snapshot: BFS to depth 3, Dijkstra over the whole reach, and a
// bidirectional BFS path, each against the generator's BFS.
func (s *suite) classA(t *testing.T) {
	ctx := t.Context()
	src, release := s.sourceAt(t)
	defer release()
	cs, err := search.NewCursorSource(search.CursorConfig[float64]{Kernel: src.Kernel, Snapshot: src.Snapshot, Decode: decodeWeight})
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	from := papers - 1
	want3 := reach(from, 3)
	got3 := map[int]int{}
	err = search.BFSSource(ctx, cs, s.ids[from], s.acct, func(n graph.NodeID, depth int) bool {
		if depth > 3 {
			return false
		}
		if depth > 0 {
			got3[s.index[n]] = depth
		}
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if !mapsEqual(got3, want3) {
		t.Fatalf("BFSSource to depth 3 from %d: %d papers, want %d", from, len(got3), len(want3))
	}

	all := reach(from, papers)
	d, err := search.DijkstraSource(ctx, cs, s.ids[from], s.acct)
	if err != nil {
		t.Fatal(err)
	}
	n := d.Len()
	if _, ok := d.Distance(s.ids[from]); ok {
		n--
	}
	if n != len(all) {
		d.Release()
		t.Fatalf("DijkstraSource from %d reached %d papers, want %d", from, n, len(all))
	}
	far, farHops := from, 0
	for j, h := range all {
		got, ok := d.Distance(s.ids[j])
		if !ok || got != float64(h) {
			d.Release()
			t.Fatalf("DijkstraSource distance to %d = %v %v, want %d", j, got, ok, h)
		}
		if h > farHops || (h == farHops && j < far) {
			far, farHops = j, h
		}
	}
	d.Release()

	path, err := search.BiBFSSource(ctx, cs, s.ids[from], s.ids[far], s.acct)
	if err != nil {
		t.Fatal(err)
	}
	if len(path) != farHops+1 {
		t.Fatalf("BiBFSSource %d→%d: %d nodes, want %d", from, far, len(path), farHops+1)
	}
	var buf []int
	for k := 0; k+1 < len(path); k++ {
		if buf = citations(s.index[path[k]], buf); !slices.Contains(buf, s.index[path[k+1]]) {
			t.Fatalf("BiBFSSource path step %d→%d is not a citation", s.index[path[k]], s.index[path[k+1]])
		}
	}
	if used := s.acct.Used(); used != 0 {
		t.Fatalf("budget account holds %d bytes after the class-A runs", used)
	}
	t.Logf("class A: BFS depth 3 reached %d, Dijkstra reached %d (farthest %d hops), BiBFS path %d nodes", len(got3), len(all), farHops, len(path))
}

// newRand returns a seeded generator: the samples must repeat run to run.
func newRand(a, b uint64) *rand.Rand {
	return rand.New(rand.NewPCG(a, b)) //nolint:gosec // G404: a deterministic, seeded sample is the point; nothing secret is drawn.
}

func mapsEqual(a, b map[int]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// classBC runs whole-graph algorithms over budgeted projections: they succeed
// under the store's budget when the projection and the working state fit,
// and return the typed budget error when they do not.
func (s *suite) classBC(t *testing.T) {
	ctx := t.Context()
	src, release := s.sourceAt(t)
	defer release()
	all := storecsr.Filter{}

	comp, k, err := search.WCCStore(ctx, src, all, s.acct)
	if err != nil {
		t.Fatalf("WCCStore: %v", err)
	}
	for i, id := range s.ids {
		if comp[id] != comp[s.ids[0]] {
			t.Fatalf("WCCStore: paper %d in component %d, paper 0 in %d: the citation graph is connected", i, comp[id], comp[s.ids[0]])
		}
	}

	sccs, err := search.TarjanSCCStore(ctx, src, all, s.acct)
	if err != nil {
		t.Fatalf("TarjanSCCStore: %v", err)
	}
	inSCC := 0
	for _, c := range sccs {
		for _, n := range c {
			if _, ok := s.index[n]; ok {
				inSCC++
				if len(c) != 1 {
					t.Fatalf("TarjanSCCStore: paper %d in a component of %d: citations form a DAG", s.index[n], len(c))
				}
			}
		}
	}
	if inSCC != papers {
		t.Fatalf("TarjanSCCStore: %d papers in components, want %d", inSCC, papers)
	}

	ranks, iters, err := centrality.PageRankStore(ctx, src, all, s.acct, centrality.DefaultPageRankOptions())
	if err != nil {
		t.Fatalf("PageRankStore: %v", err)
	}
	for _, id := range s.ids {
		if r := ranks[id]; math.IsNaN(r) || math.IsInf(r, 0) || r <= 0 {
			t.Fatalf("PageRankStore: rank %v", r)
		}
	}
	// Paper papers-1 is cited by no paper; paper 0 by many.
	if ranks[s.ids[0]] <= ranks[s.ids[papers-1]] {
		t.Fatalf("PageRankStore: rank of the most cited paper %v ≤ rank of an uncited one %v", ranks[s.ids[0]], ranks[s.ids[papers-1]])
	}

	// Class C with super-linear state: the V² distance matrix cannot fit.
	if _, err := search.FloydWarshallStore(ctx, src, all, s.acct); !errors.Is(err, memtrack.ErrPoolExhausted) {
		t.Fatalf("FloydWarshallStore = %v, want an error wrapping memtrack.ErrPoolExhausted", err)
	}
	// A budget below the projection refuses it before the algorithm runs.
	small, err := memtrack.NewBudget(1<<20, 0)
	if err != nil {
		t.Fatal(err)
	}
	sa, err := small.Account("largerthanram-small")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := centrality.PageRankStore(ctx, src, all, sa, centrality.DefaultPageRankOptions()); !errors.Is(err, memtrack.ErrPoolExhausted) {
		t.Fatalf("PageRankStore under 1 MiB = %v, want an error wrapping memtrack.ErrPoolExhausted", err)
	}
	if _, _, err := search.WCCStore(ctx, src, all, sa); !errors.Is(err, memtrack.ErrPoolExhausted) {
		t.Fatalf("WCCStore under 1 MiB = %v, want an error wrapping memtrack.ErrPoolExhausted", err)
	}
	if s.acct.Used() != 0 || sa.Used() != 0 {
		t.Fatalf("accounts hold %d and %d bytes after return", s.acct.Used(), sa.Used())
	}
	t.Logf("class B/C: WCC %d components over the id space, %d SCCs, PageRank %d iterations; FloydWarshall and 1 MiB projections refused", k, len(sccs), iters)
}

// export streams a csrfile export of the store under the shared budget and
// checks its edge count and a sample of its rows against the generator.
func (s *suite) export(t *testing.T) {
	ctx := t.Context()
	src, release := s.sourceAt(t)
	defer release()
	path := filepath.Join(filepath.Dir(s.dir), "export.csr")
	defer func() { _ = os.Remove(path) }() // best effort: t.TempDir removes it too
	h, err := csrfile.ExportFromStore(ctx, path, &csrfile.StoreExport[float64]{
		Kernel:   src.Kernel,
		Snapshot: src.Snapshot,
		Weights:  s.o.Paged().WeightEncoding(),
		Decoder:  txn.NewFloat64WeightCodec(),
		Budget:   s.acct,
	})
	if err != nil {
		t.Fatalf("ExportFromStore: %v", err)
	}
	const wantEdges = refs*papers - refs*(refs+1)/2
	if h.NEdges != wantEdges {
		t.Fatalf("export: %d edges, want %d", h.NEdges, wantEdges)
	}
	r, err := csrfile.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }() // read-only mapping
	verts, edges := r.Vertices(), r.Edges()
	weights, _ := r.WeightsFloat64()
	rng := newRand(4, 4)
	var buf []int
	for range 500 {
		i := rng.IntN(papers)
		id := uint64(s.ids[i])
		var got []int
		for e := verts[id]; e < verts[id+1]; e++ {
			got = append(got, s.index[edges[e]])
			if len(weights) > 0 && weights[e] != 1 {
				t.Fatalf("export: weight %v of paper %d", weights[e], i)
			}
		}
		slices.Sort(got)
		if buf = citations(i, buf); !slices.Equal(got, buf) {
			t.Fatalf("export: paper %d row %v, want %v", i, got, buf)
		}
	}
	if s.acct.Used() != 0 {
		t.Fatalf("account holds %d bytes after the export", s.acct.Used())
	}
	t.Logf("csrfile export: %d vertices, %d edges", h.NVertices, h.NEdges)
}

// killAndRecover runs the write child against the store, kills it with
// SIGKILL after ackTarget acknowledged commits and a checkpoint it started,
// reopens the store and checks that the recovered Crash commits are a prefix
// covering every acknowledged one, each whole (node and relationship), and
// that the concurrency phase's pairs survived.
func (s *suite) killAndRecover(t *testing.T) {
	const ackTarget = 400
	bin := buildChild(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	//nolint:gosec // G204: bin is the crashchild program this test just built; every argument is fixed by the test.
	cmd := exec.CommandContext(ctx, bin, "-mode", "write", "-dir", s.dir, "-papers", strconv.Itoa(papers),
		"-cache", strconv.Itoa(cacheBytes), "-budget", strconv.Itoa(budgetBytes), "-checkpoint-after", strconv.Itoa(ackTarget/2))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	last := -1
	sc := bufio.NewScanner(out)
	for sc.Scan() {
		n, err := strconv.Atoi(strings.TrimPrefix(sc.Text(), "ack "))
		if err != nil || n != last+1 {
			_ = cmd.Process.Kill() // the run is already failed
			_ = cmd.Wait()
			t.Fatalf("child line %q after ack %d", sc.Text(), last)
		}
		if last = n; last+1 >= ackTarget {
			break
		}
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	werr := cmd.Wait()
	if last+1 < ackTarget {
		t.Fatalf("child stopped after %d acks: %v\n%s", last+1, werr, stderr.String())
	}
	t.Logf("child killed (%v) after %d acknowledged commits", werr, last+1)

	u, err := storeSize(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	s.openServing(t, u.data/pagefile.PageSize, "reopen after kill -9")
	defer s.closeServing(t)
	seqs := map[int64]int64{}
	err = drain(t.Context(), s.eng, "MATCH (c:Crash) OPTIONAL MATCH (c)-[:CRASHED]->(p:Paper) RETURN c.seq, p.id", nil, func(row []expr.Value) error {
		sq, ok := row[0].(expr.IntegerValue)
		if !ok {
			return fmt.Errorf("c.seq %v", row[0])
		}
		p, ok := row[1].(expr.IntegerValue)
		if !ok {
			return fmt.Errorf("Crash %d has no CRASHED relationship: torn commit", sq)
		}
		seqs[int64(sq)] = int64(p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(seqs) < last+1 {
		t.Fatalf("recovered %d Crash commits, %d were acknowledged", len(seqs), last+1)
	}
	for sq := range int64(len(seqs)) {
		p, ok := seqs[sq]
		if !ok {
			t.Fatalf("recovered commits are not a prefix: seq %d missing of %d", sq, len(seqs))
		}
		if p != sq%papers {
			t.Fatalf("Crash %d cites paper %d, want %d", sq, p, sq%papers)
		}
	}
	if err := s.checkPairs(t.Context()); err != nil {
		t.Fatalf("after recovery: %v", err)
	}
	t.Logf("recovered %d Crash commits (%d acknowledged), every one whole", len(seqs), last+1)
}

// buildChild builds the crashchild program on the build-artefact disk.
func buildChild(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(testbin.TempDir(t), "crashchild")
	if _, stderr, err := testbin.Go(t.Context(), ".", "build", "-o", bin, "./crashchild"); err != nil {
		t.Fatalf("build crashchild: %v\n%s", err, stderr)
	}
	return bin
}

// logMemory logs the process memory after a phase: the probe's current value,
// the sampled peak so far, and the Go heap.
func logMemory(t *testing.T, phase string, mem *sampler) {
	t.Helper()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	m, _ := Footprint() // zero on a platform without a probe
	t.Logf("memory after %s: current %d MiB, sampled peak %d MiB, heap in use %d MiB, Go sys %d MiB, stack %d MiB, idle-unreleased %d MiB",
		phase, m.Current>>20, mem.peak.Load()>>20, ms.HeapInuse>>20, ms.Sys>>20, ms.StackInuse>>20, (ms.HeapIdle-ms.HeapReleased)>>20)
}

// sampler records the largest process memory it observes, every 10 ms, from
// start to stop.
type sampler struct {
	stopc chan struct{}
	done  chan struct{}
	peak  atomic.Uint64
	once  sync.Once
}

func startSampler() *sampler {
	s := &sampler{stopc: make(chan struct{}), done: make(chan struct{})}
	if _, err := Footprint(); err != nil {
		close(s.done)
		return s
	}
	go func() {
		defer close(s.done)
		tk := time.NewTicker(10 * time.Millisecond)
		defer tk.Stop()
		for {
			s.sample()
			select {
			case <-s.stopc:
				return
			case <-tk.C:
			}
		}
	}()
	return s
}

func (s *sampler) sample() {
	m, err := Footprint()
	if err == nil && m.Current > s.peak.Load() {
		s.peak.Store(m.Current)
	}
}

// stop ends the sampling and returns the peak; it is idempotent.
func (s *sampler) stop() uint64 {
	s.once.Do(func() { close(s.stopc) })
	<-s.done
	return s.peak.Load()
}
