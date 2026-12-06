package search

// bfs_do_rmat_eval_test.go — evaluation harness for rmp #3045 (SIMD dense
// bitmaps for BFS-DO frontiers): a fixed Graph500 R-MAT benchmark at several
// scales and a randomised differential test against top-down BFS.

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
)

// rmatEvalCSR builds a symmetric CSR from a fixed-seed Graph500 R-MAT
// (a, b, c, d) = (57, 19, 19, 5) with the given scale and edge factor.
func rmatEvalCSR(tb testing.TB, scale, edgeFactor int, seed uint64) (*csr.CSR[struct{}], graph.NodeID) {
	tb.Helper()
	n := uint64(1) << scale
	a := adjlist.New[uint64, struct{}](adjlist.Config{})
	for i := range n {
		if err := a.AddNode(i); err != nil {
			tb.Fatalf("AddNode: %v", err)
		}
	}
	r := rand.New(rand.NewPCG(seed, ^seed)) //nolint:gosec // deterministic benchmark RNG
	for range uint64(edgeFactor) * n {
		src, dst := shapegen.RMATPick(r, n, 57, 76, 95)
		if src == dst {
			continue
		}
		if err := a.AddEdge(src, dst, struct{}{}); err != nil {
			tb.Fatalf("AddEdge: %v", err)
		}
	}
	c := csr.BuildFromAdjList(a).BuildSymmetric()
	s, _ := a.Mapper().Lookup(0)
	return c, s
}

// BenchmarkBFSDirectionOpt_RMAT runs BFS-DO from node 0 of fixed R-MAT graphs.
func BenchmarkBFSDirectionOpt_RMAT(b *testing.B) {
	for _, scale := range []int{14, 16, 18} {
		b.Run(fmt.Sprintf("scale=%d", scale), func(b *testing.B) {
			c, src := rmatEvalCSR(b, scale, 16, 3045)
			BFSDirectionOpt(c, src, func(graph.NodeID, int) bool { return true })
			b.ReportAllocs()
			for b.Loop() {
				BFSDirectionOpt(c, src, func(graph.NodeID, int) bool { return true })
			}
		})
	}
}

// TestBFSDirectionOpt_DifferentialRMAT checks, over randomised R-MAT graphs and
// sources, that BFS-DO visits exactly the nodes top-down BFS visits, at the same
// depths, and that the bottom-up phase was exercised.
func TestBFSDirectionOpt_DifferentialRMAT(t *testing.T) {
	t.Parallel()
	bottomUpRuns := 0
	for seed := uint64(1); seed <= 6; seed++ {
		c, _ := rmatEvalCSR(t, 10+int(seed%3), 8, seed)
		r := rand.New(rand.NewPCG(seed, 17)) //nolint:gosec // deterministic test RNG
		for range 4 {
			src := graph.NodeID(r.Uint64N(uint64(c.MaxNodeID())))
			want := map[graph.NodeID]int{}
			BFS(c, src, func(n graph.NodeID, d int) bool { want[n] = d; return true })
			got := map[graph.NodeID]int{}
			bottomUp := false
			_ = bfsDoCore(t.Context(), c, src, func(n graph.NodeID, d int) bool {
				if _, dup := got[n]; dup {
					t.Fatalf("seed %d src %d: node %d visited twice", seed, src, n)
				}
				got[n] = d
				return true
			}, func(_ int, bu bool) { bottomUp = bottomUp || bu })
			if len(got) != len(want) {
				t.Fatalf("seed %d src %d: DO visited %d nodes, BFS %d", seed, src, len(got), len(want))
			}
			for n, d := range want {
				if got[n] != d {
					t.Fatalf("seed %d src %d: node %d depth DO %d, BFS %d", seed, src, n, got[n], d)
				}
			}
			if bottomUp {
				bottomUpRuns++
			}
		}
	}
	if bottomUpRuns == 0 {
		t.Fatal("no run exercised the bottom-up phase; the differential proves nothing about it")
	}
}
