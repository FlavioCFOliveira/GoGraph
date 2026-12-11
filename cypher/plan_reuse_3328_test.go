package cypher

// plan_reuse_3328_test.go — regression gates for rmp #3328 (the reverse→forward
// position table built once per cached CSR pair, not once per execution) and
// rmp #3329 (a cached point lookup resolves its covering index and its fused
// bind program once, not once per execution).
//
// Layer: short.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// reuseRows runs q with params on e and returns its rows rendered and sorted.
func reuseRows(t *testing.T, e *Engine, q string, params map[string]expr.Value) string {
	t.Helper()
	r, err := e.Run(context.Background(), q, params)
	if err != nil {
		t.Fatalf("Run(%q): %v", q, err)
	}
	var rows []string
	for r.Next() {
		var b strings.Builder
		for i := range r.Columns() {
			fmt.Fprintf(&b, "%v|", r.ValueAt(i))
		}
		rows = append(rows, b.String())
	}
	if err := r.Err(); err != nil {
		t.Fatalf("Run(%q): %v", q, err)
	}
	_ = r.Close()
	sort.Strings(rows)
	return strings.Join(rows, "\n")
}

// keyRows renders single-string-column rows as [reuseRows] does.
func keyRows(keys ...string) string {
	rows := make([]string, len(keys))
	for i, k := range keys {
		rows[i] = fmt.Sprintf("%q|", k)
	}
	sort.Strings(rows)
	return strings.Join(rows, "\n")
}

// revToFwdTreeEngine builds a two-level :PARENT tree under 'root' with three
// :T leaves per child, each classified by one :C node, and returns its engine.
func revToFwdTreeEngine(t *testing.T) *Engine {
	t.Helper()
	e := NewEngine(lpg.New[string, float64](adjlist.Config{}))
	runWrite(t, e, `CREATE (:T {code: 'root'})`)
	runWrite(t, e, `MATCH (r:T {code: 'root'}) UNWIND range(0, 2) AS i CREATE (:T {code: 'm' + toString(i)})-[:PARENT]->(r)`)
	runWrite(t, e, `MATCH (m:T) WHERE m.code STARTS WITH 'm' UNWIND range(0, 2) AS j
		CREATE (:C {k: m.code + '_' + toString(j)})-[:CLASSIFIED_AS]->(:T {code: m.code + '_' + toString(j)})-[:PARENT]->(m)`)
	return e
}

const revToFwdVLEQuery = `MATCH (r:T {code: $code})<-[:PARENT*0..3]-(:T)<-[:CLASSIFIED_AS]-(c:C) RETURN c.k AS k`

// TestRevToFwdShared_BuiltOncePerPair pins rmp #3328's acceptance criteria:
// repeated executions of reverse-traversing searches over an unchanged graph
// build the reverse→forward table ONCE — variable-length expand and shortestPath
// alike — and a write that yields a new pair rebuilds it, with the new topology
// in the answer.
func TestRevToFwdShared_BuiltOncePerPair(t *testing.T) {
	e := revToFwdTreeEngine(t)
	root := map[string]expr.Value{"code": expr.StringValue("root")}
	wantRoot := keyRows("m0_0", "m0_1", "m0_2", "m1_0", "m1_1", "m1_2", "m2_0", "m2_1", "m2_2")
	for i := 0; i < 4; i++ {
		if got := reuseRows(t, e, revToFwdVLEQuery, root); got != wantRoot {
			t.Fatalf("execution %d: got\n%s\nwant\n%s", i, got, wantRoot)
		}
	}
	if got := reuseRows(t, e, revToFwdVLEQuery, map[string]expr.Value{"code": expr.StringValue("m1")}); got != keyRows("m1_0", "m1_1", "m1_2") {
		t.Fatalf("m1: got\n%s", got)
	}
	if n := e.csrPairCache.revToFwdBuilds.Load(); n != 1 {
		t.Fatalf("%d reverse→forward table builds over repeated executions on one pair, want 1", n)
	}

	// A new edge is a new pair: the table must be rebuilt for it, and the answer
	// must include the new arc.
	runWrite(t, e, `MATCH (m:T {code: 'm0'}) CREATE (:C {k: 'new'})-[:CLASSIFIED_AS]->(:T {code: 'm0_9'})-[:PARENT]->(m)`)
	if got := reuseRows(t, e, revToFwdVLEQuery, map[string]expr.Value{"code": expr.StringValue("m0")}); got != keyRows("m0_0", "m0_1", "m0_2", "new") {
		t.Fatalf("after write: got\n%s", got)
	}
	if n := e.csrPairCache.revToFwdBuilds.Load(); n != 2 {
		t.Fatalf("%d table builds after a topology write, want 2 (one per pair)", n)
	}
}

