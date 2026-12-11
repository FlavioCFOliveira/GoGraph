package cypher

// pattern_eval_incoming_index_test.go — rmp #3316: an incoming (or undirected)
// pattern hop whose far end is UNBOUND finds the slots into the bound node from
// the snapshot-correct in-edge index, not by walking every node of the graph.
//
// `WHERE (e)<-[:AWARDED_BY]-(:Contract)` used to read the adjacency entry of
// every interned node once per row, so Q077 of the portal-base catalogue timed
// out. These tests bound the entries read per evaluation by the in-degree, and
// pin that the verdicts — relationship types, far-node labels and properties,
// relationship property maps, parallel relationships, self-loops, relationship
// uniqueness, variable-length hops and snapshot visibility — are those of
// EXISTS { }, which the MATCH Expand operator answers through another route.
//
// Layer: short.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// incomingIndexFiller is the number of ring nodes around the probed nodes. It is
// large against the in-degrees probed (at most 3), so a walk of every node
// cannot hide under the bound the regression test asserts.
const incomingIndexFiller = 2048

// incomingIndexGraph builds a ring f0 → f1 → … → f(N-1) → f0 of :R arcs, a node
// t with :R arcs from f0, f1 and f2, a node "lonely" nothing points at, and a
// node "loop" whose only arc is a :R self-loop.
func incomingIndexGraph(t *testing.T) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	for _, k := range []string{"t", "lonely", "loop"} {
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode %s: %v", k, err)
		}
	}
	for i := range incomingIndexFiller {
		if err := g.AddNode(fmt.Sprintf("f%d", i)); err != nil {
			t.Fatalf("AddNode f%d: %v", i, err)
		}
	}
	edge := func(src, dst string) {
		if err := g.AddEdgeLabeled(src, dst, 1, "R"); err != nil {
			t.Fatalf("AddEdgeLabeled %s->%s: %v", src, dst, err)
		}
	}
	for i := range incomingIndexFiller {
		edge(fmt.Sprintf("f%d", i), fmt.Sprintf("f%d", (i+1)%incomingIndexFiller))
	}
	for i := range 3 {
		edge(fmt.Sprintf("f%d", i), "t")
	}
	edge("loop", "loop")
	return g
}

// anchoredHop is `(a)-[:typ*lo..hi]-(x)` in direction dir with x unbound; typ ""
// is untyped and hi 0 a fixed single hop.
func anchoredHop(typ string, dir ast.RelDirection, lo, hi int64) *ast.PathPattern {
	a, x := "a", "x"
	rel := &ast.RelationshipPattern{Direction: dir}
	if typ != "" {
		rel.Types = []string{typ}
	}
	if hi > 0 {
		rel.Range = &ast.RangeQuantifier{Min: &lo, Max: &hi}
	}
	return &ast.PathPattern{Head: &ast.PathElement{
		Node: &ast.NodePattern{Variable: &a},
		Next: &ast.PathElement{Relationship: rel, Node: &ast.NodePattern{Variable: &x}},
	}}
}

// evalIncomingReads evaluates pp with a bound to key and returns the verdict and
// the adjacency entries the evaluation read to find incoming slots.
func evalIncomingReads(t *testing.T, view *lpg.ReadView[string, float64], pp *ast.PathPattern, g *lpg.Graph[string, float64], key string) (found bool, reads uint64) {
	t.Helper()
	pe := newPatternEvaluator(view, 0)
	v, err := pe.EvalPattern(context.Background(), pp, bindRow(t, g, "a", key), nil)
	if err != nil {
		t.Fatalf("EvalPattern: %v", err)
	}
	b, ok := v.(expr.BoolValue)
	if !ok {
		t.Fatalf("EvalPattern returned %T, want expr.BoolValue", v)
	}
	return bool(b), pe.incomingEntryReads
}

