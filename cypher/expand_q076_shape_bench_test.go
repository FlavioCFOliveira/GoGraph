package cypher_test

// expand_q076_shape_bench_test.go — a synthetic reproduction of Portal BASE Q076
// (rmp #3354): a supplier's first-year capture of a buyer. Its dominant Expand
// is the last clause's typed REVERSE hop from a buyer hub, `(b)<-[:AWARDED_BY]-
// (other:Contract)`, re-initialised once per (supplier, buyer) row under a
// CorrelatedApply and walking the hub's whole AWARDED_BY type block each time.
//
// The query is Q076 verbatim. The graph is built through the public Go API, so
// the file compiles unchanged against the tree before the change and the two
// can be compared with benchstat.
//
// Layer: short (benchmarks run only on request).

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// q076Query is Portal BASE Q076, verbatim.
const q076Query = `MATCH (s:Entity)<-[:AWARDED_TO]-(c:Contract)
WHERE s.key <> 'unidentified' AND c.signingDate IS NOT NULL
WITH s, min(c.signingDate) AS firstSeen
WHERE firstSeen >= date('2012-07-01')
MATCH (s)<-[:AWARDED_TO]-(c:Contract)-[:AWARDED_BY]->(b:Entity)
WHERE c.signingDate < firstSeen + duration({months: 12})
WITH s, firstSeen, b, sum(c.price) AS captured
MATCH (b)<-[:AWARDED_BY]-(other:Contract)
WHERE other.signingDate >= firstSeen AND other.signingDate < firstSeen + duration({months: 12})
WITH s, firstSeen, b, captured, sum(other.price) AS buyerTotal
WHERE buyerTotal > 0 AND captured / buyerTotal >= 0.3
RETURN s.key AS supplier, firstSeen, b.key AS buyer, captured, captured / buyerTotal AS share
ORDER BY captured DESC, supplier, buyer
LIMIT 100`

// q076Graph builds buyer hubs, suppliers and contracts:
//
//	(:Contract)-[:AWARDED_BY]->(:Entity)   buyer    = i mod buyers (hubs)
//	(:Contract)-[:AWARDED_TO]->(:Entity)   supplier = buyers + (7i + i/3) mod suppliers
//	(:Contract)-[:HAD_BIDDER]->(:Entity)   i mod 3 bidders among the buyers (hub noise)
//
// Every contract carries a signingDate spread over ten years and a price.
func q076Graph(tb testing.TB, buyers, suppliers, contracts int) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpgtest.StringFloat64(tb)
	q076Fill(tb, g, buyers, suppliers, contracts, time.Date(2010, 1, 1, 0, 0, 0, 0, time.UTC), 3650)
	return g
}

// q076Fill gives g the nodes and relationships of [q076Graph], with the dates of the contracts
// spread over days from day0.
func q076Fill(tb testing.TB, g *lpg.Graph[string, float64], buyers, suppliers, contracts int, day0 time.Time, days int) {
	tb.Helper()
	node := func(k, label string) {
		if err := g.AddNode(k); err != nil {
			tb.Fatalf("AddNode %s: %v", k, err)
		}
		if err := g.SetNodeLabel(k, label); err != nil {
			tb.Fatalf("SetNodeLabel %s: %v", k, err)
		}
	}
	prop := func(k, name string, v lpg.PropertyValue) {
		if err := g.SetNodeProperty(k, name, v); err != nil {
			tb.Fatalf("SetNodeProperty %s.%s: %v", k, name, err)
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
		prop(k, "key", lpg.StringValue(k))
	}
	for i := 0; i < contracts; i++ {
		c := "c" + strconv.Itoa(i)
		node(c, "Contract")
		prop(c, "signingDate", lpg.DateValue(day0.AddDate(0, 0, (37*i)%days)))
		prop(c, "price", lpg.Float64Value(float64(100+i%50)))
		edge(c, "e"+strconv.Itoa(i%buyers), "AWARDED_BY")
		edge(c, "e"+strconv.Itoa(buyers+(7*i+i/3)%suppliers), "AWARDED_TO")
		for j := 0; j < i%3; j++ {
			edge(c, "e"+strconv.Itoa((11*i+97*j+1)%buyers), "HAD_BIDDER")
		}
	}
}

// BenchmarkQ076BuyerHub measures Q076 on one warm engine. Every supplier of its graph has a contract
// before the date that the first WITH asks for, so nothing reaches the joins: it measures the first
// MATCH, from the small page cache of a test graph. [BenchmarkQ076HubJoin] measures the join.
func BenchmarkQ076BuyerHub(b *testing.B) {
	g := q076Graph(b, 40, 2000, 24000)
	eng := cypher.NewEngine(g)
	want := runCount(b, eng, q076Query)
	b.Run("Q076_buyer_hub", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if n := runCount(b, eng, q076Query); n != want {
				b.Fatalf("%d rows, want %d", n, want)
			}
		}
	})
}