// TestRevToFwdShared_ShortestPathUsesTheSharedTable pins the shortestPath wiring
// of rmp #3328: repeated reverse shortestPath executions build the table once.
func TestRevToFwdShared_ShortestPathUsesTheSharedTable(t *testing.T) {
	e := revToFwdTreeEngine(t)
	const sp = `MATCH (a:C {k: 'm2_1'}), (r:T {code: 'root'}) MATCH p = shortestPath((r)<-[*]-(a)) RETURN length(p) AS n`
	const allSP = `MATCH (a:C {k: 'm2_1'}), (r:T {code: 'root'}) MATCH p = allShortestPaths((r)<-[*]-(a)) RETURN length(p) AS n`
	for i := 0; i < 3; i++ {
		if got := reuseRows(t, e, sp, nil); got != "3|" {
			t.Fatalf("shortestPath: got %q, want %q", got, "3|")
		}
		if got := reuseRows(t, e, allSP, nil); got != "3|" {
			t.Fatalf("allShortestPaths: got %q, want %q", got, "3|")
		}
	}
	if n := e.csrPairCache.revToFwdBuilds.Load(); n != 1 {
		t.Fatalf("%d table builds over repeated reverse shortest-path executions, want 1", n)
	}
}

// TestRevToFwdShared_ConcurrentFirstUseBuildsOnce pins the cold-burst bound: many
// readers asking for the table of one cached pair at once share one build.
func TestRevToFwdShared_ConcurrentFirstUseBuildsOnce(t *testing.T) {
	e := revToFwdTreeEngine(t)
	// Cache the pair first, with a forward-only traversal that builds no table, so
	// every reader below resolves the SAME pair and only the table is cold.
	_ = reuseRows(t, e, `MATCH (c:C)-[:CLASSIFIED_AS]->(x) RETURN count(x) AS n`, nil)
	if n := e.csrPairCache.revToFwdBuilds.Load(); n != 0 {
		t.Fatalf("fixture: a forward-only query built %d tables", n)
	}
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.Run(context.Background(), revToFwdVLEQuery, map[string]expr.Value{"code": expr.StringValue("root")})
			if err != nil {
				errs <- err
				return
			}
			n := 0
			for r.Next() {
				n++
			}
			if err := r.Err(); err != nil {
				errs <- err
				return
			}
			_ = r.Close()
			if n != 9 {
				errs <- fmt.Errorf("got %d rows, want 9", n)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if n := e.csrPairCache.revToFwdBuilds.Load(); n != 1 {
		t.Fatalf("%d table builds for %d concurrent readers of one pair, want 1", n, workers)
	}
}

// TestRevToFwdFor_ServesOnlyTheCachedPair pins the identity rule: the cache never
// hands a table to a pair it does not hold, and the table it hands is exactly the
// one an operator would build itself.
func TestRevToFwdFor_ServesOnlyTheCachedPair(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	e := NewEngine(g)
	runWrite(t, e, `CREATE (:A)-[:R]->(:B)<-[:R]-(:A)`)
	f, r := csrPairCached(e.csrPairCache, g.ReadAt(nil))
	other, otherRev := csrPairFromGraph(g.ReadAt(nil))
	if got := e.csrPairCache.revToFwdFor(other, otherRev); got != nil {
		t.Fatal("a pair the cache does not hold was served a table")
	}
	if got := e.csrPairCache.revToFwdFor(f, otherRev); got != nil {
		t.Fatal("a mixed pair was served a table")
	}
	var nilCache *csrPairCache
	if got := nilCache.revToFwdFor(f, r); got != nil {
		t.Fatal("a nil cache served a table")
	}
	got := e.csrPairCache.revToFwdFor(f, r)
	want := exec.BuildRevToFwd(f, r)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("shared table %v, want %v", got, want)
	}
}

