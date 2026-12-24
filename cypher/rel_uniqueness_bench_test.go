package cypher_test

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// BenchmarkRelUniqueness measures the relationship uniqueness check of rmp #3778
// and the entity equality of rmp #3783 on the statements they touch. OnePath and
// the grouping statements must not pay for either; Product and HashJoin run the
// check on every joined row; Correlated excludes inside the expansion.
func BenchmarkRelUniqueness(b *testing.B) {
	eng := cypher.NewEngine(lpgtest.StringFloat64(b))
	b.Cleanup(func() {
		if err := eng.Close(); err != nil {
			b.Errorf("engine close: %v", err)
		}
	})
	run := func(b *testing.B, q string) {
		b.Helper()
		res, err := eng.RunInTxAny(context.Background(), q, nil)
		if err != nil {
			b.Fatal(err)
		}
		for res.Next() {
		}
		if err := res.Err(); err != nil {
			b.Fatal(err)
		}
		if err := res.Close(); err != nil {
			b.Fatal(err)
		}
	}
	run(b, "UNWIND range(1, 100) AS i CREATE (:P {k: i})-[:T]->(:Q {k: i})")
	for _, c := range []struct{ name, q string }{
		{"OnePath", "MATCH (a:P)-[r:T]->(b) RETURN a.k, b.k"},
		{"OnePathCount", "MATCH (a:P)-[:T]->(b) RETURN count(*)"},
		{"Product", "MATCH (a:P)-[:T]->(b), (c:P)-[:T]->(d) RETURN count(*)"},
		{"HashJoin", "MATCH (a:P)-[:T]->(b), (c:P)-[:T]->(d) WHERE a.k = c.k RETURN count(*)"},
		{"Correlated", "MATCH (a:P)-[:T]->(b), (a)-[:T]->(c) RETURN count(*)"},
		{"ProductVarLength", "MATCH (a:P)-[:T*1..2]->(b), (c:P)-[:T*1..2]->(d) RETURN count(*)"},
		{"CountDistinctNode", "MATCH (a:P)-[:T]->(b) RETURN count(DISTINCT a)"},
		{"GroupByNode", "MATCH (a:P)-[:T]->(b) WITH a, count(b) AS n RETURN sum(n)"},
		{"DistinctInteger", "MATCH (a:P) RETURN DISTINCT a.k"},
		{"NodeEquality", "MATCH (a:P)-[:T]->(b) WHERE a <> b RETURN count(*)"},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				run(b, c.q)
			}
		})
	}
}
