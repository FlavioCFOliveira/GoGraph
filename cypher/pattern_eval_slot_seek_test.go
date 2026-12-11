package cypher

// pattern_eval_slot_seek_test.go — rmp #3340 and #3341.
//
//   - #3340: the incoming existence check finds a source's slots into the node
//     through the source entry's destination-ordered index, reading O(log d)
//     neighbour cells of a source of out-degree d where it used to scan all d,
//     with the verdicts of the scan over parallel relationships of one and of
//     several types, self-loops, snapshot-deleted and snapshot-added
//     relationships, and a transaction's uncommitted writes.
//   - #3341: evaluating a single-hop pattern predicate with both ends bound —
//     `NOT (c)-[:INVITED]->(s)` of portal-base Q050/Q051 — allocates nothing.
//
// Layer: short.

import (
	"context"
	"fmt"
	"math/bits"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestPatternPredicate_BoundBothEndsAllocationFree is the regression gate of
// rmp #3341. The pattern matcher's step slice is one 32-byte step for a single
// hop, which the compiler keeps on the stack as long as it does not escape;
// #3331 made it escape (the incoming walk's visitor held the row), so every
// evaluation of every pattern predicate allocated it — +6.5 MB per execution of
// Q050 and Q051.
func TestPatternPredicate_BoundBothEndsAllocationFree(t *testing.T) {
	// Not parallel: testing.AllocsPerRun.
	g := lpg.New[string, float64](adjlist.Config{})
	for _, e := range []struct{ src, dst, typ string }{{"c", "s", "INVITED"}, {"c", "w", "AWARDED_TO"}} {
		if err := g.AddEdgeLabeled(e.src, e.dst, 1, e.typ); err != nil {
			t.Fatalf("AddEdgeLabeled: %v", err)
		}
	}
	pe := newPatternEvaluator(g.ReadAt(nil), 0)
	for _, tc := range []struct {
		name string
		pp   *ast.PathPattern
		a, x string
		want bool
	}{
		{"outgoing hit", anchoredHop("INVITED", ast.RelDirectionOutgoing, 0, 0), "c", "s", true},
		{"outgoing miss", anchoredHop("INVITED", ast.RelDirectionOutgoing, 0, 0), "c", "w", false},
		{"incoming hit", anchoredHop("INVITED", ast.RelDirectionIncoming, 0, 0), "s", "c", true},
		{"incoming miss", anchoredHop("AWARDED_TO", ast.RelDirectionIncoming, 0, 0), "s", "c", false},
	} {
		row := bindRow(t, g, "a", tc.a, "x", tc.x)
		eval := func() {
			v, err := pe.EvalPattern(context.Background(), tc.pp, row, nil)
			if err != nil || v != expr.BoolValue(tc.want) {
				t.Fatalf("%s: EvalPattern = %v, %v; want %v", tc.name, v, err, tc.want)
			}
		}
		if allocs := testing.AllocsPerRun(100, eval); allocs != 0 {
			t.Errorf("%s: %v allocations per evaluation, want 0", tc.name, allocs)
		}
	}
}

// seekHub adds node src with fill out-relationships of type F to distinct
// filler nodes, calling mid after half of them, so that the slots mid adds sit
// inside the entry rather than at either end.
func seekHub(t *testing.T, g *lpg.Graph[string, float64], src string, fill int, mid func()) {
	t.Helper()
	for i := range fill {
		if i == fill/2 && mid != nil {
			mid()
		}
		if err := g.AddEdgeLabeled(src, fmt.Sprintf("%s.f%d", src, i), 1, "F"); err != nil {
			t.Fatalf("AddEdgeLabeled: %v", err)
		}
	}
}

// TestPatternPredicate_IncomingSlotReadsLogarithmic is the complexity gate of
// rmp #3340: deciding a source of out-degree d reads at most
// bits.Len(d) + 2 neighbour cells — the binary search, the qualifying slot and
// the cell that ends the run — where the scan read every cell up to the slot,
// about d/2 here and d on a miss; a source below the index threshold reads its
// whole (short) column.
func TestPatternPredicate_IncomingSlotReadsLogarithmic(t *testing.T) {
	t.Parallel()
	const d = 4096
	g := lpg.New[string, float64](adjlist.Config{})
	seekHub(t, g, "h", d, func() {
		if err := g.AddEdgeLabeled("h", "t", 1, "A"); err != nil {
			t.Fatalf("AddEdgeLabeled: %v", err)
		}
	})
	seekHub(t, g, "s", 4, func() {
		if err := g.AddEdgeLabeled("s", "u", 1, "A"); err != nil {
			t.Fatalf("AddEdgeLabeled: %v", err)
		}
	})
	for _, tc := range []struct {
		name     string
		pp       *ast.PathPattern
		key      string
		want     bool
		maxReads uint64
	}{
		{"hub hit", incomingHop("A", ""), "t", true, uint64(bits.Len(d+1)) + 2},
		{"hub miss on type", incomingHop("Z", ""), "t", false, uint64(bits.Len(d+1)) + 2},
		{"small source", incomingHop("A", ""), "u", true, 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pe := newPatternEvaluator(g.ReadAt(nil), 0)
			pe.adjacencyCountsDisabled = true // the existence walk, not the count rewrite
			v, err := pe.EvalPattern(context.Background(), tc.pp, bindRow(t, g, "a", tc.key), nil)
			if err != nil || v != expr.BoolValue(tc.want) {
				t.Fatalf("EvalPattern = %v, %v; want %v", v, err, tc.want)
			}
			if pe.incomingEntryReads == 0 || pe.forwardSlotReads == 0 || pe.forwardSlotReads > tc.maxReads {
				t.Fatalf("%d sources decided with %d neighbour reads, want at least 1 source and 1..%d reads",
					pe.incomingEntryReads, pe.forwardSlotReads, tc.maxReads)
			}
		})
	}
}

