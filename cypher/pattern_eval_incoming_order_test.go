package cypher

// pattern_eval_incoming_order_test.go — rmp #3316: the in-edge-index read that
// replaced the walk of every node must visit the same sources in the same order,
// so that a pattern comprehension or a variable-length search enumerates its
// matches in the order it did. The reference is the walk itself.
//
// Layer: short.

import (
	"fmt"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// walkSources is the reference: every interned id, in [graph.Mapper.Walk]
// order, whose entry at view's instant holds a slot pointing at dst — dst itself
// included when includeSelf is set.
func walkSources(view *lpg.ReadView[string, float64], dst graph.NodeID, includeSelf bool) []graph.NodeID {
	var ids []graph.NodeID
	view.AdjList().Mapper().Walk(func(id graph.NodeID, _ string) bool {
		ids = append(ids, id)
		return true
	})
	var out []graph.NodeID
	for _, id := range ids {
		if id == dst && !includeSelf {
			continue
		}
		if slices.Contains(view.EntryView(id).Neighbours, dst) {
			out = append(out, id)
		}
	}
	return out
}

// TestIncomingSources_WalkOrder pins [patternEvaluator.incomingSources] to the
// walk it replaced — same set, same order, self-loop at its own position — at
// the present and at a snapshot taken before arcs were removed and added. The
// sources span many Mapper shards, so an order by NodeID instead of by
// (shard, index) fails.
func TestIncomingSources_WalkOrder(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, float64](adjlist.Config{})
	const n = 600
	for i := range n {
		if err := g.AddNode(fmt.Sprintf("v%d", i)); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
	}
	edge := func(src, dst string) {
		if err := g.AddEdgeLabeled(src, dst, 1, "R"); err != nil {
			t.Fatalf("AddEdgeLabeled %s->%s: %v", src, dst, err)
		}
	}
	for i := 1; i < n; i += 3 {
		edge(fmt.Sprintf("v%d", i), "v0")
	}
	edge("v0", "v0")
	edge("v4", "v0") // a second slot from one source: the source is listed once

	old := g.BeginRead()
	if old == nil {
		t.Fatal("BeginRead returned nil: MVCC is disarmed, so the snapshot half proves nothing")
	}
	defer g.EndRead(old)
	must(t).E(g.RemoveEdge("v7", "v0"))
	edge("v2", "v0")

	dst, ok := g.AdjList().Mapper().Lookup("v0")
	if !ok {
		t.Fatal("v0 not interned")
	}
	for _, at := range []struct {
		name string
		snap *lpg.Snapshot
	}{{"present", nil}, {"snapshot", old}} {
		for _, self := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/includeSelf=%v", at.name, self), func(t *testing.T) {
				view := g.ReadAt(at.snap)
				want := walkSources(view, dst, self)
				cands := newPatternEvaluator(view, 0).incomingSources(dst, self)
				got := make([]graph.NodeID, 0, cands.len())
				for k := range cands.len() {
					got = append(got, cands.at(k))
				}
				if !slices.Equal(got, want) {
					t.Fatalf("incomingSources = %v\nwalk          = %v", got, want)
				}
				if len(want) < n/3 {
					t.Fatalf("reference holds %d sources, want >= %d: the fixture is wrong", len(want), n/3)
				}
			})
		}
	}
}
