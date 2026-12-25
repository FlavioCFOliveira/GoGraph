package cypher

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// BenchmarkScanProperties_4019 runs scans that read properties of every node (rmp #4019), over
// 20,000 :P nodes with four :K relationships each, in a page cache that holds them.
func BenchmarkScanProperties_4019(b *testing.B) {
	const nodes = 20_000
	g := lpgtest.New[string, float64](b, lpg.Config{PageCacheBytes: 64 << 20}, codec.String(), codec.Float64Weight())
	eng := NewEngine(g)
	b.Cleanup(func() { _ = eng.Close() })
	run := func(b *testing.B, q string, ps map[string]any) {
		b.Helper()
		res, err := eng.RunAny(b.Context(), q, ps)
		if err != nil {
			b.Fatalf("%s: %v", q, err)
		}
		for res.Next() {
		}
		if err := res.Close(); err != nil {
			b.Fatalf("%s: %v", q, err)
		}
	}
	run(b, "CREATE INDEX FOR (n:P) ON (n.id) OPTIONS {indexType: 'btree'}", nil)
	run(b, fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:P {id: i, score: i * 7919 %% %d, age: i %% 90, name: 'person ' + i, city: 'city' + (i %% 100)})", nodes-1, nodes), nil)
	for k := range 4 {
		for lo := 0; lo < nodes; lo += 5000 {
			ids := make([]any, 5000)
			for i := range ids {
				ids[i] = int64(lo + i)
			}
			run(b, "UNWIND $ids AS i MATCH (a:P {id: i}), (b:P {id: (i * $m + $k) % $n}) CREATE (a)-[:K]->(b)", map[string]any{
				"ids": ids, "m": int64(31 + 12*k), "k": int64(17 * k), "n": int64(nodes)})
		}
	}
	for _, c := range []struct{ name, q string }{
		{"Return3", "MATCH (n:P) RETURN n.id, n.name, n.city"},
		{"FilterCount", "MATCH (n:P) WHERE n.city = 'city7' RETURN count(n)"},
		{"FilterReturn2", "MATCH (n:P) WHERE n.age < 45 RETURN n.id, n.score"},
		{"Sum", "MATCH (n:P) RETURN sum(n.age)"},
		{"SumAllNodes", "MATCH (n) RETURN sum(n.age)"},
		{"GroupBy", "MATCH (n:P) RETURN n.city AS c, count(*) AS k, avg(n.age) AS a"},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				run(b, c.q, nil)
			}
		})
	}
}