// seekDiffFixture is a graph whose in-edge sources are hubs of out-degree 64
// (above the index threshold) as well as small nodes, with the relationships
// into the anchors t0, t1, t2 inside the hubs' entries: parallel pairs of one
// type and of two, an untyped relationship, a self-loop on a hub, and :L on
// some sources. Every node carries k = its key, so Cypher can address it.
func seekDiffFixture(t *testing.T) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	edge := func(src, dst, typ string) {
		var err error
		if typ == "" {
			err = g.AddEdge(src, dst, 1)
		} else {
			err = g.AddEdgeLabeled(src, dst, 1, typ)
		}
		if err != nil {
			t.Fatalf("edge %s-[%s]->%s: %v", src, typ, dst, err)
		}
	}
	seekHub(t, g, "h0", 64, func() {
		edge("h0", "t0", "A")
		edge("h0", "t2", "")
		edge("h0", "t0", "B") // parallel pair of two types
	})
	seekHub(t, g, "h1", 64, func() {
		edge("h1", "t0", "B") // parallel pair of one type
		edge("h1", "t0", "B")
		edge("h1", "t1", "A")
	})
	seekHub(t, g, "h2", 64, func() {
		edge("h2", "h2", "A") // self-loop on a hub
		edge("h2", "t1", "C")
	})
	edge("s0", "t2", "A")
	edge("s0", "t1", "B")
	edge("t1", "t1", "B") // self-loop on a small node
	for _, k := range []string{"h0", "h2", "s0", "t1"} {
		if err := g.SetNodeLabel(k, "L"); err != nil {
			t.Fatalf("SetNodeLabel(%s): %v", k, err)
		}
	}
	for _, k := range []string{"h0", "h1", "h2", "s0", "t0", "t1", "t2", "t3", "h0.f0"} {
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode(%s): %v", k, err)
		}
		if err := g.SetNodeProperty(k, "k", lpg.StringValue(k)); err != nil {
			t.Fatalf("SetNodeProperty(%s): %v", k, err)
		}
	}
	return g
}

