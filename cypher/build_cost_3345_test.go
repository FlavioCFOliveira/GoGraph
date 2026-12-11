package cypher

// build_cost_3345_test.go — regression gates for rmp #3345: the per-execution
// allocations of a cached point lookup and of a cached expansion are cut — bind
// plans carved from one slab sized by the plan-cache entry, the columnar fillers
// of a projection served by one bound method, the destination label gate's names
// and bitmaps held without allocations of their own, the result buffers of an
// index seek sized for its rows, and an Expand's ids batch-boxed (rmp #3347) — while the
// operator tree is still built once per execution against that execution's
// snapshot, parameters and statement clock.
//
// Layer: short.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// padHopEngine is [hopEngine] over a graph whose first 600 nodes and 300
// relationships are padding, so every id the ring's queries emit is 256 or more
// and goes through an Expand's batch boxer rather than the runtime's static
// small-integer boxes. It returns the engine and a second engine over the same
// graph for DDL, so the first one's plan cache survives the DDL.
func padHopEngine(t *testing.T) (e, ddl *Engine) {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	e = NewEngine(g)
	ddl = NewEngine(g)
	runWrite(t, e, `UNWIND range(0, 599) AS i CREATE (:Pad {i: i})`)
	runWrite(t, e, `MATCH (a:Pad), (b:Pad) WHERE a.i < 300 AND b.i = a.i + 300 CREATE (a)-[:PAD]->(b)`)
	runWrite(t, e, `UNWIND range(0, 11) AS i CREATE (:P {key: 'k' + toString(i), n: i})`)
	runWrite(t, ddl, `CREATE CONSTRAINT bc3345_p_key FOR (n:P) REQUIRE n.key IS UNIQUE`)
	runWrite(t, e, `MATCH (a:P), (b:P) WHERE b.n = (a.n + 1) % 12 CREATE (a)-[:KNOWS {w: a.n}]->(b)`)
	runWrite(t, e, `MATCH (a:P), (b:P) WHERE b.n = (a.n + 2) % 12 CREATE (a)-[:LIKES {w: 100 + a.n}]->(b)`)
	return e, ddl
}

// colHopQuery is a two-hop expansion whose RETURN is all scalar properties of
// the far endpoint, so it projects through the columnar fillers, and whose two
// destinations carry a bare label, so both hops gate their destination.
const colHopQuery = `MATCH (a:P {key: $key})-[:KNOWS]->(b:P)-[:KNOWS]->(c:P)
RETURN c.key AS c, c.n AS n`

// idHopQuery reads the ids of a relationship and of the far endpoint of one hop,
// so both cells an Expand boxes are observed.
const idHopQuery = `MATCH (a:P {key: $key})-[r:KNOWS|LIKES]->(b:P)
RETURN id(r) AS rid, id(b) AS bid, b.key AS b, r.w AS w`

// keyParam is the parameter map of the ring's queries for anchor k<i>.
func keyParam(i int) map[string]expr.Value {
	return map[string]expr.Value{"key": expr.StringValue(fmt.Sprintf("k%d", i))}
}

// colHopWant is [colHopQuery]'s answer for anchor i on the unmodified ring.
func colHopWant(i int) string {
	return fmt.Sprintf("%q|%d|", fmt.Sprintf("k%d", (i+2)%12), (i+2)%12)
}

// ringIDs returns the node id of every ring node k0..k11 and the relationship
// id of every KNOWS and LIKES arc, keyed "KNOWS:<from>" and "LIKES:<from>",
// read through queries the ring's assertions do not run.
func ringIDs(t *testing.T, e *Engine) (nodes, rels map[string]int64) {
	t.Helper()
	nodes, rels = map[string]int64{}, map[string]int64{}
	r, err := e.Run(context.Background(), `MATCH (n:P) RETURN n.key AS k, id(n) AS id`, nil)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		nodes[string(r.ValueAt(0).(expr.StringValue))] = int64(r.ValueAt(1).(expr.IntegerValue))
	}
	_ = r.Close()
	r, err = e.Run(context.Background(), `MATCH (a:P)-[x]->(:P) RETURN type(x) AS t, a.key AS k, id(x) AS id`, nil)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		rels[string(r.ValueAt(0).(expr.StringValue))+":"+string(r.ValueAt(1).(expr.StringValue))] = int64(r.ValueAt(2).(expr.IntegerValue))
	}
	_ = r.Close()
	if len(nodes) != 12 || len(rels) != 24 {
		t.Fatalf("fixture: %d ring nodes and %d ring arcs, want 12 and 24", len(nodes), len(rels))
	}
	for k, id := range nodes {
		if id < 256 {
			t.Fatalf("fixture: node %s has id %d, under 256: the boxer would not be exercised", k, id)
		}
	}
	for k, id := range rels {
		if id < 256 {
			t.Fatalf("fixture: relationship %s has id %d, under 256: the boxer would not be exercised", k, id)
		}
	}
	return nodes, rels
}