// BenchmarkQ076HubJoin measures Q076 on a graph whose suppliers all reach the join with the hubs: 1,200
// pairs of supplier and buyer over 40 buyers of 200 contracts each (rmp #4143). "cached" has the whole
// graph in the page cache, "small cache" the 4 MiB of a test graph.
func BenchmarkQ076HubJoin(b *testing.B) {
	for _, c := range []struct {
		name string
		page int64
	}{{"cached", 256 << 20}, {"small cache", 0}} {
		b.Run(c.name, func(b *testing.B) {
			g := lpgtest.New[string, float64](b, lpg.Config{PageCacheBytes: c.page}, codec.String(), codec.Float64Weight())
			q076Fill(b, g, 40, 800, 8000, time.Date(2013, 1, 1, 0, 0, 0, 0, time.UTC), 730)
			eng := cypher.NewEngine(g)
			want := runCount(b, eng, q076Query)
			b.ReportAllocs()
			for b.Loop() {
				if n := runCount(b, eng, q076Query); n != want {
					b.Fatalf("%d rows, want %d", n, want)
				}
			}
		})
	}
}

// BenchmarkJoinHubOnce measures a join in which each hub comes once, which the plan does not show,
// so that the rows of each are kept for nothing (rmp #4143). "inner=n" is the number of rows of a hub.
// "one row" is a lookup: one outer row.
func BenchmarkJoinHubOnce(b *testing.B) {
	const hubs = 4000
	for _, fan := range []int{1, 5, 50} {
		b.Run("inner="+strconv.Itoa(fan), func(b *testing.B) {
			g := lpgtest.New[string, float64](b, lpg.Config{PageCacheBytes: 256 << 20}, codec.String(), codec.Float64Weight())
			eng := cypher.NewEngine(g)
			n := min(hubs, 40000/fan)
			for _, q := range []string{
				"UNWIND range(1, " + strconv.Itoa(n) + ") AS i CREATE (:A {i: i})-[:R]->(:B {i: i})",
				"MATCH (b:B) UNWIND range(1, " + strconv.Itoa(fan) + ") AS j CREATE (b)-[:S]->(:C {v: j})",
				"CREATE INDEX FOR (a:A) ON (a.i)",
			} {
				res, err := eng.RunInTx(context.Background(), q, nil)
				if err == nil {
					err = res.Close() // a statement that writes has run
				}
				if err != nil {
					b.Fatalf("%s: %v", q, err)
				}
			}
			for _, c := range []struct{ name, where string }{{"all", ""}, {"one row", "WHERE a.i = 7 "}} {
				q := "MATCH (a:A)-[:R]->(b) " + c.where + "WITH a, b MATCH (b)-[:S]->(c) WHERE c.v >= a.i - a.i RETURN count(c.v) AS n"
				b.Run(c.name, func(b *testing.B) {
					runCount(b, eng, q)
					b.ReportAllocs()
					for b.Loop() {
						runCount(b, eng, q)
					}
				})
			}
		})
	}
}
