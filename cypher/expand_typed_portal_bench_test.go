package cypher_test

// expand_typed_portal_bench_test.go — synthetic reproductions of the Portal BASE
// Expand shapes behind rmp #3332, #3333 and #3334.
//
//   - Q079 shape: an :Entity hub whose incoming adjacency is dominated by a type
//     the pattern does not ask for, expanded through one type (the typed scan
//     discarded 91.8 % of the slots it read on the real data).
//   - Q054 shape: a two-hop pattern whose middle and far endpoints carry a lone
//     label, so each hop is followed by a label-only filter.
//   - a multi-type hop, `[:AWARDED_BY|AWARDED_TO]`, which merges type blocks.
//
// The graph is built once per benchmark through the public Go API, so the file
// compiles unchanged against the tree before the change and the two can be
// compared with benchstat.
//
// Layer: short (benchmarks run only on request).

import (
	"context"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// portalShapeGraph builds buyers, suppliers, contracts and bids:
//
//	(:Contract)-[:AWARDED_BY]->(:Entity)   buyer = i mod buyers (hubs)
//	(:Contract)-[:AWARDED_TO]->(:Entity)   supplier = buyers + (7i mod suppliers)
//	(:Contract)-[:HAS_BID]->(:Bid)          bidsPer per contract
//	(:Bid)-[:BID_BY]->(:Entity)            bidder = (13i+j) mod buyers (hub noise)
//
// Every contract carries price and basePrice; price exceeds basePrice on every
// third contract.
func portalShapeGraph(tb testing.TB, buyers, suppliers, contracts, bidsPer int) *lpg.Graph[string, float64] {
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
	ents := buyers + suppliers
	for i := 0; i < ents; i++ {
		k := "e" + strconv.Itoa(i)
		node(k, "Entity")
		if err := g.SetNodeProperty(k, "key", lpg.StringValue(k)); err != nil {
			tb.Fatalf("SetNodeProperty: %v", err)
		}
	}
	for i := 0; i < contracts; i++ {
		c := "c" + strconv.Itoa(i)
		node(c, "Contract")
		base := int64(100)
		price := int64(90)
		if i%3 == 0 {
			price = 150
		}
		if err := g.SetNodeProperty(c, "basePrice", lpg.Int64Value(base)); err != nil {
			tb.Fatalf("SetNodeProperty: %v", err)
		}
		if err := g.SetNodeProperty(c, "price", lpg.Int64Value(price)); err != nil {
			tb.Fatalf("SetNodeProperty: %v", err)
		}
		edge(c, "e"+strconv.Itoa(i%buyers), "AWARDED_BY")
		edge(c, "e"+strconv.Itoa(buyers+(7*i)%suppliers), "AWARDED_TO")
		for j := 0; j < bidsPer; j++ {
			bid := "b" + strconv.Itoa(i) + "_" + strconv.Itoa(j)
			node(bid, "Bid")
			edge(c, bid, "HAS_BID")
			edge(bid, "e"+strconv.Itoa((13*i+j)%buyers), "BID_BY")
		}
	}
	return g
}

// runCount drains q on eng and returns the number of rows.
func runCount(b *testing.B, eng *cypher.Engine, q string) int {
	b.Helper()
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		b.Fatalf("Run: %v", err)
	}
	n := 0
	for res.Next() {
		n++
	}
	if err := res.Err(); err != nil {
		b.Fatalf("Err: %v", err)
	}
	_ = res.Close()
	return n
}

// BenchmarkPortalShapeExpand measures the three shapes on one warm engine. The
// CSR pair, its type column and (after the change) its type index are built by
// the warm-up run, so each iteration measures the traversal itself.
func BenchmarkPortalShapeExpand(b *testing.B) {
	g := portalShapeGraph(b, 40, 400, 8000, 6)
	eng := cypher.NewEngine(g)
	cases := []struct {
		name, q string
		rows    int
	}{
		// Q079 shape: typed reverse expand from every hub, then typed forward
		// expand from each contract, row mode (grouping).
		{"Q079_hub_typed", `MATCH (a:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(b:Entity)
RETURN a.key AS a, count(*) AS n`, 40},
		// Q054 shape: label-only filters after each hop and a property filter.
		{"Q054_label_filtered", `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)-[:AWARDED_TO]->(s:Entity)
WHERE c.basePrice > 0 AND c.price > c.basePrice
WITH b, s, count(c) AS above
WHERE above >= 1
RETURN count(*) AS pairs`, 1},
		// Multi-type hop: two type blocks merged in (dst, handle) order.
		{"multi_type_hub", `MATCH (a:Entity)<-[:AWARDED_BY|AWARDED_TO]-(c)
RETURN a.key AS a, count(c) AS n`, 440},
	}
	for _, tc := range cases {
		if n := runCount(b, eng, tc.q); n != tc.rows {
			b.Fatalf("%s: %d rows, want %d", tc.name, n, tc.rows)
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				runCount(b, eng, tc.q)
			}
		})
	}
}
