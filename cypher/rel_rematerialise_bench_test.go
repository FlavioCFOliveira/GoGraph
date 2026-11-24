package cypher_test

// rel_rematerialise_bench_test.go — the benchmark of rmp #2919.
//
// A relationship variable carried across a WITH is re-materialised from its
// row coordinates; since rmp #2910 its properties are the bound relationship's
// own, and reading them through the public by-handle map cost +20% ns/op and
// +65% B/op on `WITH r RETURN r.w`. The materialiser now streams the cells of
// the relationship's slot (rmp #2919, #3137). The graph is a multigraph whose
// relationships carry three properties, half of them parallel to a sibling.
//
// Run with:
//
//	go test -run=^$ -bench=BenchmarkRelRematerialiseWith -benchmem -count=10 ./cypher/

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// newRematerialiseEngine seeds n nodes in a ring, each with two parallel
// relationships to its successor carrying w, k and s.
func newRematerialiseEngine(b testing.TB, n int) *cypher.Engine {
	b.Helper()
	eng := cypher.NewEngine(lpg.New[string, float64](adjlist.Config{}))
	ctx := context.Background()
	run := func(q string) {
		res, err := eng.RunInTx(ctx, q, nil)
		if err != nil {
			b.Fatalf("%s: %v", q, err)
		}
		for res.Next() {
		}
		if err := res.Err(); err != nil {
			b.Fatalf("%s: %v", q, err)
		}
		_ = res.Close() // drained; errors reported by Err
	}
	run(fmt.Sprintf("UNWIND range(0, %d) AS i CREATE (:N {id: i})", n-1))
	run(fmt.Sprintf(`MATCH (a:N), (b:N) WHERE b.id = (a.id + 1) %% %d
		CREATE (a)-[:R {w: a.id, k: 'x', s: 1.5}]->(b), (a)-[:R {w: a.id + 1, k: 'y', s: 2.5}]->(b)`, n))
	return eng
}

func BenchmarkRelRematerialiseWith(b *testing.B) {
	for _, q := range []struct{ name, query string }{
		{"with_key", `MATCH ()-[r:R]->() WITH r RETURN r.w`},
		{"with_properties", `MATCH ()-[r:R]->() WITH r RETURN properties(r)`},
	} {
		b.Run(q.name, func(b *testing.B) {
			eng := newRematerialiseEngine(b, 500)
			ctx := context.Background()
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				res, err := eng.Run(ctx, q.query, nil)
				if err != nil {
					b.Fatal(err)
				}
				rows := 0
				for res.Next() {
					rows++
				}
				if err := res.Err(); err != nil {
					b.Fatal(err)
				}
				_ = res.Close() // drained; errors reported by Err
				if rows != 1000 {
					b.Fatalf("rows = %d, want 1000", rows)
				}
			}
		})
	}
}
