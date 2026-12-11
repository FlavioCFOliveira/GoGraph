package cypher

// node_prop_prefetch_hint_3342_test.go — one prefetch slot reused from row to
// row, across nodes of different bag layouts and across read views, answers
// every read exactly as the shared resolver does (rmp #3342).
//
// Layer: short.

import (
	"fmt"
	"testing"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestNodePropPrefetch_ReusedSlotMatchesSharedResolver fills ONE
// [nodePropPrefetch] row after row, as a pooled arena slot is filled, with
// nodes drawn from narrow, wide and map-tier bags of several key sets, through
// a snapshot view and then the current view, switching between two key lists,
// and checks every key against [lazyNodeResolver].
func TestNodePropPrefetch_ReusedSlotMatchesSharedResolver(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		g := lpg.New[string, float64](adjlist.Config{})
		defer func() { _ = g.Close() }()
		const universe = 24
		key := func(i int) string { return fmt.Sprintf("k%02d", i) }
		nNodes := rapid.IntRange(1, 6).Draw(rt, "nodes")
		ids := make([]graph.NodeID, nNodes)
		for ni := range nNodes {
			name := fmt.Sprintf("n%d", ni)
			if err := g.AddNode(name); err != nil {
				rt.Fatal(err)
			}
			width := rapid.SampledFrom([]int{0, 4, 12, universe}).Draw(rt, name+"/width")
			skip := rapid.IntRange(-1, universe-1).Draw(rt, name+"/skip")
			for i := range width {
				if i != skip {
					if err := g.SetNodeProperty(name, key(i), prefetchValue(rt, name+key(i))); err != nil {
						rt.Fatal(err)
					}
				}
			}
			ids[ni], _ = g.AdjList().Mapper().Lookup(name)
		}
		snap := g.BeginRead()
		defer g.EndRead(snap)
		if err := g.SetNodeProperty("n0", key(3), lpg.Int64Value(-7)); err != nil {
			rt.Fatal(err)
		}
		pool := make([]string, 0, universe+1)
		for i := range universe {
			pool = append(pool, key(i))
		}
		pool = append(pool, "never-set")
		distinct := func(label string) []string {
			return rapid.SliceOfNDistinct(rapid.SampledFrom(pool), 1, 6, func(s string) string { return s }).Draw(rt, label)
		}
		lists := [][]string{distinct("listA"), distinct("listB")}

		var p nodePropPrefetch
		for _, view := range []*lpg.ReadView[string, float64]{g.ReadAt(snap), g.ReadAt(nil)} {
			shared := lazyNodeResolver{g: view}
			for row := range rapid.IntRange(1, 20).Draw(rt, "rows") {
				id := uint64(ids[rapid.IntRange(0, nNodes-1).Draw(rt, fmt.Sprintf("row%d/node", row))])
				keys := lists[rapid.IntRange(0, 1).Draw(rt, fmt.Sprintf("row%d/list", row))]
				p.fill(view, id, keys)
				for _, k := range pool {
					got, gotOK := p.NodeProperty(id, k)
					want, wantOK := shared.NodeProperty(id, k)
					if gotOK != wantOK || (wantOK && fmt.Sprintf("%T %v", got, got) != fmt.Sprintf("%T %v", want, want)) ||
						(wantOK && !expr.Equivalent(got, want)) {
						rt.Fatalf("row %d NodeProperty(%d, %q): batch (%v, %v), shared (%v, %v)", row, id, k, got, gotOK, want, wantOK)
					}
				}
			}
		}
	})
}