// TestPatternPredicate_IncomingUnboundReadsOnlySources is the complexity gate of
// rmp #3316: with the far end unbound, an evaluation reads at most one entry per
// source of the anchor plus the anchor's own (for its self-loops), whatever the
// size of the graph. The pre-fix evaluator read every one of the
// incomingIndexFiller+3 entries on every miss. minReads > 0 shows the counter
// observes the work it bounds.
func TestPatternPredicate_IncomingUnboundReadsOnlySources(t *testing.T) {
	t.Parallel()
	g := incomingIndexGraph(t)
	cases := []struct {
		name     string
		pp       *ast.PathPattern
		key      string
		want     bool
		minReads uint64
		maxReads uint64
	}{
		{"incoming/typed/hit", anchoredHop("R", ast.RelDirectionIncoming, 0, 0), "t", true, 1, 4},
		{"incoming/untyped/hit", anchoredHop("", ast.RelDirectionIncoming, 0, 0), "t", true, 1, 4},
		{"incoming/typed/miss", anchoredHop("Q", ast.RelDirectionIncoming, 0, 0), "t", false, 4, 4},
		{"incoming/no-in-edge", anchoredHop("R", ast.RelDirectionIncoming, 0, 0), "lonely", false, 1, 1},
		{"incoming/self-loop", anchoredHop("R", ast.RelDirectionIncoming, 0, 0), "loop", true, 1, 1},
		{"undirected/typed/miss", anchoredHop("Q", ast.RelDirectionNone, 0, 0), "t", false, 4, 4},
		{"undirected/no-edge", anchoredHop("", ast.RelDirectionNone, 0, 0), "lonely", false, 1, 1},
		{"varlen-incoming/miss", anchoredHop("Q", ast.RelDirectionIncoming, 1, 2), "t", false, 3, 4},
		{"varlen-incoming/hit", anchoredHop("R", ast.RelDirectionIncoming, 2, 2), "t", true, 1, 8},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			found, reads := evalIncomingReads(t, g.ReadAt(nil), tc.pp, g, tc.key)
			if found != tc.want {
				t.Fatalf("verdict = %v, want %v", found, tc.want)
			}
			if reads < tc.minReads || reads > tc.maxReads {
				t.Errorf("incoming entry reads = %d, want in [%d, %d]: the evaluator did not read "+
					"the in-edge index (a walk of every node reads %d)",
					reads, tc.minReads, tc.maxReads, incomingIndexFiller+3)
			}
		})
	}

	t.Run("comprehension-candidates", func(t *testing.T) {
		t.Parallel()
		id, ok := g.AdjList().Mapper().Lookup("t")
		if !ok {
			t.Fatal("t not interned")
		}
		pe := newPatternEvaluator(g.ReadAt(nil), 0)
		s := step{rel: &ast.RelationshipPattern{Direction: ast.RelDirectionIncoming, Types: []string{"R"}}}
		cands, err := pe.collectIncomingCandidates(context.Background(), id, "t", s, true)
		if err != nil {
			t.Fatalf("collectIncomingCandidates: %v", err)
		}
		if len(cands) != 3 {
			t.Fatalf("candidates = %d, want 3 (f0, f1, f2)", len(cands))
		}
		if pe.incomingEntryReads != 4 {
			t.Errorf("incoming entry reads = %d, want 4 (three sources and t itself)", pe.incomingEntryReads)
		}
	})
}

// TestPatternPredicate_IncomingUnboundSnapshotVisibility holds a snapshot across
// the removal of a node's only incoming arc, the removal of a self-loop, and the
// addition of an arc into a node that had none, and pins that the unbound-end
// incoming and undirected legs answer each from the snapshot. The removed arcs
// are found only through the in-edge index's ghosts, so this is the case the
// index must reconcile with the snapshot.
func TestPatternPredicate_IncomingUnboundSnapshotVisibility(t *testing.T) {
	t.Parallel()
	g := incomingIndexGraph(t)
	old := g.BeginRead()
	if old == nil {
		t.Fatal("BeginRead returned nil: MVCC is disarmed, so this test proves nothing")
	}
	defer g.EndRead(old)

	must(t).E(g.RemoveEdge("f10", "f11"))
	must(t).E(g.RemoveEdge("loop", "loop"))
	if err := g.AddEdgeLabeled("f20", "lonely", 1, "R"); err != nil {
		t.Fatalf("AddEdgeLabeled: %v", err)
	}

	cases := []struct {
		name     string
		dir      ast.RelDirection
		key      string
		wantNow  bool
		wantSnap bool
	}{
		{"incoming/removed", ast.RelDirectionIncoming, "f11", false, true},
		{"incoming/removed-self-loop", ast.RelDirectionIncoming, "loop", false, true},
		{"incoming/added", ast.RelDirectionIncoming, "lonely", true, false},
		{"undirected/removed-self-loop", ast.RelDirectionNone, "loop", false, true},
		{"undirected/added", ast.RelDirectionNone, "lonely", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pp := anchoredHop("R", tc.dir, 0, 0)
			if got, _ := evalIncomingReads(t, g.ReadAt(nil), pp, g, tc.key); got != tc.wantNow {
				t.Fatalf("verdict at the CURRENT instant = %v, want %v: the fixture is wrong", got, tc.wantNow)
			}
			if got, _ := evalIncomingReads(t, g.ReadAt(old), pp, g, tc.key); got != tc.wantSnap {
				t.Errorf("verdict at the OLD snapshot = %v, want %v: the unbound-end incoming "+
					"leg did not answer from the snapshot", got, tc.wantSnap)
			}
		})
	}
}

