package cypher_test

// fresh_nested_3222_bench_test.go — rmp #3222 cost evidence: a write over a
// row that holds a large collected list. Reads of node values nested in
// collections are made fresh on the read side, so a write must cost no more
// with a large list in the row; this benchmark is the A/B against a943439d.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func BenchmarkWriteOverCollectedList_3222(b *testing.B) {
	const nodes = 2000
	eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
	ctx := context.Background()
	setup, err := eng.RunInTxAny(ctx, "UNWIND range(1, $n) AS i CREATE (:B {i: i})", map[string]any{"n": nodes})
	if err != nil {
		b.Fatal(err)
	}
	for setup.Next() {
	}
	if err := setup.Close(); err != nil {
		b.Fatal(err)
	}
	// Every row holds the whole collected list l while x, one of its nodes,
	// is written; the SET right-hand side reads a property after the
	// statement's first write.
	const q = "MATCH (n:B) WITH collect(n) AS l UNWIND l AS x SET x.v = x.i + 1 RETURN count(*) AS c"
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := eng.RunInTxAny(ctx, q, nil)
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
}
