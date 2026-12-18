package search

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestEulerEmptyGraph is the regression test of rmp #3628: on a graph
// without arcs every Euler entry point, directed and undirected, CSR and
// store, returns ErrNoEulerian with a nil trail.
func TestEulerEmptyGraph(t *testing.T) {
	_ = testfw.Begin(t)
	ctx := context.Background()
	for _, n := range []int{0, 1, 2} {
		c := csr.FromArrays[struct{}](make([]uint64, n+1), nil, nil, uint64(n), 0)
		if got := int(c.MaxNodeID()); got != n {
			t.Fatalf("fixture: MaxNodeID() = %d, want %d", got, n)
		}
		s := c.BuildSymmetric()
		src, _ := arcsStoreSource(t, n, nil)
		runs := []struct {
			name string
			run  func() ([]graph.NodeID, error)
		}{
			{"Hierholzer", func() ([]graph.NodeID, error) { return Hierholzer(c) }},
			{"HierholzerCtx", func() ([]graph.NodeID, error) { return HierholzerCtx(ctx, c) }},
			{"HierholzerStore", func() ([]graph.NodeID, error) {
				return HierholzerStore(ctx, src, storecsr.Filter{}, entryAccount(t, 0))
			}},
			{"HierholzerUndirected", func() ([]graph.NodeID, error) { return HierholzerUndirected(s) }},
			{"HierholzerUndirectedCtx", func() ([]graph.NodeID, error) { return HierholzerUndirectedCtx(ctx, s) }},
			{"HierholzerUndirectedStore", func() ([]graph.NodeID, error) {
				return HierholzerUndirectedStore(ctx, src, storecsr.Filter{}, entryAccount(t, 0))
			}},
		}
		for _, r := range runs {
			t.Run(r.name+"/nodes="+strconv.Itoa(n), func(t *testing.T) {
				trail, err := r.run()
				if !errors.Is(err, ErrNoEulerian) || trail != nil {
					t.Fatalf("%s on %d nodes without arcs = (%v, %v), want (nil, ErrNoEulerian)", r.name, n, trail, err)
				}
			})
		}
	}
}
