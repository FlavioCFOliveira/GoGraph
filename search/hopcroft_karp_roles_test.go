package search

import (
	"context"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestHopcroftKarpIndependentRoles pins the documented contract of
// HopcroftKarp: the right side is a copy of every NodeID, so an arc whose
// destination is below nLeft is an ordinary left→right edge, and out-arcs of
// NodeIDs at or above nLeft are ignored (rmp #3631).
func TestHopcroftKarpIndependentRoles(t *testing.T) {
	testfw.Begin(t)
	const none = ^graph.NodeID(0)
	tests := []struct {
		name   string
		n      int
		arcs   [][2]int
		nLeft  int
		matchL []graph.NodeID
		size   int
	}{
		{"destination below nLeft", 3, [][2]int{{0, 1}, {1, 2}}, 2, []graph.NodeID{1, 2}, 2},
		{"ordinary bipartite", 4, [][2]int{{0, 2}, {0, 3}, {1, 2}}, 2, []graph.NodeID{3, 2}, 2},
		{"right out-arcs ignored", 4, [][2]int{{0, 2}, {2, 3}, {3, 1}}, 2, []graph.NodeID{2, none}, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := arcsCSR(t, tc.n, tc.arcs)
			m, err := HopcroftKarpCtx(context.Background(), c, tc.nLeft)
			if err != nil {
				t.Fatalf("HopcroftKarpCtx: %v", err)
			}
			if m.Size != tc.size || !slices.Equal(m.MatchL, tc.matchL) {
				t.Fatalf("got MatchL %v Size %d, want %v Size %d", m.MatchL, m.Size, tc.matchL, tc.size)
			}
			if len(m.MatchR) != int(c.MaxNodeID()) {
				t.Fatalf("len(MatchR) = %d, want MaxNodeID %d", len(m.MatchR), c.MaxNodeID())
			}
			for l, r := range m.MatchL {
				if r != none && m.MatchR[r] != graph.NodeID(l) {
					t.Fatalf("MatchR[%d] = %d, want %d", r, m.MatchR[r], l)
				}
			}
		})
	}
}
