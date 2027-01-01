package scenarios_test

import (
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
)

// denseCSR builds the CSR of the arcs src[i] -> dst[i] over the node ids
// 0 .. n-1, so a node's id is its integer key: the scenarios run search
// algorithms on a CSR and need no storage engine or key mapper. weights is
// parallel to src, or nil for an unweighted snapshot. Each node's run is
// ordered by csr.OrderRuns, the ordering BuildFromAdjList produces.
func denseCSR[W any](n int, src, dst []int, weights []W) *csr.CSR[W] {
	vertices := make([]uint64, n+1)
	for _, s := range src {
		vertices[s+1]++
	}
	for i := 1; i <= n; i++ {
		vertices[i] += vertices[i-1]
	}
	next := append([]uint64(nil), vertices[:n]...)
	edges := make([]graph.NodeID, len(src))
	var ws []W
	if weights != nil {
		ws = make([]W, len(src))
	}
	for i, s := range src {
		at := next[s]
		next[s]++
		edges[at] = graph.NodeID(dst[i])
		if ws != nil {
			ws[at] = weights[i]
		}
	}
	csr.OrderRuns(vertices, edges, ws, nil)
	return csr.FromArrays(vertices, edges, ws, uint64(n), uint64(len(src)))
}

// arcs collects the arcs a scenario adds, keyed by integer node keys.
type arcs struct {
	n        int
	src, dst []int
}

// add records the arc u -> v and grows the node count to cover both keys.
func (a *arcs) add(u, v int) {
	a.src, a.dst = append(a.src, u), append(a.dst, v)
	a.n = max(a.n, u+1, v+1)
}

// csr returns the unweighted CSR of the recorded arcs.
func (a *arcs) csr() *csr.CSR[struct{}] { return denseCSR[struct{}](a.n, a.src, a.dst, nil) }