// incomingDiffFixture returns a graph of 40 nodes n00..n39 with id = i, label :L
// on even ids and :M on multiples of 5, and the relationships listed in the
// body: typed and untyped, parallel of one type and of two, a self-loop, a
// two-cycle, a chain, a hub, and relationships created by Cypher (so their type
// and properties are recorded against a stable handle) with property maps.
func incomingDiffFixture(t *testing.T) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	g.SetIndexManager(index.NewManager())
	key := func(i int) string { return fmt.Sprintf("n%02d", i) }
	for i := range 40 {
		k := key(i)
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode(%q): %v", k, err)
		}
		if err := g.SetNodeProperty(k, "id", lpg.Int64Value(int64(i))); err != nil {
			t.Fatalf("SetNodeProperty(%q, id): %v", k, err)
		}
		if i%2 == 0 {
			if err := g.SetNodeLabel(k, "L"); err != nil {
				t.Fatalf("SetNodeLabel(%q, L): %v", k, err)
			}
		}
		if i%5 == 0 {
			if err := g.SetNodeLabel(k, "M"); err != nil {
				t.Fatalf("SetNodeLabel(%q, M): %v", k, err)
			}
		}
	}
	typed := func(src, dst int, typ string) {
		if err := g.AddEdgeLabeled(key(src), key(dst), 1, typ); err != nil {
			t.Fatalf("AddEdgeLabeled(%d, %d, %s): %v", src, dst, typ, err)
		}
	}
	typed(1, 0, "R")
	typed(2, 0, "R")
	typed(3, 0, "S")
	typed(4, 5, "R") // parallel pair of two types
	typed(4, 5, "S")
	typed(6, 6, "R") // the node's only relationship is a self-loop
	typed(7, 8, "S")
	typed(9, 10, "R") // parallel pair of one type
	typed(9, 10, "R")
	typed(11, 12, "R") // chain 11 → 12 → 13
	typed(12, 13, "R")
	typed(14, 15, "R") // two-cycle
	typed(15, 14, "R")
	for i := 20; i < 30; i++ {
		typed(i, 30, "R") // hub
	}
	typed(30, 31, "S")
	addEdges(t, g, key(32), key(33), 1) // untyped
	eng := NewEngine(g)
	for _, c := range []struct {
		src, dst, w int
	}{{16, 17, 1}, {16, 17, 2}, {18, 19, 2}, {19, 19, 3}} {
		mustRun(t, eng, fmt.Sprintf("MATCH (x {id: %d}), (y {id: %d}) CREATE (x)-[:R {w: %d}]->(y)", c.src, c.dst, c.w))
	}
	return g
}

// incomingDiffIDs returns the ids the query returns, in order, rendered as one
// comma-separated string.
func incomingDiffIDs(t *testing.T, eng *Engine, q string) string {
	t.Helper()
	return strings.Join(runRows(t, eng, q), ",")
}