// idHopWant is [idHopQuery]'s answer for anchor i on the unmodified ring.
func idHopWant(i int, nodes, rels map[string]int64) string {
	k := fmt.Sprintf("k%d", i)
	b1, b2 := fmt.Sprintf("k%d", (i+1)%12), fmt.Sprintf("k%d", (i+2)%12)
	rows := []string{
		fmt.Sprintf("%d|%d|%q|%d|", rels["KNOWS:"+k], nodes[b1], b1, i),
		fmt.Sprintf("%d|%d|%q|%d|", rels["LIKES:"+k], nodes[b2], b2, 100+i),
	}
	sort.Strings(rows)
	return strings.Join(rows, "\n")
}

// TestBuildCost3345_ExecutionsStayPerExecution drives the cached plans of every
// changed path — the columnar two-hop with destination gates, the id-reading
// hop, the point lookup — across different parameters, a write between
// executions, index DDL between executions and the statement clock, and checks
// every answer. It also proves the paths are not vacuous: the ids are boxed by
// the batch boxer, the destination gate resolved its bitmaps, and the cached
// plan recorded a bind-plan hint, so later executions carve from a slab.
func TestBuildCost3345_ExecutionsStayPerExecution(t *testing.T) {
	e, ddl := padHopEngine(t)
	nodes, rels := ringIDs(t, e)

	before := expandDstLabelBitmapResolves.Load()
	for _, i := range []int{0, 5, 11, 5, 7, 3} {
		if got := reuseRows(t, e, colHopQuery, keyParam(i)); got != colHopWant(i) {
			t.Fatalf("columnar two-hop k%d: got %q, want %q", i, got, colHopWant(i))
		}
		if got, want := reuseRows(t, e, idHopQuery, keyParam(i)), idHopWant(i, nodes, rels); got != want {
			t.Fatalf("id hop k%d:\n got %q\nwant %q", i, got, want)
		}
	}
	if expandDstLabelBitmapResolves.Load() == before {
		t.Fatal("no destination gate resolved its bitmaps: the gate path was not exercised")
	}
	entry, ok := e.cache.get(planCacheKeyFor(colHopQuery))
	if !ok {
		t.Fatal("the columnar two-hop is not in the plan cache")
	}
	if entry.layouts.bindPlanHint.Load() == 0 {
		t.Fatal("the cached plan recorded no bind-plan hint: no execution carved a slab")
	}

	// A write between executions: the next execution reads the new snapshot.
	runWrite(t, e, `MATCH (:P {key: 'k4'})-[r:KNOWS]->(b:P) SET r.w = 40, b.key = 'k5x'`)
	runWrite(t, e, `MATCH (a:P {key: 'k5x'}), (c:P {key: 'k9'}) CREATE (a)-[:KNOWS]->(c)`)
	if got, want := reuseRows(t, e, colHopQuery, keyParam(4)), `"k6"|6|`+"\n"+`"k9"|9|`; got != want {
		t.Fatalf("columnar two-hop after the writes:\n got %q\nwant %q", got, want)
	}
	if got := reuseRows(t, e, idHopQuery, keyParam(4)); !strings.Contains(got, `|"k5x"|40|`) {
		t.Fatalf("id hop after the writes did not read the new snapshot: %q", got)
	}

	// Index DDL between executions, on the other engine: the plan stays cached
	// and neither loses nor adds a row.
	runWrite(t, ddl, `CREATE INDEX bc3345_p_n FOR (n:P) ON (n.n) OPTIONS {indexType: 'hash'}`)
	if got := reuseRows(t, e, colHopQuery, keyParam(7)); got != colHopWant(7) {
		t.Fatalf("after CREATE INDEX: got %q, want %q", got, colHopWant(7))
	}
	runWrite(t, ddl, `DROP INDEX bc3345_p_n`)
	if got := reuseRows(t, e, colHopQuery, keyParam(8)); got != colHopWant(8) {
		t.Fatalf("after DROP INDEX: got %q, want %q", got, colHopWant(8))
	}
	if _, still := e.cache.get(planCacheKeyFor(colHopQuery)); !still {
		t.Fatal("fixture: the DDL cleared this engine's plan cache; the DDL steps would be vacuous")
	}

	// The statement clock stays bound per execution on a gated, columnar-anchored
	// plan.
	const clockQ = `MATCH (a:P {key: $key})-[:KNOWS]->(c:P) RETURN c.key AS c, datetime() AS now, datetime() = datetime() AS same`
	first := reuseRows(t, e, clockQ, keyParam(1))
	time.Sleep(2 * time.Millisecond)
	second := reuseRows(t, e, clockQ, keyParam(1))
	if first == second {
		t.Fatalf("two statements 2 ms apart returned the same datetime(): %q", first)
	}
	for _, got := range []string{first, second} {
		if !strings.HasSuffix(got, "true|") || !strings.HasPrefix(got, `"k2"|`) {
			t.Fatalf("clock query answered %q", got)
		}
	}
}

