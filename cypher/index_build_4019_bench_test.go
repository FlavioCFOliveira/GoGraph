package cypher

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// BenchmarkIndexBuild_4019 builds a range index over a property of 50,000 nodes, in a page cache
// that holds them (rmp #4019).
func BenchmarkIndexBuild_4019(b *testing.B) {
	const nodes = 50_000
	g := lpgtest.New[string, float64](b, lpg.Config{PageCacheBytes: 128 << 20}, codec.String(), codec.Float64Weight())
	eng := NewEngine(g)
	b.Cleanup(func() { _ = eng.Close() })
	run := func(b *testing.B, q string) {
		b.Helper()
		res, err := eng.RunAny(b.Context(), q, nil)
		if err != nil {
			b.Fatalf("%s: %v", q, err)
		}
		for res.Next() {
		}
		if err := res.Close(); err != nil {
			b.Fatalf("%s: %v", q, err)
		}
	}
	for lo := 0; lo < nodes; lo += 10_000 {
		run(b, fmt.Sprintf("UNWIND range(%d, %d) AS i CREATE (:P {uid: i, score: i * 7919 %% %d, name: 'person ' + i})", lo, lo+9999, nodes))
	}
	for _, p := range []string{"uid", "score", "name"} {
		b.Run(p, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				run(b, "CREATE INDEX ix FOR (n:P) ON (n."+p+") OPTIONS {indexType: 'btree'}")
				b.StopTimer()
				run(b, "DROP INDEX ix")
				b.StartTimer()
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*nodes), "ns/entry")
		})
	}
}