// pointLookupEngine returns an engine over a graph of :Contract nodes whose key is
// served by a constraint-backed index NOT named "<label>_<prop>_hash", among
// several unrelated indexes, the Portal BASE catalog shape — together with a
// second engine over the same graph for DDL, so the plan cache of the first is
// not cleared and only the catalog epoch can invalidate its memo.
func pointLookupEngine(t *testing.T) (e, ddl *Engine) {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	e = NewEngine(g)
	e.countMemoHitsForTest = true // the memo hit counters are off in production (rmp #3363)
	ddl = NewEngine(g)
	runWrite(t, e, `UNWIND range(0, 99) AS i CREATE (:Contract {contractId: 'c' + toString(i), object: 'o' + toString(i), price: toFloat(i), year: 2012 + i % 3})`)
	for i := 0; i < 4; i++ {
		runWrite(t, ddl, fmt.Sprintf("CREATE CONSTRAINT pb_l%d_key FOR (n:L%d) REQUIRE n.key IS UNIQUE", i, i))
	}
	runWrite(t, ddl, `CREATE INDEX pb_contract_year FOR (n:Contract) ON (n.year) OPTIONS {indexType: 'btree'}`)
	runWrite(t, ddl, `CREATE INDEX pb_contract_id FOR (n:Contract) ON (n.contractId) OPTIONS {indexType: 'hash'}`)
	return e, ddl
}

const pointLookupQuery = `MATCH (c:Contract {contractId: $id})
RETURN c.contractId AS contract, c.object AS object, c.price AS awarded, c.year AS year`

// TestCoveringHashIndexes_ResolvedOncePerCatalogEpoch pins rmp #3329's index
// criteria: repeated executions of a cached point lookup do not walk the index
// catalog again, and an index dropped or created between executions — with the
// plan still cached — never loses or adds a row, because the catalog epoch
// re-resolves the list.
func TestCoveringHashIndexes_ResolvedOncePerCatalogEpoch(t *testing.T) {
	e, ddl := pointLookupEngine(t)
	param := func(i int) map[string]expr.Value {
		return map[string]expr.Value{"id": expr.StringValue(fmt.Sprintf("c%d", i))}
	}
	want := func(i int) string {
		return fmt.Sprintf("%q|%q|%v|%d|", fmt.Sprintf("c%d", i), fmt.Sprintf("o%d", i), expr.FloatValue(float64(i)), 2012+i%3)
	}
	const executions = 6
	for i := 0; i < executions; i++ {
		if got := reuseRows(t, e, pointLookupQuery, param(i)); got != want(i) {
			t.Fatalf("execution %d: got %q, want %q", i, got, want(i))
		}
	}
	entry, ok := e.cache.get(planCacheKeyFor(pointLookupQuery))
	if !ok {
		t.Fatal("query is not in the plan cache")
	}
	memo := &entry.accessPaths
	if walks := memo.hashSeekWalks.Load(); walks != 1 {
		t.Fatalf("%d catalog walks over %d executions of one cached plan, want 1", walks, executions)
	}
	if hits := memo.hashSeekHits.Load(); hits < executions-1 {
		t.Fatalf("%d memo hits over %d executions, want at least %d", hits, executions, executions-1)
	}
	if subs, _ := hashSeekList(t, memo, "Contract", "contractId"); len(subs) != 1 {
		t.Fatalf("%d covering hash indexes resolved, want 1", len(subs))
	}

	runWrite(t, ddl, `DROP INDEX pb_contract_id`)
	if _, still := e.cache.get(planCacheKeyFor(pointLookupQuery)); !still {
		t.Fatal("fixture: DDL on another engine cleared this engine's plan cache; the test would be vacuous")
	}
	if got := reuseRows(t, e, pointLookupQuery, param(7)); got != want(7) {
		t.Fatalf("after DROP INDEX: got %q, want %q", got, want(7))
	}
	// With no covering index left the access-path memo routes the Selection to
	// the scan before the seek is tried, so the stored list is not re-resolved;
	// what matters is that it is filed under a superseded epoch, so no execution
	// can be served it.
	if _, epoch := hashSeekList(t, memo, "Contract", "contractId"); epoch == e.g.IndexManager().CatalogEpoch() {
		t.Fatal("after DROP INDEX: the list naming the dropped index is still filed under the current epoch")
	}

	runWrite(t, ddl, `CREATE INDEX pb_contract_id2 FOR (n:Contract) ON (n.contractId) OPTIONS {indexType: 'hash'}`)
	if got := reuseRows(t, e, pointLookupQuery, param(9)); got != want(9) {
		t.Fatalf("after CREATE INDEX: got %q, want %q", got, want(9))
	}
	subs, epoch := hashSeekList(t, memo, "Contract", "contractId")
	if len(subs) != 1 || epoch != e.g.IndexManager().CatalogEpoch() {
		t.Fatalf("after CREATE INDEX: %d covering indexes listed at epoch %d (current %d), want 1 at the current epoch",
			len(subs), epoch, e.g.IndexManager().CatalogEpoch())
	}
	if walks := memo.hashSeekWalks.Load(); walks != 2 {
		t.Fatalf("%d catalog walks, want 2 (one per catalog epoch at which the seek was tried)", walks)
	}

	// Dropping the index the cached list names while another still covers the
	// coordinate: the seek is tried again, so the list must be re-resolved to the
	// survivor and never name the dropped index.
	runWrite(t, ddl, `CREATE INDEX pb_contract_id3 FOR (n:Contract) ON (n.contractId) OPTIONS {indexType: 'hash'}`)
	runWrite(t, ddl, `DROP INDEX pb_contract_id2`)
	if got := reuseRows(t, e, pointLookupQuery, param(42)); got != want(42) {
		t.Fatalf("after dropping the listed index: got %q, want %q", got, want(42))
	}
	survivor, err := e.g.IndexManager().GetIndex("pb_contract_id3")
	if err != nil {
		t.Fatal(err)
	}
	v, _ := memo.hashSeek.Load(hashSeekKey{label: "Contract", prop: "contractId"})
	vd := v.(*hashSeekCandidates)
	if len(vd.subs) != 1 || vd.subs[0] != survivor {
		t.Fatalf("after dropping the listed index: the list holds %d indexes, want only the survivor", len(vd.subs))
	}
}