// TestBuildCost3345_InterleavedExecutionsShareNoState holds the results of
// several executions of each cached plan open at once and reads them in an
// interleaved order: an execution's rows must stay its own while later
// executions of the same plan build and run. A slab slot, a filler set, a gate
// buffer or a boxed-id batch handed to two executions would show here as one
// execution reading another's values.
func TestBuildCost3345_InterleavedExecutionsShareNoState(t *testing.T) {
	e, _ := padHopEngine(t)
	nodes, rels := ringIDs(t, e)
	pl, _ := pointLookupEngine(t)
	ctx := context.Background()

	type open struct {
		res  *Result
		want string
		rows []string
	}
	var opens []*open
	start := func(eng *Engine, q string, p map[string]expr.Value, want string) {
		t.Helper()
		r, err := eng.Run(ctx, q, p)
		if err != nil {
			t.Fatalf("Run(%q): %v", q, err)
		}
		opens = append(opens, &open{res: r, want: want})
	}
	for _, i := range []int{1, 6, 9} {
		start(e, colHopQuery, keyParam(i), colHopWant(i))
		start(e, idHopQuery, keyParam(i), idHopWant(i, nodes, rels))
		start(pl, pointLookupQuery, map[string]expr.Value{"id": expr.StringValue(fmt.Sprintf("c%d", 10*i))},
			fmt.Sprintf("%q|%q|%v|%v|", fmt.Sprintf("c%d", 10*i), fmt.Sprintf("o%d", 10*i), expr.FloatValue(float64(10*i)), expr.IntegerValue(2012+(10*i)%3)))
	}
	// Read one row of each in turn until all are drained.
	for progressed := true; progressed; {
		progressed = false
		for _, o := range opens {
			if o.res == nil || !o.res.Next() {
				continue
			}
			progressed = true
			var b strings.Builder
			for c := range o.res.Columns() {
				fmt.Fprintf(&b, "%v|", o.res.ValueAt(c))
			}
			o.rows = append(o.rows, b.String())
		}
	}
	for n, o := range opens {
		if err := o.res.Err(); err != nil {
			t.Fatalf("execution %d: %v", n, err)
		}
		_ = o.res.Close()
		sort.Strings(o.rows)
		if got := strings.Join(o.rows, "\n"); got != o.want {
			t.Errorf("execution %d:\n got %q\nwant %q", n, got, o.want)
		}
	}
}

