package cypher_test

// expand_q079_triangle_bench_test.go — a synthetic reproduction of the whole
// Portal BASE Q079 query (rmp #3347): three contract-mediated hops that close a
// buyer/supplier triangle, executed as two correlated Applies whose last hop is
// an expand-into seek.
//
// The shape mirrors what the real-data PROFILE shows: entities are both buyers
// and suppliers, so every hop fans out; contract out-runs mix short (<= 8 slots,
// full scan) and long (typed index) runs; entity in-runs carry relationships of
// types the pattern does not ask for (HAD_BIDDER, AWARDED_TO), which a short
// run's full scan reads and rejects.
//
// The graph is built through the public Go API, so the file compiles unchanged
// against the tree before the change and the two can be compared with benchstat.
//
// Layer: short (benchmarks run only on request).

import (
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// q079Query is Portal BASE Q079, verbatim.
const q079Query = `MATCH (a:Entity)<-[:AWARDED_BY]-(:Contract)-[:AWARDED_TO]->(b:Entity),
      (b)<-[:AWARDED_BY]-(:Contract)-[:AWARDED_TO]->(c:Entity),
      (c)<-[:AWARDED_BY]-(:Contract)-[:AWARDED_TO]->(a)
WHERE a.key < b.key AND a.key < c.key AND b <> c
  AND NOT a.key = 'unidentified' AND NOT b.key = 'unidentified' AND NOT c.key = 'unidentified'
RETURN a.key AS entity1, b.key AS entity2, c.key AS entity3, count(*) AS contractTriples
ORDER BY contractTriples DESC, entity1, entity2, entity3
LIMIT 100`

// q079TriangleGraph builds entities and contracts:
//
//	(:Contract)-[:AWARDED_BY]->(:Entity)   buyer    = (7i) mod buyers
//	(:Contract)-[:AWARDED_TO]->(:Entity)   supplier = (13i + i/5) mod entities
//	(:Contract)-[:HAD_BIDDER]->(:Entity)   i mod 3 bidders (in-run noise)
//	(:Contract)-[:CLASSIFIED_AS]->(:Cpv)   7 + i mod 4 codes (typed out-runs, as on the real data)
//
// Buyers are the first `buyers` entities, which are suppliers too, so the
// pattern closes triangles.
func q079TriangleGraph(tb testing.TB, entities, buyers, contracts, cpvs int) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	node := func(k, label string) {
		if err := g.AddNode(k); err != nil {
			tb.Fatalf("AddNode %s: %v", k, err)
		}
		if err := g.SetNodeLabel(k, label); err != nil {
			tb.Fatalf("SetNodeLabel %s: %v", k, err)
		}
	}
	edge := func(src, dst, typ string) {
		if err := g.AddEdgeLabeled(src, dst, 1, typ); err != nil {
			tb.Fatalf("AddEdgeLabeled %s-[%s]->%s: %v", src, typ, dst, err)
		}
	}
	for i := 0; i < entities; i++ {
		k := "e" + strconv.Itoa(i)
		node(k, "Entity")
		if err := g.SetNodeProperty(k, "key", lpg.StringValue(k)); err != nil {
			tb.Fatalf("SetNodeProperty: %v", err)
		}
	}
	for i := 0; i < cpvs; i++ {
		node("p"+strconv.Itoa(i), "Cpv")
	}
	for i := 0; i < contracts; i++ {
		c := "c" + strconv.Itoa(i)
		node(c, "Contract")
		edge(c, "e"+strconv.Itoa((7*i)%buyers), "AWARDED_BY")
		edge(c, "e"+strconv.Itoa((13*i+i/5)%entities), "AWARDED_TO")
		for j := 0; j < i%3; j++ {
			edge(c, "e"+strconv.Itoa((11*i+97*j+1)%entities), "HAD_BIDDER")
		}
		for j := 0; j < 7+i%4; j++ {
			edge(c, "p"+strconv.Itoa((i+j*31)%cpvs), "CLASSIFIED_AS")
		}
	}
	return g
}

// BenchmarkQ079Triangle measures the full Q079 shape and an untyped two-hop
// shape (no-regression control) on one warm engine.
func BenchmarkQ079Triangle(b *testing.B) {
	g := q079TriangleGraph(b, 1500, 300, 9000, 64)
	eng := cypher.NewEngine(g)
	cases := []struct{ name, q string }{
		{"Q079_triangle", q079Query},
		{"untyped_two_hop", `MATCH (a:Entity)<--(c)-->(d)
RETURN a.key AS a, count(*) AS n`},
	}
	for _, tc := range cases {
		want := runCount(b, eng, tc.q)
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if n := runCount(b, eng, tc.q); n != want {
					b.Fatalf("%d rows, want %d", n, want)
				}
			}
		})
	}
}
