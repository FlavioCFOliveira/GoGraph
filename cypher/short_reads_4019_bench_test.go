package cypher

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// BenchmarkReads_4019 runs the reads that were much slower on the paged engine than on
// v0.19.0 (rmp #3981, #4019), over 20,000 :P nodes with ten :K relationships each.
func BenchmarkReads_4019(b *testing.B) {
	const nodes = 20_000
	g := lpgtest.StringFloat64(b)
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
	run(b, "CREATE INDEX FOR (n:P) ON (n.score) OPTIONS {indexType: 'btree'}", nil)
	run(b, fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:P {id: i, score: i * 7919 %% %d, age: i %% 90, name: 'person ' + i, city: 'city' + (i %% 100)})", nodes-1, nodes), nil)
	for k := range 10 {
		for lo := 0; lo < nodes; lo += 5000 {
			run(b, "UNWIND $ids AS i MATCH (a:P {id: i}), (b:P {id: (i * $m + $k) % $n}) CREATE (a)-[:K]->(b)", map[string]any{
				"ids": func() []any {
					ids := make([]any, 5000)
					for i := range ids {
						ids[i] = int64(lo + i)
					}
					return ids
				}(), "m": int64(31 + 12*k), "k": int64(17 * k), "n": int64(nodes)})
		}
	}
	ids := make([]any, 100)
	for i := range ids {
		ids[i] = int64(i * 197 % nodes)
	}
	for _, c := range []struct {
		name, q string
		ps      func(i int64) map[string]any
	}{
		{"Range100", "MATCH (n:P) WHERE n.score >= $lo AND n.score < $hi RETURN n.id, n.score", func(i int64) map[string]any {
			lo := i * 7919 % (nodes - 100)
			return map[string]any{"lo": lo, "hi": lo + 100}
		}},
		{"UnwindSet100", "UNWIND $ids AS id MATCH (n:P {id: id}) SET n.age = $v", func(i int64) map[string]any { return map[string]any{"ids": ids, "v": i} }},
		{"Point", "MATCH (n:P {id: $id}) RETURN n.name, n.age", func(i int64) map[string]any { return map[string]any{"id": i * 7919 % nodes} }},
		{"Hop1", "MATCH (:P {id: $id})-[:K]->(f) RETURN f.id, f.name", func(i int64) map[string]any { return map[string]any{"id": i * 7919 % nodes} }},
		{"ShortestPath", "MATCH (a:P {id: $a}), (b:P {id: $b}), p = shortestPath((a)-[:K*..8]->(b)) RETURN length(p)", func(i int64) map[string]any {
			return map[string]any{"a": i * 7919 % nodes, "b": i * 104729 % nodes}
		}},
		{"ScanFilter", "MATCH (n:P) WHERE n.city = $c RETURN count(n)", func(i int64) map[string]any { return map[string]any{"c": fmt.Sprintf("city%d", i%100)} }},
		{"Sum", "MATCH (n:P) RETURN sum(n.age)", func(int64) map[string]any { return nil }},
		{"CountRels", "MATCH (:P)-[r:K]->(:P) RETURN count(r)", func(int64) map[string]any { return nil }},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := int64(1); b.Loop(); i++ {
				run(b, c.q, c.ps(i))
			}
		})
	}
}