// hashSeekList returns the kinds of the memoised covering-index list of
// (label, prop) and the catalog epoch it is filed under.
func hashSeekList(t *testing.T, memo *accessPathMemo, label, prop string) ([]string, uint64) {
	t.Helper()
	v, ok := memo.hashSeek.Load(hashSeekKey{label: label, prop: prop})
	if !ok {
		t.Fatalf("no memoised resolution for (%s, %s)", label, prop)
	}
	vd := v.(*hashSeekCandidates)
	out := make([]string, len(vd.subs))
	for i, s := range vd.subs {
		out[i] = s.Kind()
	}
	return out, vd.epoch
}

// TestProjRowBinder_ReusesFusedProgramAcrossExecutions pins rmp #3329's bind
// criterion: two builds of one projection body over the same memoised analyses —
// two executions of one cached plan — share the fusion union and the fused bind
// program, rather than resolving a fresh one each time.
func TestProjRowBinder_ReusesFusedProgramAcrossExecutions(t *testing.T) {
	rs := newRowSchema(map[string]int{"r": 0})
	useA := map[string]*nodeScalarUse{"r": fusionUse([]string{"a"}, nil)}
	useB := map[string]*nodeScalarUse{"r": fusionUse([]string{"b"}, nil)}
	site := new(int) // stands in for the projection's first item
	bopts := &buildOpts{layoutMemo: &layoutMemo{counting: true}}
	build := func() *bindProgram {
		t.Helper()
		items := []fusableProjItem{{idx: 0, use: useA}, {idx: 1, use: useB}}
		b, fns := newProjRowBinder(site, items, rs, nil, nil, nil, bopts)
		if b == nil || len(fns) != 2 {
			t.Fatal("two mergeable items were not fused")
		}
		bopts.flushBindPlans()
		return b.bp.program()
	}
	first, second := build(), build()
	if first != second {
		t.Fatal("the second execution resolved a fresh fused program instead of reusing the stored one")
	}
	if bopts.layoutMemo.fusionHits.Load() != 1 {
		t.Fatalf("fusion decision consulted %d times from the memo, want 1", bopts.layoutMemo.fusionHits.Load())
	}

	// Different analyses at the same site must not be served the stored union.
	useC := map[string]*nodeScalarUse{"r": fusionUse([]string{"c"}, nil)}
	items := []fusableProjItem{{idx: 0, use: useA}, {idx: 1, use: useC}}
	b, _ := newProjRowBinder(site, items, rs, nil, nil, nil, bopts)
	if b == nil {
		t.Fatal("two mergeable items were not fused")
	}
	if _, ok := b.bp.scalarUse["r"].keys["c"]; !ok {
		t.Fatal("a body with different analyses was served the stored union")
	}
}

// TestPointLookup_CachedExecutionsMatchFreshEngine checks the point-lookup shape
// end to end: every execution of the cached plan returns what a fresh engine
// returns.
func TestPointLookup_CachedExecutionsMatchFreshEngine(t *testing.T) {
	e, _ := pointLookupEngine(t)
	for i := 0; i < 5; i++ {
		p := map[string]expr.Value{"id": expr.StringValue(fmt.Sprintf("c%d", i*11))}
		fresh, _ := pointLookupEngine(t)
		if got, want := reuseRows(t, e, pointLookupQuery, p), reuseRows(t, fresh, pointLookupQuery, p); got != want {
			t.Fatalf("execution %d: cached %q, fresh %q", i, got, want)
		}
	}
}