// TestPatternPredicate_IncomingUnboundMatchesExists is the differential gate of
// rmp #3316: for every hop shape with an unbound far end — incoming, undirected
// and outgoing, typed and untyped, with far-node labels and properties, with a
// relationship property map, over two hops (relationship uniqueness) and
// variable-length — the pattern predicate selects exactly the anchors EXISTS { }
// selects, both positively and under NOT, with and without the adjacency-count
// rewrites. The rows of a few shapes are also pinned to hand-computed sets, so a
// defect the two routes shared would still fail.
func TestPatternPredicate_IncomingUnboundMatchesExists(t *testing.T) {
	t.Parallel()
	g := incomingDiffFixture(t)
	engines := []struct {
		name string
		eng  *Engine
	}{
		{"rewrites", NewEngine(g)},
		{"no-rewrites", NewEngineWithOptions(g, EngineOptions{DisableAdjacencyCountRewrites: true})},
	}
	patterns := []struct {
		pattern string
		want    string // hand-computed ids, or "" when only the differential applies
	}{
		{"(n)<-[:R]-()", "0,5,6,10,12,13,14,15,17,19,30"},
		{"(n)<-[]-()", "0,5,6,8,10,12,13,14,15,17,19,30,31,33"},
		{"(n)<--()", ""},
		{"(n)<-[:S]-()", "0,5,8,31"},
		{"(n)<-[:R|S]-()", ""},
		{"(n)<-[:Q]-()", ""},
		{"(n)<-[:R]-(:L)", "0,5,6,13,15,17,19,30"},
		{"(n)<-[:R]-(:M)", "14,30"},
		{"(n)<-[:S]-(:L)", "5,31"},
		{"(n)<-[:R]-({id: 4})", "5"},
		{"(n)<-[:R {w: 2}]-()", "17,19"},
		{"(n)<-[:R {w: 3}]-()", "19"},
		{"(n)-[:R]-()", ""},
		{"(n)--()", ""},
		{"(n)-[:S]-(:L)", ""},
		{"(n)-[:R]-({id: 30})", ""},
		{"(n)-[:R]->()", ""},
		{"(n)-[:S]->(:M)", ""},
		{"(n)<-[:R]-()<-[:R]-()", "13,14,15,19"},
		{"(n)<-[:R]-()-[:R]->()", ""},
		{"(n)-[:R]-()-[:R]-()", ""},
		{"(n)<-[:R]-()<-[:S]-()", ""},
		{"(n)<-[:R*2]-()", ""},
		{"(n)<-[:R*1..3]-(:L)", ""},
		{"(n)-[:R*2]-()", ""},
		{"(n)<-[*1..2]-({id: 11})", ""},
	}
	for _, e := range engines {
		for _, p := range patterns {
			t.Run(e.name+"/"+p.pattern, func(t *testing.T) {
				t.Parallel()
				for _, neg := range []string{"", "NOT "} {
					pred := incomingDiffIDs(t, e.eng, "MATCH (n) WHERE "+neg+p.pattern+" RETURN n.id AS id ORDER BY id")
					exists := incomingDiffIDs(t, e.eng, "MATCH (n) WHERE "+neg+"EXISTS { MATCH "+p.pattern+" } RETURN n.id AS id ORDER BY id")
					if pred != exists {
						t.Fatalf("WHERE %s%s selects [%s], EXISTS { } selects [%s]", neg, p.pattern, pred, exists)
					}
					if neg == "" && p.want != "" && pred != p.want {
						t.Fatalf("WHERE %s selects [%s], want [%s]", p.pattern, pred, p.want)
					}
				}
				comp := runRows(t, e.eng, "MATCH (n) RETURN n.id AS id, size([p = "+p.pattern+" | p]) AS c ORDER BY id")
				count := runRows(t, e.eng, "MATCH (n) RETURN n.id AS id, COUNT { MATCH p = "+p.pattern+" RETURN p } AS c ORDER BY id")
				if !slices.Equal(comp, count) {
					t.Fatalf("pattern comprehension counts %v, COUNT { } counts %v", comp, count)
				}
			})
		}
	}
}

// TestPatternPredicate_IncomingUnboundSeesOwnWrites pins the uncommitted-write
// case: inside an explicit transaction the predicate sees the relationship the
// transaction itself created, and a reader outside it does not.
func TestPatternPredicate_IncomingUnboundSeesOwnWrites(t *testing.T) {
	t.Parallel()
	g := incomingDiffFixture(t)
	eng := NewEngine(g)
	const q = "MATCH (n {id: 38}) WHERE (n)<-[:R]-() RETURN n.id AS id"
	if got := incomingDiffIDs(t, eng, q); got != "" {
		t.Fatalf("before the transaction: [%s], want []", got)
	}
	tx, err := eng.BeginTx(context.Background())
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec("MATCH (x {id: 37}), (y {id: 38}) CREATE (x)-[:R]->(y)", nil)
	if err != nil {
		t.Fatalf("Exec CREATE: %v", err)
	}
	_ = res.Close()
	res, err = tx.Exec(q, nil)
	if err != nil {
		t.Fatalf("Exec MATCH: %v", err)
	}
	var inTx []string
	for res.Next() {
		inTx = append(inTx, res.ValueAt(0).String())
	}
	if err := res.Err(); err != nil {
		t.Fatalf("drain: %v", err)
	}
	_ = res.Close()
	if !slices.Equal(inTx, []string{"38"}) {
		t.Fatalf("inside the transaction: %v, want [38]: the predicate missed the transaction's own write", inTx)
	}
	if got := incomingDiffIDs(t, eng, q); got != "" {
		t.Fatalf("outside the open transaction: [%s], want []: an uncommitted write leaked", got)
	}
}
