package cypher

// pattern_verdict_memo_test.go — rmp #3344.
//
//   - A pattern predicate whose verdict depends on its start node alone is
//     matched once per distinct start node on a pinned read-only statement,
//     through a bounded memo, with the verdicts of the unmemoised matcher.
//   - The incoming existence walk resolves its relationship types through the
//     registry once per evaluation instead of once per slot.
//
// Layer: short.

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// memoPinnedView returns a view of g at a snapshot pinned for the test's lifetime.
func memoPinnedView(t *testing.T, g *lpg.Graph[string, float64]) *lpg.ReadView[string, float64] {
	t.Helper()
	snap := g.BeginRead()
	if snap == nil {
		t.Fatal("BeginRead returned nil: MVCC is disarmed")
	}
	t.Cleanup(func() { g.EndRead(snap) })
	return g.ReadAt(snap)
}

// memoEvaluator returns an evaluator over view with the verdict memo licensed
// or not, the existence walk forced (no adjacency-count rewrite).
func memoEvaluator(view *lpg.ReadView[string, float64], memo bool) *patternEvaluator {
	pe := newPatternEvaluator(view, 0)
	pe.adjacencyCountsDisabled = true
	pe.memoVerdicts = memo
	return pe
}

// evalOn evaluates pp with "a" bound to id.
func evalOn(t *testing.T, pe *patternEvaluator, pp *ast.PathPattern, id graph.NodeID) bool {
	t.Helper()
	row := expr.RowContext{}
	row.Set("a", expr.NodeValue{ID: uint64(id)})
	v, err := pe.EvalPattern(context.Background(), pp, row, nil)
	if err != nil {
		t.Fatalf("EvalPattern: %v", err)
	}
	return bool(v.(expr.BoolValue))
}

// q077Graph returns entities e0..e(n-1), each with per :Contract sources
// AWARDED_TO it, and every even entity one more :Contract source AWARDED_BY it.
func q077Graph(t *testing.T, n, per int) (*lpg.Graph[string, float64], []graph.NodeID) {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	edge := func(src, dst, typ string) {
		if err := g.AddEdgeLabeled(src, dst, 1, typ); err != nil {
			t.Fatalf("AddEdgeLabeled: %v", err)
		}
		if err := g.SetNodeLabel(src, "Contract"); err != nil {
			t.Fatalf("SetNodeLabel: %v", err)
		}
	}
	ids := make([]graph.NodeID, n)
	for i := range n {
		e := fmt.Sprintf("e%d", i)
		for j := range per {
			edge(fmt.Sprintf("c%d.%d", i, j), e, "AWARDED_TO")
		}
		if i%2 == 0 {
			edge(fmt.Sprintf("b%d", i), e, "AWARDED_BY")
		}
		id, _ := g.AdjList().Mapper().Lookup(e)
		ids[i] = id
	}
	return g, ids
}

// TestPatternVerdictMemo_OncePerDistinctStart is the gate of rmp #3344: over
// Expand-shaped rows — every entity repeated once per AWARDED_TO source, grouped
// as Expand emits them and also interleaved — `(a)<-[:AWARDED_BY]-(:Contract)`
// is matched once per distinct entity, with the unmemoised verdicts. The
// baseline matched it once per row (per × entities).
func TestPatternVerdictMemo_OncePerDistinctStart(t *testing.T) {
	t.Parallel()
	const n, per = 8, 6
	g, ids := q077Graph(t, n, per)
	view := memoPinnedView(t, g)
	pp := incomingHop("AWARDED_BY", "Contract")
	grouped := make([]graph.NodeID, 0, n*per)
	for _, id := range ids {
		for range per {
			grouped = append(grouped, id)
		}
	}
	interleaved := make([]graph.NodeID, 0, n*per)
	for range per {
		interleaved = append(interleaved, ids...)
	}
	for name, rows := range map[string][]graph.NodeID{"grouped": grouped, "interleaved": interleaved} {
		on, off := memoEvaluator(view, true), memoEvaluator(view, false)
		for _, id := range rows {
			if got, want := evalOn(t, on, pp, id), evalOn(t, off, pp, id); got != want {
				t.Fatalf("%s: node %d memoised verdict %v, unmemoised %v", name, id, got, want)
			}
		}
		if on.patternMatchRuns != n {
			t.Fatalf("%s: %d matches for %d rows of %d distinct entities, want %d", name, on.patternMatchRuns, len(rows), n, n)
		}
		if off.patternMatchRuns != uint64(len(rows)) {
			t.Fatalf("%s: unlicensed evaluator matched %d times for %d rows, want one per row", name, off.patternMatchRuns, len(rows))
		}
	}
}

