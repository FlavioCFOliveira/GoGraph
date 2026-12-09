package cypher

// expand_typed_3332_test.go — engine-level gates for the typed Expand batch:
// the shared relationship-type index (rmp #3332), the destination label push
// with its snapshot-bitmap probe (rmp #3333) and the unread relationship column
// (rmp #3334).
//
// Layer: short.

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// typedHubGraph builds hubs whose runs mix three relationship types well beyond
// the typed walk's minimum run, with parallel edges and self-loops:
//
//	(:H)-[:A|B|C]->(:N)   hub out-runs
//	(:N)-[:A|B|C]->(:H)   hub in-runs
//	(:H)-[:A]->(:H)        hub to hub, so a two-hop cycle closes
func typedHubGraph(t testing.TB) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	node := func(k, label string) {
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
		if err := g.SetNodeLabel(k, label); err != nil {
			t.Fatalf("SetNodeLabel: %v", err)
		}
		if err := g.SetNodeProperty(k, "k", lpg.StringValue(k)); err != nil {
			t.Fatalf("SetNodeProperty: %v", err)
		}
	}
	edge := func(s, d, typ string) {
		if err := g.AddEdgeLabeled(s, d, 1, typ); err != nil {
			t.Fatalf("AddEdgeLabeled: %v", err)
		}
	}
	types := []string{"A", "B", "C", "C", "B", "C"}
	for h := 0; h < 3; h++ {
		node("h"+strconv.Itoa(h), "H")
	}
	for i := 0; i < 30; i++ {
		node("n"+strconv.Itoa(i), "N")
	}
	for h := 0; h < 3; h++ {
		hk := "h" + strconv.Itoa(h)
		for i := 0; i < 30; i++ {
			nk := "n" + strconv.Itoa((i*7+h)%30)
			edge(hk, nk, types[(i+h)%len(types)])
			edge(nk, hk, types[(i+2*h)%len(types)])
		}
		edge(hk, "h"+strconv.Itoa((h+1)%3), "A")
		edge(hk, "n3", "A") // a parallel A edge
		edge(hk, hk, "B")   // a self-loop
	}
	return g
}

// orderedRows runs q on e and renders its rows in EMITTED order.
func orderedRows(t *testing.T, e *Engine, q string) []string {
	t.Helper()
	r, err := e.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("Run(%q): %v", q, err)
	}
	defer func() { _ = r.Close() }()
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
	return rows
}

// typedDiffQueries are the shapes the typed walk must answer exactly as the full
// scan does, rows and order.
var typedDiffQueries = []string{
	"MATCH (h:H)-[r:A]->(n) RETURN h.k, id(r), n.k",
	"MATCH (h:H)<-[r:B]-(n) RETURN h.k, id(r), n.k",
	"MATCH (h:H)-[r:C]-(n) RETURN h.k, id(r), n.k",
	"MATCH (h:H)-[r:A|B]->(n) RETURN h.k, id(r), type(r), n.k",
	"MATCH (h:H)<-[r:A|C]-(n) RETURN h.k, id(r), type(r), n.k",
	"MATCH (h:H)-[r:B|C]-(n) RETURN h.k, id(r), type(r), n.k",
	"MATCH (a:H)-[:A]->(b:H)-[:A]->(c:H)-[:A]->(a) RETURN a.k, b.k, c.k",
	"MATCH (a:H)-[r1:A]->(b)<-[r2:A]-(c) RETURN a.k, id(r1), id(r2), c.k",
	"MATCH (h:H)-[:NOSUCH]->(n) RETURN h.k, n.k",
	"MATCH (h:H) MATCH (h)-[:B]->(n:N) RETURN h.k, n.k",
	"MATCH (h:H)-[:B]->(n:N) RETURN h.k, count(*)",
}

// TestRelTypeIndex_DifferentialVsFullScan is the engine-level correctness gate
// of rmp #3332: the same graph and queries under an engine walking the type
// index and one held on the full scan return identical rows in identical order,
// and the first engine really built the index.
func TestRelTypeIndex_DifferentialVsFullScan(t *testing.T) {
	g := typedHubGraph(t)
	typed := NewEngine(g)
	scan := NewEngine(g)
	scan.disableRelTypeIndexForTest = true
	for _, q := range typedDiffQueries {
		got, want := orderedRows(t, typed, q), orderedRows(t, scan, q)
		if !slices.Equal(got, want) {
			t.Fatalf("%s\n typed: %v\n  scan: %v", q, got, want)
		}
		if len(want) == 0 && !strings.Contains(q, "NOSUCH") {
			t.Fatalf("%s returned nothing, so it compares nothing", q)
		}
	}
	if n := typed.csrPairCache.relTypeIndexBuilds.Load(); n != 1 {
		t.Fatalf("typed engine built %d type indexes over one pair, want 1", n)
	}
	if n := scan.csrPairCache.relTypeIndexBuilds.Load(); n != 0 {
		t.Fatalf("the full-scan engine built %d type indexes", n)
	}
}