// incomingHopTypes is `(a)<-[:T1|T2…]-(x)`, with x labelled when label is not
// empty; no types is untyped.
func incomingHopTypes(types []string, label string) *ast.PathPattern {
	pp := incomingHop("", label)
	pp.Head.Next.Relationship.Types = types
	return pp
}

// scanIncomingReference is the pre-#3340 per-source decision, kept as the
// reference: every source InNeighbourIDsAsOf lists at snap, and the node itself
// for its self-loops, has its entry scanned for slots into the node; the first
// slot whose own type qualifies decides with the far-node pattern.
func scanIncomingReference(t *testing.T, g *lpg.Graph[string, float64], snap *lpg.Snapshot, pp *ast.PathPattern, key string) bool {
	t.Helper()
	view := g.ReadAt(snap)
	pe := newPatternEvaluator(view, 0)
	mapper := g.AdjList().Mapper()
	dstID, ok := mapper.Lookup(key)
	if !ok {
		t.Fatalf("no id for %s", key)
	}
	s := step{rel: pp.Head.Next.Relationship, node: pp.Head.Next.Node}
	row := bindRow(t, g, "a", key)
	for _, src := range append(g.InNeighbourIDsAsOf(dstID, snap), dstID) {
		ev := view.EntryView(src)
		for i, nb := range ev.Neighbours {
			if nb != dstID {
				continue
			}
			srcKey, resolved := mapper.Resolve(src)
			if !resolved {
				break
			}
			if !pe.edgeMatchesRel(src, dstID, srcKey, key, handleAt(ev.Handles, i), cellAt(ev.Labels, i), s.rel) {
				continue
			}
			if pe.checkEndNode(s, src, row) {
				return true
			}
			break
		}
	}
	return false
}

// seekDiffPatterns are the hop shapes the differential runs, by name.
var seekDiffPatterns = []struct {
	name  string
	types []string
	label string
}{
	{"A", []string{"A"}, ""},
	{"B", []string{"B"}, ""},
	{"C", []string{"C"}, ""},
	{"A|B", []string{"A", "B"}, ""},
	{"untyped", nil, ""},
	{"A to L", []string{"A"}, "L"},
	{"B to L", []string{"B"}, "L"},
	{"untyped to L", nil, "L"},
	{"Z", []string{"Z"}, ""},
}

// seekDiffKeys are the anchors the differential probes.
var seekDiffKeys = []string{"t0", "t1", "t2", "t3", "h0", "h2", "s0", "h0.f0"}

// compareSeek evaluates every pattern of seekDiffPatterns at every key of
// seekDiffKeys at snap through the evaluator, with and without the count
// rewrites, and fails on any verdict that differs from the scan reference. It
// returns the number of true verdicts.
func compareSeek(t *testing.T, g *lpg.Graph[string, float64], snap *lpg.Snapshot, tag string) int {
	t.Helper()
	hits := 0
	for _, p := range seekDiffPatterns {
		pp := incomingHopTypes(p.types, p.label)
		for _, key := range seekDiffKeys {
			want := scanIncomingReference(t, g, snap, pp, key)
			if want {
				hits++
			}
			for _, disabled := range []bool{false, true} {
				pe := newPatternEvaluator(g.ReadAt(snap), 0)
				pe.adjacencyCountsDisabled = disabled
				v, err := pe.EvalPattern(context.Background(), pp, bindRow(t, g, "a", key), nil)
				if err != nil || v != expr.BoolValue(want) {
					t.Errorf("%s: (%s)<-[%s]-() rewrites-disabled=%v = %v, %v; the scan reference answers %v",
						tag, key, p.name, disabled, v, err, want)
				}
			}
		}
	}
	return hits
}