// TestPatternVerdictMemo_Bounded pins the memo's bound: a single start node
// costs no table; many distinct start nodes share ONE fixed table of
// 1<<patternMemoBits slots, whose evicted keys are recomputed with the same
// verdict.
func TestPatternVerdictMemo_Bounded(t *testing.T) {
	t.Parallel()
	const n = 3 << patternMemoBits // three times the table
	g, ids := q077Graph(t, n, 1)
	view := memoPinnedView(t, g)
	pp := incomingHop("AWARDED_BY", "")
	pe := memoEvaluator(view, true)
	for range 3 {
		evalOn(t, pe, pp, ids[0])
	}
	m := pe.verdictMemos[pp]
	if m == nil || m.table != nil || pe.patternMatchRuns != 1 {
		t.Fatalf("one start node: memo %v, %d matches; want a memo with no table and 1 match", m, pe.patternMatchRuns)
	}
	for pass := range 2 {
		for i, id := range ids {
			if got, want := evalOn(t, pe, pp, id), i%2 == 0; got != want {
				t.Fatalf("pass %d: e%d verdict %v, want %v", pass, i, got, want)
			}
		}
	}
	if len(pe.verdictMemos) != 1 || m.table == nil || len(m.table) != 1<<patternMemoBits {
		t.Fatalf("memos %d, table %v; want one memo with one %d-slot table", len(pe.verdictMemos), m.table != nil, 1<<patternMemoBits)
	}
	if runs := pe.patternMatchRuns; runs < n || runs > 2*n {
		t.Fatalf("%d matches over 2×%d evaluations, want between %d and %d", runs, n, n, 2*n)
	}
}