// TestRelTypeIndex_ConcurrentFirstUseBuildsOnce pins the cold-burst bound: many
// readers of one cached pair asking for its type index share one build.
func TestRelTypeIndex_ConcurrentFirstUseBuildsOnce(t *testing.T) {
	e := NewEngine(typedHubGraph(t))
	// Cache the pair and its column with a typed query on a short run only, so
	// the readers below resolve the same pair and only the index is cold.
	want := orderedRows(t, e, "MATCH (h:H)-[:A]->(n) RETURN count(*)")
	e.csrPairCache.mu.Lock()
	e.csrPairCache.rti = nil
	e.csrPairCache.mu.Unlock()
	before := e.csrPairCache.relTypeIndexBuilds.Load()
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan string, workers)
	for w := 0; w < workers; w++ {
		wg.Go(func() {
			r, err := e.Run(context.Background(), "MATCH (h:H)-[:A]->(n) RETURN count(*)", nil)
			if err != nil {
				errs <- err.Error()
				return
			}
			var got []string
			for r.Next() {
				got = append(got, fmt.Sprintf("%v|", r.ValueAt(0)))
			}
			if err := r.Err(); err != nil {
				errs <- err.Error()
			}
			_ = r.Close()
			if !slices.Equal(got, want) {
				errs <- fmt.Sprintf("rows %v, want %v", got, want)
			}
		})
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
	if n := e.csrPairCache.relTypeIndexBuilds.Load() - before; n != 1 {
		t.Fatalf("%d index builds for %d concurrent readers of one pair, want 1", n, workers)
	}
}

// TestRelTypeIndexFor_ServesOnlyTheCachedSnapshotPair pins the identity rule:
// the cache serves an index only for the pair it holds, with that pair's own
// column, at a snapshot state.
func TestRelTypeIndexFor_ServesOnlyTheCachedSnapshotPair(t *testing.T) {
	g := typedHubGraph(t)
	cache := newCSRPairCache()

	// A present-time entry is never served.
	pf, pr := csrPairCached(cache, g.ReadAt(nil))
	presentCol := buildRelTypeColumn(g.ReadAt(nil), pf, pr)
	cache.putColumn(cache.key, presentCol)
	if cache.relTypeIndexFor(pf, pr, presentCol) != nil {
		t.Fatal("a present-time entry was served an index")
	}

	snap := g.BeginRead()
	if snap == nil {
		t.Fatal("BeginRead returned nil: MVCC is disarmed, so this test proves nothing")
	}
	defer g.EndRead(snap)
	view := g.ReadAt(snap)
	f, r, col := csrPairAndColumnCachedFor(&buildOpts{csrPairCache: cache}, view)
	other, otherRev := csrPairFromGraph(view)
	foreign := buildRelTypeColumn(view, f, r)
	switch {
	case cache.relTypeIndexFor(other, otherRev, col) != nil:
		t.Fatal("a pair the cache does not hold was served an index")
	case cache.relTypeIndexFor(f, otherRev, col) != nil:
		t.Fatal("a mixed pair was served an index")
	case cache.relTypeIndexFor(f, r, foreign) != nil:
		t.Fatal("a column that is not the entry's was served an index")
	}
	var nilCache *csrPairCache
	if nilCache.relTypeIndexFor(f, r, col) != nil {
		t.Fatal("a nil cache served an index")
	}
	got := cache.relTypeIndexFor(f, r, col)
	if got == nil || got != cache.relTypeIndexFor(f, r, col) {
		t.Fatal("the cached snapshot pair was not served one shared index")
	}
	want := exec.BuildRelTypeIndex(f, r, col)
	if got.RelTypeIndexBytes() != want.RelTypeIndexBytes() || got.RelTypeIndexBytes() == 0 {
		t.Fatalf("shared index of %d bytes, want %d", got.RelTypeIndexBytes(), want.RelTypeIndexBytes())
	}
}