// TestPatternPredicate_IncomingSlotSeekMatchesScan is the differential gate of
// rmp #3340: at the present instant and at a snapshot pinned before a parallel
// slot, a hub self-loop and a small self-loop were removed and new slots were
// added, the seek answers every probe as the forward-list scan does.
func TestPatternPredicate_IncomingSlotSeekMatchesScan(t *testing.T) {
	t.Parallel()
	g := seekDiffFixture(t)
	hitsBefore := compareSeek(t, g, nil, "before writes")
	old := g.BeginRead()
	if old == nil {
		t.Fatal("BeginRead returned nil: MVCC is disarmed, so this test proves nothing")
	}
	defer g.EndRead(old)
	must(t).E(g.RemoveEdge("h0", "t0")) // one of the parallel :A/:B pair
	must(t).E(g.RemoveEdge("h2", "h2"))
	must(t).E(g.RemoveEdge("t1", "t1"))
	if err := g.AddEdgeLabeled("h1", "t3", 1, "C"); err != nil {
		t.Fatalf("AddEdgeLabeled: %v", err)
	}
	if err := g.AddEdgeLabeled("h2", "t2", 1, "B"); err != nil {
		t.Fatalf("AddEdgeLabeled: %v", err)
	}
	if got := compareSeek(t, g, old, "old snapshot"); got != hitsBefore {
		t.Errorf("old snapshot: %d true verdicts, %d before the writes: the snapshot did not hold", got, hitsBefore)
	}
	hitsNow := compareSeek(t, g, nil, "after writes")
	if hitsNow == hitsBefore || hitsNow == 0 {
		t.Errorf("after writes: %d true verdicts, %d before: the fixture does not discriminate", hitsNow, hitsBefore)
	}
}

// TestPatternPredicate_IncomingSlotSeekSeesOwnWrites pins uncommitted writes
// through a hub: inside a transaction the predicate sees the slot the
// transaction added to a hub's entry and not the one it removed, as EXISTS { }
// does, and a reader outside sees neither change.
func TestPatternPredicate_IncomingSlotSeekSeesOwnWrites(t *testing.T) {
	t.Parallel()
	g := seekDiffFixture(t)
	eng := NewEngine(g)
	const pred = "MATCH (n) WHERE n.k STARTS WITH 't' AND (n)<-[:C]-(:L) RETURN n.k AS k ORDER BY k"
	const ref = "MATCH (n) WHERE n.k STARTS WITH 't' AND EXISTS { MATCH (n)<-[:C]-(:L) } RETURN n.k AS k ORDER BY k"
	outside := []string{`"t1"`}
	if got := runRows(t, eng, pred); !slices.Equal(got, outside) {
		t.Fatalf("before the transaction: %v, want %v", got, outside)
	}
	tx, err := eng.BeginTx(context.Background())
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		"MATCH (h {k: 'h0'}), (t {k: 't3'}) CREATE (h)-[:C]->(t)",
		"MATCH ({k: 'h2'})-[r:C]->({k: 't1'}) DELETE r",
	} {
		res, err := tx.Exec(q, nil)
		if err != nil {
			t.Fatalf("Exec %q: %v", q, err)
		}
		_ = res.Close()
	}
	inTx := func(q string) []string {
		res, err := tx.Exec(q, nil)
		if err != nil {
			t.Fatalf("Exec %q: %v", q, err)
		}
		var out []string
		for res.Next() {
			out = append(out, res.ValueAt(0).String())
		}
		if err := res.Err(); err != nil {
			t.Fatalf("drain: %v", err)
		}
		_ = res.Close()
		return out
	}
	got, want := inTx(pred), inTx(ref)
	if !slices.Equal(got, want) || !slices.Equal(got, []string{`"t3"`}) {
		t.Fatalf("inside the transaction: predicate %v, EXISTS { } %v, want [\"t3\"]", got, want)
	}
	if got := runRows(t, eng, pred); !slices.Equal(got, outside) {
		t.Fatalf("outside the open transaction: %v, want %v: an uncommitted write leaked", got, outside)
	}
}

// Compile-time check: the visitor is the slot visitor the seam calls.
var _ interface {
	VisitSlot(uint64, uint32) bool
	VisitInSource(graph.NodeID) bool
} = (*incomingVisit)(nil)
