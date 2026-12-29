package metrics_test

import (
	"context"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// allocsRuns is the number of calls testing.AllocsPerRun averages.
const allocsRuns = 50

// weightedCSR returns a random CSR over n nodes with e arcs of non-negative
// weights, its runs ordered.
func weightedCSR(r *rand.Rand, n, e int) *csr.CSR[int64] {
	vertices := make([]uint64, n+1)
	src := make([]int, e)
	for i := range src {
		src[i] = r.IntN(n)
		vertices[src[i]+1]++
	}
	for i := 1; i <= n; i++ {
		vertices[i] += vertices[i-1]
	}
	next := make([]uint64, n)
	copy(next, vertices[:n])
	edges := make([]graph.NodeID, e)
	weights := make([]int64, e)
	for _, s := range src {
		edges[next[s]] = graph.NodeID(r.IntN(n))
		weights[next[s]] = r.Int64N(1000)
		next[s]++
	}
	csr.OrderRuns(vertices, edges, weights, nil)
	return csr.FromArrays(vertices, edges, weights, uint64(n), uint64(e))
}

// zeroHeuristic is the A* heuristic of the allocation test: admissible, and a
// top-level function so passing it allocates nothing.
func zeroHeuristic(graph.NodeID) int64 { return 0 }

// TestAllocsZeroSearchInto: search.DijkstraInto, search.BellmanFordInto and
// search.AStarInto over a random weighted CSR, with dist, parent, found and
// path buffers sized once, allocate nothing per call once warm
// (testing.AllocsPerRun = 0), and agree with each other on every distance. The
// count is asserted only in a build without the race detector or coverage,
// whose instrumentation allocates (the make test-uninstrumented phase).
func TestAllocsZeroSearchInto(t *testing.T) {
	env := testfw.Begin(t)
	if raceEnabled || testlayers.Instrumented() {
		t.Skip("environment precondition: allocation counts need a build without -race and coverage (make test-uninstrumented)")
	}
	r := env.Rand()
	c := weightedCSR(r, 500, 4000)
	n := int(c.MaxNodeID())
	ctx := context.Background()
	dist, parent, found := make([]int64, n), make([]graph.NodeID, n), make([]bool, n)
	bdist, bparent, bfound := make([]int64, n), make([]graph.NodeID, n), make([]bool, n)
	adist, aparent, afound := make([]int64, n), make([]graph.NodeID, n), make([]bool, n)
	path := make([]graph.NodeID, 0, n)
	src := graph.NodeID(r.IntN(n))
	var errD, errB, errA error
	dijkstra := func() { errD = search.DijkstraInto(ctx, c, src, dist, parent, found) }
	// Not every node can be reached from src; the search for a path needs one that can.
	dijkstra()
	if errD != nil {
		t.Fatal(errD)
	}
	dst := graph.NodeID(r.IntN(n))
	for !found[dst] {
		dst = (dst + 1) % graph.NodeID(n)
	}
	bellman := func() { errB = search.BellmanFordInto(ctx, c, src, bdist, bparent, bfound) }
	astar := func() { _, errA = search.AStarInto(ctx, c, src, dst, zeroHeuristic, adist, aparent, afound, &path) }
	for _, tc := range []struct {
		name, awaits string
		fn           func()
		err          *error
	}{
		{"DijkstraInto", "", dijkstra, &errD},
		{"BellmanFordInto", "", bellman, &errB},
		{"AStarInto", "", astar, &errA},
	} {
		tc.fn() // warm the pools; the results feed the distance check below
		if *tc.err != nil {
			t.Fatalf("%s: %v", tc.name, *tc.err)
		}
		t.Run(tc.name, func(t *testing.T) {
			if tc.awaits != "" {
				testfw.AwaitsFix(t, tc.awaits)
			}
			if allocs := testing.AllocsPerRun(allocsRuns, tc.fn); allocs != 0 {
				t.Errorf("%s allocated %v times per call with pre-sized buffers, want 0", tc.name, allocs)
			}
			if *tc.err != nil {
				t.Fatalf("%s: %v", tc.name, *tc.err)
			}
		})
	}
	for i := range n {
		if found[i] != bfound[i] || (found[i] && dist[i] != bdist[i]) {
			t.Fatalf("node %d: Dijkstra (%d, %v), Bellman-Ford (%d, %v)", i, dist[i], found[i], bdist[i], bfound[i])
		}
	}
	if found[dst] && (!afound[dst] || adist[dst] != dist[dst]) {
		t.Fatalf("A* to %d: (%d, %v), Dijkstra %d", dst, adist[dst], afound[dst], dist[dst])
	}
}