// TestRelTypeIndex_WriteTransactionKeepsItsPrivatePair pins the write-path
// fallback: a statement in an open write transaction reads its own uncommitted
// arc through its private pair, which is never served the shared index.
func TestRelTypeIndex_WriteTransactionKeepsItsPrivatePair(t *testing.T) {
	g := typedHubGraph(t)
	e := NewEngine(g)
	const q = "MATCH (h:H {k: 'h0'})-[:A]->(n) RETURN count(*)"
	base := orderedRows(t, e, q)
	built := e.csrPairCache.relTypeIndexBuilds.Load()

	tx, err := e.BeginTx(context.Background())
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, stmt := range []string{"MATCH (h:H {k: 'h0'}), (n:N {k: 'n5'}) CREATE (h)-[:A]->(n)", q} {
		res, err := tx.Exec(stmt, nil)
		if err != nil {
			t.Fatalf("Exec(%q): %v", stmt, err)
		}
		var got []string
		for res.Next() {
			got = append(got, fmt.Sprintf("%v|", res.ValueAt(0)))
		}
		if err := res.Err(); err != nil {
			t.Fatalf("Exec(%q): %v", stmt, err)
		}
		_ = res.Close()
		if stmt == q {
			n, _ := strconv.Atoi(strings.TrimSuffix(base[0], "|"))
			if want := []string{fmt.Sprintf("%d|", n+1)}; !slices.Equal(got, want) {
				t.Fatalf("in-transaction count %v, want %v (its own arc included)", got, want)
			}
		}
	}
	if n := e.csrPairCache.relTypeIndexBuilds.Load(); n != built {
		t.Fatalf("a write transaction's statements built %d shared indexes", n-built)
	}
	if got := orderedRows(t, e, q); !slices.Equal(got, base) {
		t.Fatalf("a reader outside the transaction saw %v, want %v", got, base)
	}
}

// TestExpandDstLabelPush_RowModePlanHasNoFilter pins rmp #3333's plan shape on
// the row path and on the columnar projection chain.
func TestExpandDstLabelPush_RowModePlanHasNoFilter(t *testing.T) {
	g := typedHubGraph(t)
	e := NewEngine(g)
	off := NewEngineWithOptions(g, EngineOptions{DisableExpandLabelPush: true})
	for _, q := range []string{
		"MATCH (a)-[:A]->(b:N) RETURN a, b",
		"MATCH (a:H)-[:A]->(b:N) RETURN a.k, b.k",
		"MATCH (b:H)<-[:A]-(c:N)-[:B]->(s:H) RETURN b.k, s.k",
	} {
		plan, err := e.Explain(q, nil)
		if err != nil {
			t.Fatalf("Explain: %v", err)
		}
		if strings.Contains(plan, "Filter") {
			t.Fatalf("%s: a label filter is still planned:\n%s", q, plan)
		}
		legacy, err := off.Explain(q, nil)
		if err != nil {
			t.Fatalf("Explain: %v", err)
		}
		if !strings.Contains(legacy, "Filter") {
			t.Fatalf("%s: the disabled arm plans no filter, so this test witnesses nothing:\n%s", q, legacy)
		}
		if got, want := orderedRows(t, e, q), orderedRows(t, off, q); !slices.Equal(got, want) || len(want) == 0 {
			t.Fatalf("%s:\n push: %v\n   no: %v", q, got, want)
		}
	}
}

// TestExpandDstLabelPush_BitmapMatchesBagOnDeletedAndUncommitted is the
// differential test rmp #3333's FINDING requires: a pure snapshot read answers
// the destination label from the snapshot bitmap, and that answer equals the
// label bag's on nodes whose label was removed, nodes deleted, and nodes an
// open transaction labels, unlabels, creates or deletes without committing.
func TestExpandDstLabelPush_BitmapMatchesBagOnDeletedAndUncommitted(t *testing.T) {
	g := typedHubGraph(t)
	e := NewEngine(g)
	off := NewEngineWithOptions(g, EngineOptions{DisableExpandLabelPush: true})
	for _, w := range []string{
		"MATCH (n:N {k: 'n1'}) REMOVE n:N",
		"MATCH (n:N {k: 'n2'}) DETACH DELETE n",
		"MATCH (n:N {k: 'n4'}) SET n:L",
	} {
		runWrite(t, e, w)
	}
	tx, err := e.BeginTx(context.Background())
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, w := range []string{
		"MATCH (n:N {k: 'n6'}) REMOVE n:N",
		"MATCH (n {k: 'n1'}) SET n:N",
		"MATCH (n:N {k: 'n8'}) DETACH DELETE n",
		"MATCH (h:H {k: 'h0'}) CREATE (h)-[:A]->(:N {k: 'fresh'})",
		"MATCH (n:N {k: 'n9'}) SET n:L",
	} {
		res, err := tx.Exec(w, nil)
		if err != nil {
			t.Fatalf("Exec(%q): %v", w, err)
		}
		for res.Next() {
		}
		if err := res.Err(); err != nil {
			t.Fatalf("Exec(%q): %v", w, err)
		}
		_ = res.Close()
	}
	for _, q := range []string{
		"MATCH (h:H)-[:A]->(n:N) RETURN h.k, n.k",
		"MATCH (h:H)<-[:C]-(n:N) RETURN h.k, n.k",
		"MATCH (h:H)-[:B]-(n:N) RETURN h.k, n.k",
		"MATCH (h:H)-->(n:L) RETURN h.k, n.k",
		"MATCH (h:H)-[:A]->(n:N:L) RETURN h.k, n.k",
		"MATCH (h:H)-[:A]->(n:N) RETURN count(*)",
	} {
		before := expandDstLabelBitmapResolves.Load()
		got := orderedRows(t, e, q)
		if expandDstLabelBitmapResolves.Load() == before {
			t.Fatalf("%s: the bitmap probe did not answer", q)
		}
		if want := orderedRows(t, off, q); !slices.Equal(got, want) {
			t.Fatalf("%s:\n bitmap: %v\n    bag: %v", q, got, want)
		}
	}
}