// TestPatternVerdictMemo_Eligibility pins which shapes are keyed by their start
// node alone ([memoKeyVar]).
func TestPatternVerdictMemo_Eligibility(t *testing.T) {
	t.Parallel()
	str := func(s string) *string { return &s }
	lo, hi := int64(1), int64(2)
	hop := func(mut func(r *ast.RelationshipPattern, far *ast.NodePattern)) *ast.PathPattern {
		r := &ast.RelationshipPattern{Types: []string{"R"}, Direction: ast.RelDirectionIncoming}
		far := &ast.NodePattern{Labels: []string{"L"}}
		if mut != nil {
			mut(r, far)
		}
		return &ast.PathPattern{Head: &ast.PathElement{
			Node: &ast.NodePattern{Variable: str("a")},
			Next: &ast.PathElement{Relationship: r, Node: far},
		}}
	}
	constMap := &ast.MapLiteral{Keys: []string{"k"}, Values: []ast.Expression{&ast.IntLiteral{Value: 1}}}
	varMap := &ast.MapLiteral{Keys: []string{"k"}, Values: []ast.Expression{&ast.Variable{Name: "z"}}}
	for _, tc := range []struct {
		name string
		pp   *ast.PathPattern
		want bool
	}{
		{"anonymous typed hop", hop(nil), true},
		{"constant far map", hop(func(_ *ast.RelationshipPattern, f *ast.NodePattern) { f.Properties = constMap }), true},
		{"parameter rel map", hop(func(r *ast.RelationshipPattern, _ *ast.NodePattern) { r.Properties = &ast.Parameter{Name: "p"} }), true},
		{"far map reads a variable", hop(func(_ *ast.RelationshipPattern, f *ast.NodePattern) { f.Properties = varMap }), false},
		{"named far node", hop(func(_ *ast.RelationshipPattern, f *ast.NodePattern) { f.Variable = str("x") }), false},
		{"named relationship", hop(func(r *ast.RelationshipPattern, _ *ast.NodePattern) { r.Variable = str("r") }), false},
		{"variable length", hop(func(r *ast.RelationshipPattern, _ *ast.NodePattern) {
			r.Range = &ast.RangeQuantifier{Min: &lo, Max: &hi}
		}), false},
		{"anonymous start", &ast.PathPattern{Head: &ast.PathElement{Node: &ast.NodePattern{}, Next: hop(nil).Head.Next}}, false},
		{"path variable", func() *ast.PathPattern { p := hop(nil); p.Variable = str("p"); return p }(), false},
		{"no hop", &ast.PathPattern{Head: &ast.PathElement{Node: &ast.NodePattern{Variable: str("a")}}}, false},
	} {
		if _, got := memoKeyVar(tc.pp); got != tc.want {
			t.Errorf("%s: memoKeyVar = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestPatternVerdictMemo_LicensedOnlyOnPinnedRead pins the licence: the read
// scaffold enables the memo at a pinned snapshot and not on a present-time view;
// a bare evaluator (the write scaffold's included) never has it.
func TestPatternVerdictMemo_LicensedOnlyOnPinnedRead(t *testing.T) {
	t.Parallel()
	g, _ := q077Graph(t, 2, 1)
	e := NewEngine(g)
	for _, tc := range []struct {
		name string
		view *lpg.ReadView[string, float64]
		want bool
	}{
		{"pinned", memoPinnedView(t, g), true},
		{"present", g.ReadAt(nil), false},
	} {
		var sc readBuildScaffold
		sc.init(context.Background(), e, tc.view, nil)
		if got := sc.evaluators().patEval.memoVerdicts; got != tc.want {
			t.Errorf("%s: memoVerdicts = %v, want %v", tc.name, got, tc.want)
		}
	}
	var ws writeEvalScaffold
	ws.init(context.Background(), e, g.ReadAt(nil), nil, nil, nil)
	if ws.patEval.memoVerdicts {
		t.Error("write scaffold: memoVerdicts = true, want false")
	}
}

// memoDiffPatterns are the shapes of the pe-level differential: every type and
// label combination of the fixture, parallel slots, a five-type list (above the
// inline type-id array), untyped, unknown types, both directions and two hops.
func memoDiffPatterns() map[string]*ast.PathPattern {
	ps := map[string]*ast.PathPattern{}
	for _, types := range [][]string{{"R"}, {"S"}, {"R", "S"}, nil, {"Q"}, {"Q", "R"}, {"A", "B", "C", "D", "S"}} {
		for _, label := range []string{"", "L", "M"} {
			ps[fmt.Sprintf("in%v:%s", types, label)] = incomingHopTypes(types, label)
		}
	}
	out := anchoredHop("R", ast.RelDirectionOutgoing, 0, 0)
	out.Head.Next.Node = &ast.NodePattern{Labels: []string{"L"}}
	ps["out R :L"] = out
	both := anchoredHop("", ast.RelDirectionNone, 0, 0)
	both.Head.Next.Node = &ast.NodePattern{}
	ps["both"] = both
	two := incomingHop("R", "")
	two.Head.Next.Next = &ast.PathElement{
		Relationship: &ast.RelationshipPattern{Types: []string{"R"}, Direction: ast.RelDirectionIncoming},
		Node:         &ast.NodePattern{},
	}
	ps["two hops"] = two
	return ps
}

// TestPatternVerdictMemo_MatchesUnmemoised is the differential of rmp #3344
// against the current path: on the incoming-index fixture (typed and untyped,
// parallel of one type and of two, self-loop, two-cycle, chain, hub, labelled
// far nodes, handle-typed relationships), every start node evaluated on rows
// repeating each node three times, interleaved, yields the unmemoised verdict.
func TestPatternVerdictMemo_MatchesUnmemoised(t *testing.T) {
	t.Parallel()
	g := incomingDiffFixture(t)
	view := memoPinnedView(t, g)
	mapper := g.AdjList().Mapper()
	ids := make([]graph.NodeID, 0, 40)
	for i := range 40 {
		id, ok := mapper.Lookup(fmt.Sprintf("n%02d", i))
		if !ok {
			t.Fatalf("n%02d not interned", i)
		}
		ids = append(ids, id)
	}
	for name, pp := range memoDiffPatterns() {
		on, off := memoEvaluator(view, true), memoEvaluator(view, false)
		for range 3 {
			for _, id := range ids {
				if got, want := evalOn(t, on, pp, id), evalOn(t, off, pp, id); got != want {
					t.Fatalf("%s: node %d memoised %v, unmemoised %v", name, id, got, want)
				}
			}
		}
		if on.patternMatchRuns > uint64(len(ids)) {
			t.Fatalf("%s: %d matches for %d distinct start nodes", name, on.patternMatchRuns, len(ids))
		}
	}
}

// verdictMemoQueries are the engine-level shapes: each predicate is evaluated on rows
// that repeat n once per relationship of n (both directions), so a memo hit is
// exercised, under NOT and OR, with one and several types and far-node labels.
var verdictMemoQueries = []struct{ pred, ref string }{
	{"(n)<-[:R]-()", "EXISTS { MATCH (n)<-[:R]-() }"},
	{"NOT (n)<-[:R]-()", "NOT EXISTS { MATCH (n)<-[:R]-() }"},
	{"(n)<-[:R|S]-(:L)", "EXISTS { MATCH (n)<-[:R|S]-(:L) }"},
	{"(n)<-[:S]-(:L) OR (n)<-[:R]-(:M)", "EXISTS { MATCH (n)<-[:S]-(:L) } OR EXISTS { MATCH (n)<-[:R]-(:M) }"},
	{"NOT (n)<-[:R]-(:L) OR (n)-[:S]->()", "NOT EXISTS { MATCH (n)<-[:R]-(:L) } OR EXISTS { MATCH (n)-[:S]->() }"},
	{"(n)<-[:R {w: 2}]-()", "EXISTS { MATCH (n)<-[:R {w: 2}]-() }"},
	{"(n)<-[:Q]-()", "EXISTS { MATCH (n)<-[:Q]-() }"},
	{"(n)<--()", "EXISTS { MATCH (n)<--() }"},
}

// TestPatternVerdictMemo_EngineMatchesExists compares, through the engine (a
// pinned read, so the memo is licensed), each predicate on repeated rows with
// the same condition written as EXISTS { }, a route that shares no code with
// the pattern matcher, with and without the adjacency-count rewrites.
func TestPatternVerdictMemo_EngineMatchesExists(t *testing.T) {
	t.Parallel()
	g := incomingDiffFixture(t)
	for _, eng := range []*Engine{NewEngine(g), NewEngineWithOptions(g, EngineOptions{DisableAdjacencyCountRewrites: true})} {
		for _, q := range verdictMemoQueries {
			const shape = "MATCH (n)--(m) WHERE %s RETURN n.id AS a, m.id AS b ORDER BY a, b"
			got := runRows(t, eng, fmt.Sprintf(shape, q.pred))
			want := runRows(t, eng, fmt.Sprintf(shape, q.ref))
			if !slices.Equal(got, want) {
				t.Fatalf("WHERE %s: %v; EXISTS form: %v", q.pred, got, want)
			}
		}
	}
}

// TestPatternVerdictMemo_SeesOwnWrites pins uncommitted writes: inside a
// transaction, a read statement over repeated rows sees the relationships the
// transaction created and not the ones it deleted, as EXISTS { } does; outside
// the transaction neither change is visible.
func TestPatternVerdictMemo_SeesOwnWrites(t *testing.T) {
	t.Parallel()
	g := incomingDiffFixture(t)
	eng := NewEngine(g)
	const pred = "MATCH (n)--(m) WHERE (n)<-[:R]-(:L) RETURN n.id AS a, m.id AS b ORDER BY a, b"
	const ref = "MATCH (n)--(m) WHERE EXISTS { MATCH (n)<-[:R]-(:L) } RETURN n.id AS a, m.id AS b ORDER BY a, b"
	outside := runRows(t, eng, pred)
	tx, err := eng.BeginTx(context.Background())
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	inTx := func(q string) []string {
		res, err := tx.Exec(q, nil)
		if err != nil {
			t.Fatalf("Exec %q: %v", q, err)
		}
		var out []string
		for res.Next() {
			out = append(out, res.ValueAt(0).String()+"|"+res.ValueAt(1).String())
		}
		if err := res.Err(); err != nil {
			t.Fatalf("drain: %v", err)
		}
		_ = res.Close()
		return out
	}
	for _, q := range []string{
		// n38 gains two parallel :R in-edges from the :L node n36 and an :S
		// neighbour, so its rows repeat; n37 gains :R and :S self-loops, whose far
		// node is not :L; n17 loses both :R in-edges from the :L node n16.
		"MATCH (x {id: 36}), (y {id: 38}) CREATE (x)-[:R]->(y), (x)-[:R]->(y), (y)-[:S]->(x)",
		"MATCH (x {id: 37}) CREATE (x)-[:R]->(x), (x)-[:S]->(x)",
		"MATCH ({id: 16})-[r:R]->({id: 17}) DELETE r",
	} {
		inTx(q)
	}
	got, want := inTx(pred), inTx(ref)
	if !slices.Equal(got, want) || len(got) == 0 {
		t.Fatalf("inside the transaction: predicate %v, EXISTS { } %v; want equal and non-empty", got, want)
	}
	if after := runRows(t, eng, pred); !slices.Equal(after, outside) {
		t.Fatalf("outside the open transaction: %v, want %v: an uncommitted write leaked", after, outside)
	}
}

// TestIncomingWalk_ResolvesTypesOnce is the gate of the type-id half of
// rmp #3344: the existence walk looks each requested type up by name once per
// evaluation, whatever the in-degree — the baseline looked it up per slot, so
// at least once per source.
func TestIncomingWalk_ResolvesTypesOnce(t *testing.T) {
	t.Parallel()
	const n = 256
	g := inDegreeGraph(t, n)
	view := memoPinnedView(t, g)
	for _, tc := range []struct {
		name    string
		pp      *ast.PathPattern
		key     string
		want    bool
		lookups uint64
	}{
		{"hit, last slot type", incomingHopTypes([]string{"B"}, "Src"), "u", true, 1},
		{"miss on label", incomingHopTypes([]string{"B"}, "Nope"), "u", false, 1},
		{"miss on type", incomingHopTypes([]string{"R"}, ""), "u", false, 1},
		{"two types", incomingHopTypes([]string{"Z", "R"}, ""), "t", true, 2},
		{"unknown type", incomingHopTypes([]string{"Z"}, ""), "u", false, 1},
	} {
		pe := memoEvaluator(view, false)
		id, _ := g.AdjList().Mapper().Lookup(tc.key)
		if got := evalOn(t, pe, tc.pp, id); got != tc.want {
			t.Fatalf("%s: verdict %v, want %v", tc.name, got, tc.want)
		}
		if pe.relTypeLookups != tc.lookups {
			t.Errorf("%s: %d type-name lookups over in-degree %d, want %d", tc.name, pe.relTypeLookups, n, tc.lookups)
		}
		if pe.incomingEntryReads == 0 {
			t.Errorf("%s: no source visited: the counter did not observe the walk", tc.name)
		}
	}
}
