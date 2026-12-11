package lpg

// edge_property_frozen_bench_test.go — the reads, writes and freeze of edge
// properties after the adjacency freeze pass (rmp #3361). It uses only APIs
// that predate the frozen block, so the same file measures the write form and
// the frozen form across a change.
//
//	go test -run x -bench BenchmarkFrozenEdgeProps -benchmem -benchtime=300ms ./graph/lpg/
//
// Each edge carries three properties: "a" (int64), "s" (a short string) and
// "l" (a one-element list, a boxed cell). Reads run on a graph frozen by
// AdjList.Compact. "warm" reads 16 sources; "cold" spreads 2^20 edges over
// 2^20/degree sources and reads them in random order, so the property data
// (well above 64 MiB in either form) does not fit in cache.
//
// Layer: short (bench-only).

import (
	"context"
	"math/rand/v2"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgbuild"
)

var frozenBenchDegrees = []int{1, 16, 324, 4096}

// frozenBenchProps returns the three properties of edge i.
func frozenBenchProps(i int) []lpgbuild.Prop[PropertyValue] {
	return []lpgbuild.Prop[PropertyValue]{
		{Key: "a", Value: Int64Value(int64(i))},
		{Key: "s", Value: StringValue("value-" + strconv.Itoa(i))},
		{Key: "l", Value: ListValue([]PropertyValue{Int64Value(int64(i))})},
	}
}

// frozenBenchPair is one edge a read targets.
type frozenBenchPair struct {
	src, dst     int64
	srcID, dstID graph.NodeID
	handle       uint64
}

// buildFrozenBenchGraph builds sources x degree edges with the fused typed
// append, freezes the graph, and returns it with 4096 target edges in random
// order. The caller closes the graph.
func buildFrozenBenchGraph(b *testing.B, sources, degree int) (*Graph[int64, float64], []frozenBenchPair) {
	b.Helper()
	g := New[int64, float64](adjlist.Config{})
	type edge struct {
		src, dst int64
		h        uint64
	}
	edges := make([]edge, 0, sources*degree)
	next := int64(sources)
	for s := range sources {
		for d := range degree {
			h, err := g.addEdgeTyped(int64(s), next, 1, "T", frozenBenchProps(s*degree+d))
			if err != nil {
				b.Fatal(err)
			}
			edges = append(edges, edge{int64(s), next, h})
			next++
		}
	}
	g.AdjList().Compact(context.Background())
	rng := rand.New(rand.NewPCG(3361, uint64(sources*degree))) //nolint:gosec // G404: a fixed-seed benchmark access order, not a secret
	m := g.AdjList().Mapper()
	pairs := make([]frozenBenchPair, 4096)
	for i := range pairs {
		e := edges[rng.IntN(len(edges))]
		sid, _ := m.Lookup(e.src)
		did, _ := m.Lookup(e.dst)
		pairs[i] = frozenBenchPair{src: e.src, dst: e.dst, srcID: sid, dstID: did, handle: e.h}
	}
	return g, pairs
}

// BenchmarkFrozenEdgePropsRead measures the per-edge reads on a frozen graph.
func BenchmarkFrozenEdgePropsRead(b *testing.B) {
	for _, deg := range frozenBenchDegrees {
		for _, temp := range []string{"warm", "cold"} {
			sources := 16
			if temp == "cold" {
				sources = (1 << 20) / deg
			}
			var g *Graph[int64, float64]
			var pairs []frozenBenchPair
			graphOf := func(b *testing.B) {
				if g == nil {
					g, pairs = buildFrozenBenchGraph(b, sources, deg)
				}
			}
			run := func(name string, op func(p *frozenBenchPair) bool) {
				b.Run("d"+strconv.Itoa(deg)+"/"+temp+"/"+name, func(b *testing.B) {
					graphOf(b)
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; b.Loop(); i++ {
						if !op(&pairs[i&4095]) {
							b.Fatal("read found nothing")
						}
					}
				})
			}
			for _, key := range []string{"a", "s", "l"} {
				run("get-"+key, func(p *frozenBenchPair) bool {
					_, ok := g.GetEdgeProperty(p.src, p.dst, key)
					return ok
				})
				run("has-"+key, func(p *frozenBenchPair) bool {
					return g.EdgeHasProperty(p.src, p.dst, key)
				})
				run("byhandle-"+key, func(p *frozenBenchPair) bool {
					_, ok := g.EdgePropertyByHandleIDAsOf(p.srcID, p.dstID, p.handle, key, nil)
					return ok
				})
			}
			run("props", func(p *frozenBenchPair) bool {
				return len(g.EdgeProperties(p.src, p.dst)) == 3
			})
			run("foreach", func(p *frozenBenchPair) bool {
				n := 0
				g.ForEachEdgePropertyByID(p.srcID, p.dstID, func(string, PropertyValue) { n++ })
				return n == 3
			})
			if g != nil {
				_ = g.Close() // an in-memory graph; Close cannot fail here
			}
			g, pairs = nil, nil
		}
	}
}

// BenchmarkFrozenEdgePropsSet measures a property write that lands on a frozen
// block: 16 sources are written in rotation and refrozen (untimed) after each
// rotation, so every timed write is the first one after a freeze.
func BenchmarkFrozenEdgePropsSet(b *testing.B) {
	for _, deg := range frozenBenchDegrees {
		b.Run("d"+strconv.Itoa(deg), func(b *testing.B) {
			const sources = 16
			g, _ := buildFrozenBenchGraph(b, sources, deg)
			b.Cleanup(func() { _ = g.Close() }) // an in-memory graph; Close cannot fail here
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; b.Loop(); i++ {
				s := i % sources
				if s == 0 && i > 0 {
					b.StopTimer()
					g.AdjList().Compact(ctx)
					b.StartTimer()
				}
				dst := int64(sources + s*deg + (i/sources)%deg)
				if err := g.SetEdgeProperty(int64(s), dst, "a", Int64Value(int64(i))); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkFrozenEdgePropsFusedBuild measures building one source of the
// given degree with the fused typed append, then freezing it.
func BenchmarkFrozenEdgePropsFusedBuild(b *testing.B) {
	ctx := context.Background()
	for _, deg := range frozenBenchDegrees {
		b.Run("d"+strconv.Itoa(deg), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				g := New[int64, float64](adjlist.Config{})
				for d := range deg {
					if _, err := g.addEdgeTyped(0, int64(d+1), 1, "T", frozenBenchProps(d)); err != nil {
						b.Fatal(err)
					}
				}
				g.AdjList().Compact(ctx)
				_ = g.Close() // a fresh in-memory graph; Close cannot fail here
			}
		})
	}
}

// BenchmarkFrozenEdgePropsCompact measures the freeze pass alone on one source
// of the given degree, built untimed.
func BenchmarkFrozenEdgePropsCompact(b *testing.B) {
	ctx := context.Background()
	for _, deg := range frozenBenchDegrees {
		b.Run("d"+strconv.Itoa(deg), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				g := New[int64, float64](adjlist.Config{})
				for d := range deg {
					if _, err := g.addEdgeTyped(0, int64(d+1), 1, "T", frozenBenchProps(d)); err != nil {
						b.Fatal(err)
					}
				}
				b.StartTimer()
				g.AdjList().Compact(ctx)
				b.StopTimer()
				_ = g.Close() // a fresh in-memory graph; Close cannot fail here
				b.StartTimer()
			}
		})
	}
}