// TestUnreadRelExpands pins rmp #3334's analysis on the shapes it must admit and
// every shape it must refuse.
func TestUnreadRelExpands(t *testing.T) {
	e := NewEngine(typedHubGraph(t))
	for _, tc := range []struct {
		q      string
		unread int
	}{
		{"MATCH (h:H)-[r:A]->(n) RETURN n.k", 1},
		{"MATCH (h:H)-[:A]->(n) RETURN n.k", 1},
		{"MATCH (h:H)-[r:A]->(n) RETURN id(r)", 0},
		{"MATCH (h:H)-[r:A]->(n) WHERE r.w > 0 RETURN n.k", 0},
		{"MATCH (h:H)-[r:A]->(n)-[s:A]->(m) RETURN m.k", 0},
		{"MATCH p = (h:H)-[r:A]->(n) RETURN length(p)", 0},
		{"MATCH (h:H)-[r:A]->(n) WITH n, r RETURN n.k", 0},
		{"MATCH (h:H)-[r:A]->(n) MATCH (n)-[s:B]->(m) RETURN m.k", 2},
	} {
		entry, _, err := e.parseAndAnalyse(tc.q)
		if err != nil || entry.semaErr != nil {
			t.Fatalf("%s: %v %v", tc.q, err, entry.semaErr)
		}
		if got := len(unreadRelExpands(entry.plan)); got != tc.unread {
			t.Fatalf("%s: %d unread hops, want %d", tc.q, got, tc.unread)
		}
		// The rows are those of the query written to read nothing it need not.
		_ = orderedRows(t, e, tc.q)
	}
	// The unread form returns exactly the rows of the form that reads the
	// relationship, with that column dropped.
	unread := orderedRows(t, e, "MATCH (h:H)-[r:A]->(n) RETURN h.k, n.k")
	read := orderedRows(t, e, "MATCH (h:H)-[r:A]->(n) RETURN h.k, n.k, id(r)")
	for i := range read {
		read[i] = read[i][:strings.LastIndex(strings.TrimSuffix(read[i], "|"), "|")+1]
	}
	if !slices.Equal(unread, read) || len(read) == 0 {
		t.Fatalf("unread rows %v, want %v", unread, read)
	}
}

// TestRelTypeIndex_TypedHubVisitsOnlyItsType pins rmp #3332's acceptance
// criterion through PROFILE: a typed hop from a hub of 99 :LIKES and one :KNOWS
// arc, in either direction, reads ONE slot, where the full scan reads all 100
// and discards 99.
func TestRelTypeIndex_TypedHubVisitsOnlyItsType(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	e := NewEngine(g)
	runWrite(t, e, "CREATE (:Root), (:Hub)")
	runWrite(t, e, "MATCH (r:Root), (h:Hub) UNWIND range(1, 99) AS i CREATE (r)-[:LIKES]->(:Leaf), (:Src)-[:LIKES]->(h)")
	runWrite(t, e, "MATCH (r:Root), (h:Hub) CREATE (r)-[:KNOWS]->(:Leaf), (:Src)-[:KNOWS]->(h)")
	scan := NewEngine(g)
	scan.disableRelTypeIndexForTest = true
	for _, q := range []string{
		"MATCH (r:Root)-[:KNOWS]->(b) RETURN b",
		"MATCH (h:Hub)<-[:KNOWS]-(b) RETURN b",
	} {
		for _, arm := range []struct {
			eng           *Engine
			hits, removed string
		}{{e, "dbhits=1,", "removed=0,"}, {scan, "dbhits=100,", "removed=99,"}} {
			plan, err := arm.eng.Profile(context.Background(), q, nil)
			if err != nil {
				t.Fatalf("Profile: %v", err)
			}
			var line string
			for _, l := range strings.Split(plan, "\n") {
				if strings.Contains(l, "Expand") {
					line = l
					break
				}
			}
			if !strings.Contains(line, "rows=1,") || !strings.Contains(line, arm.hits) || !strings.Contains(line, arm.removed) {
				t.Fatalf("%s: Expand line %q, want rows=1 %s %s:\n%s", q, line, arm.hits, arm.removed, plan)
			}
		}
	}
}