// TestBuildCost3345_ConcurrentExecutions runs eight goroutines over the cached
// plans of every changed path, each with its own parameters, and checks every
// answer; under -race it also proves the slab, the filler set, the gate and the
// boxer are never shared between executions.
func TestBuildCost3345_ConcurrentExecutions(t *testing.T) {
	e, _ := padHopEngine(t)
	nodes, rels := ringIDs(t, e)
	pl, _ := pointLookupEngine(t)
	const workers, rounds = 8, 10
	var wg sync.WaitGroup
	errs := make(chan string, workers)
	run := func(eng *Engine, q string, p map[string]expr.Value) string {
		r, err := eng.Run(context.Background(), q, p)
		if err != nil {
			return err.Error()
		}
		defer func() { _ = r.Close() }()
		var rows []string
		for r.Next() {
			var b strings.Builder
			for c := range r.Columns() {
				fmt.Fprintf(&b, "%v|", r.ValueAt(c))
			}
			rows = append(rows, b.String())
		}
		if err := r.Err(); err != nil {
			return err.Error()
		}
		sort.Strings(rows)
		return strings.Join(rows, "\n")
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				k := (w*rounds + r) % 12
				if got := run(e, colHopQuery, keyParam(k)); got != colHopWant(k) {
					errs <- fmt.Sprintf("worker %d: columnar two-hop k%d: got %q, want %q", w, k, got, colHopWant(k))
					return
				}
				if got, want := run(e, idHopQuery, keyParam(k)), idHopWant(k, nodes, rels); got != want {
					errs <- fmt.Sprintf("worker %d: id hop k%d:\n got %q\nwant %q", w, k, got, want)
					return
				}
				c := (w*rounds + r) % 100
				want := fmt.Sprintf("%q|%q|%v|%v|", fmt.Sprintf("c%d", c), fmt.Sprintf("o%d", c), expr.FloatValue(float64(c)), expr.IntegerValue(2012+c%3))
				if got := run(pl, pointLookupQuery, map[string]expr.Value{"id": expr.StringValue(fmt.Sprintf("c%d", c))}); got != want {
					errs <- fmt.Sprintf("worker %d: point lookup c%d: got %q, want %q", w, c, got, want)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Error(msg)
	}
}

// pointLookupAllocBound3345 is the most a cached execution of [pointLookupQuery]
// may allocate, the drain included. Measured at 34 after rmp #3345 and 42 before
// it, both at 443fe0cc and at d40860d2 (after rmp #3347), on the same fixture,
// so the bound fails on the old build.
const pointLookupAllocBound3345 = 36

// colHopAllocBound3345 is the most a cached execution of [colHopQuery] may
// allocate, the drain included. Measured at 49 after rmp #3345 integrated over
// rmp #3347, 60 at d40860d2 (rmp #3347 alone) and 63 at 443fe0cc, so the bound
// fails on both older builds.
const colHopAllocBound3345 = 52

// TestBuildCost3345_PointLookupAllocBound pins the allocation cost of one
// execution of a cached point lookup and of a cached columnar two-hop. Serial:
// AllocsPerRun panics in a parallel test.
func TestBuildCost3345_PointLookupAllocBound(t *testing.T) {
	pl, _ := pointLookupEngine(t)
	e, _ := padHopEngine(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		eng   *Engine
		q     string
		p     map[string]expr.Value
		first expr.Value
		bound int
	}{
		{"point lookup", pl, pointLookupQuery, map[string]expr.Value{"id": expr.StringValue("c42")}, expr.StringValue("c42"), pointLookupAllocBound3345},
		{"columnar two-hop", e, colHopQuery, keyParam(3), expr.StringValue("k5"), colHopAllocBound3345},
	} {
		run := func() {
			res, err := tc.eng.Run(ctx, tc.q, tc.p)
			if err != nil {
				t.Fatal(err)
			}
			if !res.Next() || res.ValueAt(0) != tc.first {
				t.Fatalf("%s: wrong answer", tc.name)
			}
			_ = res.Close()
		}
		run()
		if got := testing.AllocsPerRun(200, run); got > float64(tc.bound) {
			t.Errorf("a cached %s allocates %.0f times per execution, want at most %d", tc.name, got, tc.bound)
		}
	}
}

// TestAllocBindPlan_SlabSlotsAreFreshAndDistinct pins the slab contract: a build
// with a hint of n carves its first n plans from one slab, every slot is a fresh
// zero plan handed out once, plans past the hint are allocated one by one, and a
// worker copy of the build options never takes a slot of its parent's slab.
func TestAllocBindPlan_SlabSlotsAreFreshAndDistinct(t *testing.T) {
	b := &buildOpts{bindPlanHint: 4}
	var plans []*rowBindPlan
	for i := 0; i < 3; i++ {
		plans = append(plans, newRowBindPlan(rowSchema{}, b, nil, nil))
	}
	w := b.forWorker()
	if w.bindPlanSlab != nil || w.bindPlanHint != 0 || w.bindPlansMade != 0 {
		t.Fatalf("forWorker kept the slab state: %d slots, hint %d, made %d", len(w.bindPlanSlab), w.bindPlanHint, w.bindPlansMade)
	}
	wp := newRowBindPlan(rowSchema{}, w, nil, nil)
	plans = append(plans, newRowBindPlan(rowSchema{}, b, nil, nil), newRowBindPlan(rowSchema{}, b, nil, nil))
	if len(b.bindPlanSlab) != 0 {
		t.Fatalf("%d slots left after the hinted four plans", len(b.bindPlanSlab))
	}
	// The first four are consecutive slots of one array; the fifth is not.
	for i := 1; i < 4; i++ {
		if d := uintptrOf(plans[i]) - uintptrOf(plans[i-1]); d != sizeofRowBindPlan() {
			t.Fatalf("plan %d is not the slot after plan %d (distance %d)", i, i-1, d)
		}
	}
	if d := uintptrOf(plans[4]) - uintptrOf(plans[3]); d == sizeofRowBindPlan() {
		t.Fatal("the plan past the hint came from the slab")
	}
	seen := map[*rowBindPlan]bool{wp: true}
	for i, p := range plans {
		if seen[p] {
			t.Fatalf("plan %d was handed out twice", i)
		}
		seen[p] = true
		if p.bopts != b || p.prog.Load() != nil || p.key != nil || p.fresh {
			t.Fatalf("plan %d is not a fresh plan of this build", i)
		}
	}
	if wp.bopts != w {
		t.Fatal("the worker's plan does not belong to the worker's options")
	}

	var lm layoutMemo
	lm.noteBindPlans(3)
	lm.noteBindPlans(2)
	if got := lm.bindPlanHint.Load(); got != 3 {
		t.Fatalf("hint %d after 3 then 2, want 3 (monotonic)", got)
	}
	lm.noteBindPlans(10 * bindPlanHintMax)
	if got := lm.bindPlanHint.Load(); got != bindPlanHintMax {
		t.Fatalf("hint %d, want the ceiling %d", got, bindPlanHintMax)
	}
	var nilMemo *layoutMemo
	nilMemo.noteBindPlans(5) // must not panic
	if got := nilMemo.dupKey("a"); got != "a__dup" {
		t.Fatalf("nil memo dup key %q", got)
	}
	if got, again := lm.dupKey("a"), lm.dupKey("a"); got != "a__dup" || again != got {
		t.Fatalf("memo dup key %q then %q", got, again)
	}
}

// TestScalarPropFills_MatchPerItemFillers pins that the shared fillers of a
// columnar projection write exactly what the per-item closures they replaced
// write, on both input paths: a resolvable node id, a non-node cell, a NULL and
// a node id that does not exist all land identically, column by column.
func TestScalarPropFills_MatchPerItemFillers(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	e := NewEngine(g)
	runWrite(t, e, `CREATE (:Q {s: 'x', i: 7, f: 1.5}), (:Q {s: 'y'})`)
	rv := g.ReadAt(nil)
	var ids []int64
	r, err := e.Run(context.Background(), `MATCH (n:Q) RETURN id(n) AS id ORDER BY id`, nil)
	if err != nil {
		t.Fatal(err)
	}
	for r.Next() {
		ids = append(ids, int64(r.ValueAt(0).(expr.IntegerValue)))
	}
	_ = r.Close()
	fallback := func(c int) func(exec.Row) (expr.Value, error) {
		return func(row exec.Row) (expr.Value, error) {
			return expr.StringValue(fmt.Sprintf("fallback%d:%v", c, row[0])), nil
		}
	}
	props := []string{"s", "i", "f", "missing"}
	set := make(scalarPropFills, len(props))
	for c, p := range props {
		set[c] = scalarPropFillItem{g: rv, fallback: fallback(c), propName: p, nodeCol: 0}
	}
	rows := []exec.Row{
		{expr.IntegerValue(ids[0])},
		{expr.IntegerValue(ids[1])},
		{expr.StringValue("not a node")},
		{expr.Null},
		{expr.IntegerValue(1 << 40)},
	}

	// Row input.
	got, want := exec.NewDynamicChunk(len(rows), len(props)), exec.NewDynamicChunk(len(rows), len(props))
	shared := set.rowFillers()
	for _, row := range rows {
		for c, p := range props {
			if err := shared[c](row, got, c); err != nil {
				t.Fatal(err)
			}
			if err := buildScalarPropertyFiller(0, p, rv, fallback(c))(row, want, c); err != nil {
				t.Fatal(err)
			}
		}
	}
	sameChunk(t, "row input", got, want, len(rows), len(props))

	// Chunk input: node ids as a raw int64 column, plus the boxed fallback for an
	// id that does not exist.
	src := exec.NewChunk(len(rows), expr.KindInteger)
	src.PutInt64(0, ids[0])
	src.PutInt64(0, ids[1])
	src.PutInt64(0, 1<<40)
	got, want = exec.NewDynamicChunk(3, len(props)), exec.NewDynamicChunk(3, len(props))
	sharedChunk := set.chunkFillers()
	for row := 0; row < src.Len(); row++ {
		for c, p := range props {
			if err := sharedChunk[c](src, row, got, c); err != nil {
				t.Fatal(err)
			}
			if err := buildScalarPropertyChunkFiller(0, p, rv, fallback(c))(src, row, want, c); err != nil {
				t.Fatal(err)
			}
		}
	}
	sameChunk(t, "chunk input", got, want, src.Len(), len(props))
}

// sameChunk fails t unless got and want hold the same boxed cells.
func sameChunk(t *testing.T, name string, got, want *exec.Chunk, rows, cols int) {
	t.Helper()
	if got.Len() != rows || want.Len() != rows {
		t.Fatalf("%s: %d and %d rows, want %d", name, got.Len(), want.Len(), rows)
	}
	for r := 0; r < rows; r++ {
		for c := 0; c < cols; c++ {
			if g, w := got.BoxCell(c, r), want.BoxCell(c, r); !expr.Equivalent(g, w) || g.String() != w.String() {
				t.Fatalf("%s: row %d column %d: got %v, want %v", name, r, c, g, w)
			}
		}
	}
}

// TestDstLabelBitmapAdmit_ConcurrentFirstUse calls one pure-snapshot destination
// gate from eight goroutines at once, from its very first call, and checks
// every answer against the label bag; under -race it proves the single-resolver
// publication of the bitmaps into the gate's own buffer.
func TestDstLabelBitmapAdmit_ConcurrentFirstUse(t *testing.T) {
	e, _ := padHopEngine(t)
	snap := e.g.BeginRead()
	defer e.g.EndRead(snap)
	rv := e.g.ReadAt(snap)
	var sc readBuildScaffold
	_, labelSrc, _ := sc.init(context.Background(), e, rv, nil)
	res := pureSnapshotLabelResolver(rv, labelSrc)
	if res == nil {
		t.Fatal("fixture: the view is not a pure snapshot read; the bitmap gate would not be built")
	}
	// Exactly the gate makeExpandDstLabelAdmit builds for this view, kept as a
	// struct so its state can be inspected.
	gate := &dstLabelBitmapAdmit{res: res, g: rv, names: []string{"P", "P"}}
	const maxID = graph.NodeID(640) // past the 612 nodes of the fixture
	var wg sync.WaitGroup
	errs := make(chan string, 8)
	for w := 0; w < 8; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for id := maxID - 1 - graph.NodeID(w); id > 0; id-- {
				if got, want := gate.admit(id), rv.HasNodeLabelByID(id, "P"); got != want {
					errs <- fmt.Sprintf("worker %d: node %d admitted %v, want %v", w, id, got, want)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
	if gate.state.Load() != dstBitmapsResolved || len(gate.bms) != 2 || &gate.bms[0] != &gate.bmBuf[0] {
		t.Fatal("the gate did not publish its bitmaps from its own buffer")
	}
}

// uintptrOf is p's address, for the slab-adjacency checks.
func uintptrOf(p *rowBindPlan) uintptr { return uintptr(unsafe.Pointer(p)) } //nolint:gosec // address comparison only; nothing is dereferenced

// sizeofRowBindPlan is the size of one slab slot.
func sizeofRowBindPlan() uintptr {
	var z rowBindPlan
	return unsafe.Sizeof(z)
}
