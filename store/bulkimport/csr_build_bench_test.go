package bulkimport

// csr_build_bench_test.go — rmp #3050.
//
// Times the step of [Publish] that orders the edge list: csr.BuildFromAdjList
// over a bulk-imported graph, whose csr.OrderRuns sorts every source's
// neighbour run by (destination, handle). The ingest itself runs once, outside
// the timer, so the figure isolates the sort-bearing build.
//
//	go test -run x -bench BenchmarkImport_BuildCSR -benchmem -count=5 ./store/bulkimport/
//
// Two fixed datasets of 20 000 nodes and 200 000 typed, property-carrying
// edges:
//
//   - audit: the round-3 audit shape (bulkimport_bench_test.go), every source
//     with out-degree 10, so every run is short;
//   - hubs: half the edges leave 64 hub nodes (about 1 560 edges each) in
//     pseudo-random destination order, the long-run shape a power-law import
//     produces.
//
// Layer: short (bench-only).

import (
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// buildHubFixture returns the hubs dataset described above.
func buildHubFixture() ([]Node, []Edge[int64]) {
	nodes, edges := buildBenchFixture()
	key := func(i int) string { return "n" + strconv.Itoa(i) }
	for i := range edges {
		if i%2 == 0 {
			edges[i].Src = key(i % 64)
		}
	}
	return nodes, edges
}

func importForBench(b *testing.B, nodes []Node, edges []Edge[int64]) *lpg.Graph[string, int64] {
	b.Helper()
	builder := New[int64](Options{ExpectNodes: len(nodes)})
	if err := builder.AddNodes(nodes); err != nil {
		b.Fatal(err)
	}
	if err := builder.AddEdges(edges); err != nil {
		b.Fatal(err)
	}
	if _, err := builder.Finish(); err != nil {
		b.Fatal(err)
	}
	return builder.Graph()
}

func BenchmarkImport_BuildCSR(b *testing.B) {
	for _, ds := range []struct {
		name    string
		fixture func() ([]Node, []Edge[int64])
	}{
		{"audit", buildBenchFixture},
		{"hubs", buildHubFixture},
	} {
		b.Run(ds.name, func(b *testing.B) {
			nodes, edges := ds.fixture()
			g := importForBench(b, nodes, edges)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				c := csr.BuildFromAdjList[string, int64](g.AdjList())
				if got := len(c.EdgesSlice()); got != len(edges) {
					b.Fatalf("built %d edges, want %d", got, len(edges))
				}
			}
		})
	}
}
