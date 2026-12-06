package cypher

// anchor_swap_anonymous_bench_test.go — rmp #2604: the cost of an anonymous
// pattern head against the same pattern with the head named.
//
// The fixture is the #2603 hub: one :Hub whose R degree is `degree` (all but one
// edge to :Other nodes), and 50 :Leaf nodes of which one touches the hub. The
// written order anchors the hub and walks its whole R adjacency; the swap anchors
// :Leaf and walks one edge. #2603 declined the swap for the anonymous spelling,
// which cost 62x at degree 1601 and 1705x at degree 40000; with the swap
// recovered, the two spellings should cost the same.

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// benchAnchorGraph is [buildAnchorGraph] for a benchmark: the statements run
// through a seed engine, so the count store is maintained as in production.
func benchAnchorGraph(b *testing.B, stmts ...string) *lpg.Graph[string, float64] {
	b.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	seed := NewEngine(g)
	for _, q := range stmts {
		res, err := seed.RunInTx(context.Background(), q, nil)
		if err != nil {
			b.Fatalf("RunInTx(%q): %v", q, err)
		}
		for res.Next() { // intentional full drain
		}
		if err := res.Err(); err != nil {
			b.Fatalf("Err(%q): %v", q, err)
		}
		if err := res.Close(); err != nil {
			b.Fatalf("Close(%q): %v", q, err)
		}
	}
	return g
}

func BenchmarkAnchorSwapAnonymousHead(b *testing.B) {
	for _, degree := range []int{1601, 40000} {
		for _, dir := range []struct{ name, other, leaf, arrow string }{
			{"outward", "(:Other {i:i})-[:R]->(h)", "(l)-[:R]->(h)", "<-[:R]-"},
			{"inward", "(h)-[:R]->(:Other {i:i})", "(h)-[:R]->(l)", "-[:R]->"},
		} {
			g := benchAnchorGraph(b,
				"CREATE (:Hub {tag:0})",
				fmt.Sprintf("MATCH (h:Hub) UNWIND range(1,%d) AS i CREATE %s", degree-1, dir.other),
				"UNWIND range(1,50) AS i CREATE (:Leaf {i:i})",
				"MATCH (h:Hub),(l:Leaf {i:1}) CREATE "+dir.leaf,
			)
			e := NewEngine(g)
			for _, arm := range []struct{ name, q string }{
				{"named", "MATCH (a:Hub)" + dir.arrow + "(b:Leaf) RETURN count(*)"},
				{"anonymous", "MATCH (:Hub)" + dir.arrow + "(b:Leaf) RETURN count(*)"},
			} {
				b.Run(fmt.Sprintf("%s/degree=%d/%s", dir.name, degree, arm.name), func(b *testing.B) {
					ctx := context.Background()
					b.ReportAllocs()
					for b.Loop() {
						r, err := e.Run(ctx, arm.q, nil)
						if err != nil {
							b.Fatal(err)
						}
						var n expr.Value
						for r.Next() {
							n = r.ValueAt(0)
						}
						if err := r.Err(); err != nil {
							b.Fatal(err)
						}
						if err := r.Close(); err != nil {
							b.Fatal(err)
						}
						if v, ok := n.(expr.IntegerValue); !ok || v != 1 {
							b.Fatalf("count(*) = %v, want 1", n)
						}
					}
				})
			}
		}
	}
}
