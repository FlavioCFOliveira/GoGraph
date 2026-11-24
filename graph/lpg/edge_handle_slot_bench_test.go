package lpg

// edge_handle_slot_bench_test.go — rmp #3137 benchmarks of the slot-backed
// relationship properties, shaped as the micro-benchmarks of the design
// (docs/design-edge-property-dedup-2026-11.md, "Evidence and method"): one hub
// source whose relationships carry the gograph GG_REL shape — 3 int, 2 float
// and 4 string properties — written by handle, as Cypher writes them.
//
// Run with GOGRAPH_FSYNC_LATENCY=off; nothing here touches a disk.

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// ggRelProps is the GG_REL property shape of the gograph graph.
func ggRelProps(i int) []edgeHandlePropertyRestore {
	return []edgeHandlePropertyRestore{
		{Key: "gen", Value: Int64Value(int64(i % 3))},
		{Key: "ord", Value: Int64Value(int64(i))},
		{Key: "uid", Value: Int64Value(int64(i) * 7)},
		{Key: "weight", Value: Float64Value(float64(i) / 3)},
		{Key: "confidence_score", Value: Float64Value(0.5)},
		{Key: "confidence", Value: StringValue("EXTRACTED")},
		{Key: "relation", Value: StringValue("calls")},
		{Key: "source_file", Value: StringValue("pkg/file" + strconv.Itoa(i%50) + ".go")},
		{Key: "payload", Value: StringValue(strings.Repeat("p", 280) + strconv.Itoa(i))},
	}
}

// benchHub builds a hub of degree deg whose relationships carry ggRelProps,
// written by handle. It returns the graph, the hub id, the target ids and the
// handles, slot-aligned.
func benchHub(b *testing.B, deg int) (*Graph[string, float64], graph.NodeID, []graph.NodeID, []uint64) {
	b.Helper()
	g := New[string, float64](adjlist.Config{})
	hs := make([]uint64, deg)
	for i := range hs {
		h, err := g.AddEdgeH("h", fmt.Sprintf("d%d", i), 1)
		if err != nil {
			b.Fatal(err)
		}
		hs[i] = h
	}
	m := g.adj.Mapper()
	src, _ := m.Lookup("h")
	dst := make([]graph.NodeID, deg)
	recs := make([]edgeHandleSlotRestore, deg)
	for i := range hs {
		dst[i], _ = m.Lookup(fmt.Sprintf("d%d", i))
		recs[i] = edgeHandleSlotRestore{Dst: dst[i], Handle: hs[i], Props: ggRelProps(i)}
	}
	if _, _, err := g.restoreEdgeHandleSlots(src, recs, false); err != nil {
		b.Fatal(err)
	}
	return g, src, dst, hs
}

var benchDegrees = []int{16, 610, 2048}

// benchStride is the step between the relationships successive reads visit:
// coprime with every degree above, so a run touches every relationship.
const benchStride = 7919

// BenchmarkEdgePropertyByHandle reads one int property of one relationship by
// its handle (the design's "Read, deg 16 / 610 / 2,048" row: A3 22.3 / 26.9 /
// 34.5 ns/op, the bag 21.8 / 32.7 / 36.3).
func BenchmarkEdgePropertyByHandle(b *testing.B) {
	for _, deg := range benchDegrees {
		b.Run("deg="+strconv.Itoa(deg), func(b *testing.B) {
			g, src, dst, hs := benchHub(b, deg)
			b.ReportAllocs()
			b.ResetTimer()
			j := 0
			for b.Loop() {
				j = (j + benchStride) % deg
				if _, ok := g.EdgePropertyByHandleIDAsOf(src, dst[j], hs[j], "gen", nil); !ok {
					b.Fatal("missing")
				}
			}
		})
	}
}

// BenchmarkEdgePropertyByHandle_ParallelHub reads one relationship of one hub
// from GOMAXPROCS goroutines (the design's "Parallel reads of one hub" row:
// 17.5 ns/op wall at 10 goroutines, the bag 170.9).
func BenchmarkEdgePropertyByHandle_ParallelHub(b *testing.B) {
	g, src, dst, hs := benchHub(b, 610)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		j := 0
		for pb.Next() {
			j = (j + benchStride) % len(hs)
			if _, ok := g.EdgePropertyByHandleIDAsOf(src, dst[j], hs[j], "gen", nil); !ok {
				b.Fatal("missing")
			}
		}
	})
}

// BenchmarkEdgePropertyColumnFilter counts the relationships of a hub whose
// int key equals 1, reading the key's column cell of every slot (the design's
// "Filter by key over all edges" row: 10.1 ns/edge, the bag 111.1). It reports
// ns per relationship.
func BenchmarkEdgePropertyColumnFilter(b *testing.B) {
	g, src, _, _ := benchHub(b, 2048)
	keyID, _ := g.pkeys.Lookup("gen")
	b.ReportAllocs()
	b.ResetTimer()
	var edges int
	for b.Loop() {
		v := g.EntryViewAsOf(src, nil)
		blk := asEdgePropCols(v.Aux)
		n := 0
		for s := range len(v.Neighbours) {
			if pv, ok := blk.get(keyID, s); ok {
				if x, _ := pv.Int64(); x == 1 {
					n++
				}
			}
		}
		if n == 0 {
			b.Fatal("no match")
		}
		edges += len(v.Neighbours)
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(edges), "ns/edge")
}

// BenchmarkSetEdgePropertyByHandle writes one property of one relationship by
// handle (the design's write row: A 468 / 506 / 1,104 / 2,299 ns/op at degree
// 1 / 16 / 610 / 2,048; before A 923 / 992 / 1,950 / 3,370).
func BenchmarkSetEdgePropertyByHandle(b *testing.B) {
	for _, deg := range append([]int{1}, benchDegrees...) {
		b.Run("deg="+strconv.Itoa(deg), func(b *testing.B) {
			g, src, dst, hs := benchHub(b, deg)
			b.ReportAllocs()
			b.ResetTimer()
			j, i := 0, int64(0)
			for b.Loop() {
				j = (j + benchStride) % deg
				i++
				if err := g.SetEdgePropertyByHandleID(src, dst[j], hs[j], "ord", Int64Value(i)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
