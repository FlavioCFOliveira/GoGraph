package search

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestHierholzerUndirectedSelfLoops is the regression test of rmp #3627: a
// self-loop is one arc of the BuildSymmetric projection and must count 2 to
// its vertex's degree and appear once in the trail. Every success row is
// checked by a trail certificate, through HierholzerUndirected and
// HierholzerUndirectedCtx; the triangle-plus-loop row also runs through
// HierholzerUndirectedStore over a store holding the same relationships.
func TestHierholzerUndirectedSelfLoops(t *testing.T) {
	_ = testfw.Begin(t)
	tests := []struct {
		name    string
		n       int
		arcs    [][2]int // directed relationships; the CSR under test is their BuildSymmetric projection
		circuit bool     // a closed trail is required
		wantErr bool     // ErrNoEulerian expected
		store   bool     // also run HierholzerUndirectedStore
	}{
		{name: "single loop", n: 1, arcs: [][2]int{{0, 0}}, circuit: true},
		{name: "two loops on one node", n: 1, arcs: [][2]int{{0, 0}, {0, 0}}, circuit: true},
		{name: "triangle plus loop", n: 3, arcs: [][2]int{{0, 1}, {1, 2}, {2, 0}, {0, 0}}, circuit: true, store: true},
		{name: "path plus loop on middle", n: 3, arcs: [][2]int{{0, 1}, {1, 2}, {1, 1}}},
		{name: "two components each with a loop", n: 2, arcs: [][2]int{{0, 0}, {1, 1}}, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := arcsCSR(t, tc.n, tc.arcs).BuildSymmetric()
			runs := map[string]func() ([]graph.NodeID, error){
				"HierholzerUndirected":    func() ([]graph.NodeID, error) { return HierholzerUndirected(s) },
				"HierholzerUndirectedCtx": func() ([]graph.NodeID, error) { return HierholzerUndirectedCtx(context.Background(), s) },
			}
			for fn, run := range runs {
				trail, err := run()
				if tc.wantErr {
					if !errors.Is(err, ErrNoEulerian) || trail != nil {
						t.Fatalf("%s = (%v, %v), want (nil, ErrNoEulerian)", fn, trail, err)
					}
					continue
				}
				if err != nil {
					t.Fatalf("%s: %v", fn, err)
				}
				checkUndirectedTrail(t, fn, s, trail, tc.circuit)
			}
			if !tc.store {
				return
			}
			src, ids := arcsStoreSource(t, tc.n, tc.arcs)
			storeTrail, err := HierholzerUndirectedStore(context.Background(), src, storecsr.Filter{}, entryAccount(t, 0))
			if err != nil {
				t.Fatalf("HierholzerUndirectedStore: %v", err)
			}
			// Map store ids back to node indices for the certificate.
			index := make(map[graph.NodeID]graph.NodeID, len(ids))
			for k, id := range ids {
				index[graph.NodeID(id)] = graph.NodeID(k)
			}
			got := make([]graph.NodeID, len(storeTrail))
			for i, id := range storeTrail {
				k, ok := index[id]
				if !ok {
					t.Fatalf("HierholzerUndirectedStore trail %v names unknown store id %d", storeTrail, id)
				}
				got[i] = k
			}
			want, _ := HierholzerUndirected(s)
			if len(got) != len(want) {
				t.Fatalf("HierholzerUndirectedStore trail %v has length %d, CSR trail %v has %d", got, len(got), want, len(want))
			}
			checkUndirectedTrail(t, "HierholzerUndirectedStore", s, got, tc.circuit)
		})
	}
}

// checkUndirectedTrail verifies that trail is an Eulerian trail of the
// symmetric CSR s: consecutive vertices are arcs of s, every undirected edge
// (a non-loop as its arc pair, a loop as its single arc) is used exactly
// once, the length is E+1, and a circuit closes.
func checkUndirectedTrail(t *testing.T, fn string, s *csr.CSR[struct{}], trail []graph.NodeID, circuit bool) {
	t.Helper()
	verts, edges := s.VerticesSlice(), s.EdgesSlice()
	remaining := map[[2]graph.NodeID]int{}
	numEdges := 0
	for u := range len(verts) - 1 {
		for k := verts[u]; k < verts[u+1]; k++ {
			v := edges[k]
			switch {
			case int(v) == u:
				remaining[[2]graph.NodeID{v, v}]++
				numEdges++
			case graph.NodeID(u) < v:
				// Each non-loop edge is counted from its smaller endpoint.
				remaining[[2]graph.NodeID{graph.NodeID(u), v}]++
				numEdges++
			}
		}
	}
	if len(trail) != numEdges+1 {
		t.Fatalf("%s trail %v has length %d, want E+1 = %d", fn, trail, len(trail), numEdges+1)
	}
	for i := 1; i < len(trail); i++ {
		a, b := min(trail[i-1], trail[i]), max(trail[i-1], trail[i])
		key := [2]graph.NodeID{a, b}
		if remaining[key] == 0 {
			t.Fatalf("%s trail %v: step %d (%d-%d) is not an unused edge", fn, trail, i, trail[i-1], trail[i])
		}
		remaining[key]--
	}
	if circuit && trail[0] != trail[len(trail)-1] {
		t.Fatalf("%s trail %v does not close", fn, trail)
	}
}
