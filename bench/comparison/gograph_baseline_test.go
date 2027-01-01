// Package comparison hosts the GoGraph half of the cross-library
// comparison benchmark suite (task #159). The graph topology is
// identical to bench/comparison/networkx_baseline.py so the
// resulting numbers can be compared apples-to-apples.
package comparison

import (
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
)

const (
	cmpN = 1 << 14 // 16k nodes
	cmpE = 4 * cmpN
)

// buildComparisonGraph builds the comparison graph's CSR directly from its
// arcs over node ids 0 .. cmpN-1 (csr.FromArrays after csr.OrderRuns, the
// ordering BuildFromAdjList produces), so a node's id is its key: the
// algorithms run on the CSR and need no storage engine or key mapper. The arc
// stream is the same seeded draw as before.
func buildComparisonGraph(tb testing.TB) (c *csr.CSR[int64], src graph.NodeID) {
	tb.Helper()
	r := rand.New(rand.NewPCG(31, 1)) //nolint:gosec // deterministic seed
	from := make([]int, cmpE)
	to := make([]int, cmpE)
	ws := make([]int64, cmpE)
	for i := 0; i < cmpE; i++ {
		from[i], to[i], ws[i] = r.IntN(cmpN), r.IntN(cmpN), int64(r.IntN(100)+1)
	}
	vertices := make([]uint64, cmpN+1)
	for _, s := range from {
		vertices[s+1]++
	}
	for i := 1; i <= cmpN; i++ {
		vertices[i] += vertices[i-1]
	}
	next := append([]uint64(nil), vertices[:cmpN]...)
	edges := make([]graph.NodeID, cmpE)
	weights := make([]int64, cmpE)
	for i, s := range from {
		at := next[s]
		next[s]++
		edges[at], weights[at] = graph.NodeID(to[i]), ws[i]
	}
	csr.OrderRuns(vertices, edges, weights, nil)
	return csr.FromArrays(vertices, edges, weights, cmpN, cmpE), 0
}

func BenchmarkComparison_BFS(b *testing.B) {
	c, src := buildComparisonGraph(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		search.BFS(c, src, func(_ graph.NodeID, _ int) bool { return true })
	}
}

func BenchmarkComparison_Dijkstra(b *testing.B) {
	c, src := buildComparisonGraph(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = search.Dijkstra(c, src)
	}
}

func BenchmarkComparison_PageRank(b *testing.B) {
	c, _ := buildComparisonGraph(b)
	opts := centrality.PageRankOptions{Damping: 0.85, MaxIterations: 30, Tolerance: 1e-6}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _, _ = centrality.PageRank(c, opts)
	}
}
