package cypher_test

// row_materialisation_3335_bench_test.go — the Portal BASE shapes of rmp #3335,
// #3336 and #3337 on a synthetic procurement graph: contracts with two dozen
// properties (strings, numbers, Dates), executed in municipalities that belong
// to districts, awarded to entities.
//
// Layer: short (benchmarks run only under -bench).

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

const (
	procContracts      = 20000
	procMunicipalities = 200
	procDistricts      = 20
	procEntities       = 2000
)

// procurementGraph builds the fixture: every contract carries 24 properties,
// one :EXECUTED_IN municipality (a tenth of them a district directly) and one
// :AWARDED_TO entity; every municipality is :PART_OF one district.
func procurementGraph(tb testing.TB) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	tb.Cleanup(func() { _ = g.Close() })
	must := func(err error) {
		if err != nil {
			tb.Fatal(err)
		}
	}
	node := func(k, label string, props map[string]lpg.PropertyValue) {
		must(g.AddNode(k))
		must(g.SetNodeLabel(k, label))
		for name, v := range props {
			must(g.SetNodeProperty(k, name, v))
		}
	}
	for d := range procDistricts {
		node(fmt.Sprintf("d%d", d), "District", map[string]lpg.PropertyValue{"key": lpg.StringValue(fmt.Sprintf("district-%d", d))})
	}
	for m := range procMunicipalities {
		k := fmt.Sprintf("m%d", m)
		node(k, "Municipality", map[string]lpg.PropertyValue{"key": lpg.StringValue(fmt.Sprintf("municipality-%d", m))})
		must(g.AddEdgeLabeled(k, fmt.Sprintf("d%d", m%procDistricts), 1, "PART_OF"))
	}
	for e := range procEntities {
		node(fmt.Sprintf("e%d", e), "Entity", map[string]lpg.PropertyValue{"key": lpg.StringValue(fmt.Sprintf("entity-%d", e))})
	}
	base := time.Date(2012, 1, 1, 0, 0, 0, 0, time.UTC)
	for c := range procContracts {
		k := fmt.Sprintf("c%d", c)
		props := map[string]lpg.PropertyValue{
			"contractId":      lpg.StringValue(fmt.Sprintf("contract-%06d", c)),
			"object":          lpg.StringValue(fmt.Sprintf("Aquisição de bens e serviços, lote %d", c%97)),
			"price":           lpg.Float64Value(float64(c%5000) * 13.7),
			"effectivePrice":  lpg.Float64Value(float64(c%4000) * 11.3),
			"signingDate":     lpg.DateValue(base.AddDate(0, 0, c%1096)),
			"publicationDate": lpg.DateValue(base.AddDate(0, 0, c%1096+3)),
			"closeDate":       lpg.DateValue(base.AddDate(0, 0, c%1096+90)),
			"procedureType":   lpg.StringValue("Ajuste Direto Regime Geral"),
			"contractType":    lpg.StringValue("Aquisição de bens móveis"),
			"cpv":             lpg.StringValue(fmt.Sprintf("%08d-%d", 30000000+c%800, c%9)),
			"executionDays":   lpg.Int64Value(int64(30 + c%300)),
			"framework":       lpg.BoolValue(c%7 == 0),
			"centralised":     lpg.BoolValue(c%11 == 0),
		}
		for j := range 11 {
			props[fmt.Sprintf("extra%02d", j)] = lpg.StringValue(fmt.Sprintf("value-%d-%d", j, c%31))
		}
		node(k, "Contract", props)
		place := fmt.Sprintf("m%d", c%procMunicipalities)
		if c%10 == 0 {
			place = fmt.Sprintf("d%d", c%procDistricts)
		}
		must(g.AddEdgeLabeled(k, place, 1, "EXECUTED_IN"))
		must(g.AddEdgeLabeled(k, fmt.Sprintf("e%d", c%procEntities), 1, "AWARDED_TO"))
	}
	return g
}

// BenchmarkRowMaterialisation3335 runs one Portal BASE shape per sub-benchmark.
func BenchmarkRowMaterialisation3335(b *testing.B) {
	eng := cypher.NewEngine(procurementGraph(b))
	ctx := context.Background()
	from := expr.NewDate(2013, 1, 1)
	to := expr.NewDate(2013, 3, 31)
	for _, bc := range []struct {
		name   string
		q      string
		params map[string]expr.Value
	}{
		// Q087: an unread path in the filter, length(p) in the grouping key.
		{"Q087ShortestPathLength", `MATCH (a:Contract {contractId: 'contract-000000'})
MATCH p = shortestPath((a)-[:EXECUTED_IN|AWARDED_TO*..4]-(x:Contract))
WHERE x <> a
RETURN length(p) / 2 AS hops, count(x) AS n ORDER BY hops`, nil},
		// Q019/Q060: collect(c) read through size() and UNWIND.
		{"Q019CollectUnwind", `MATCH (m:Municipality)<-[:EXECUTED_IN]-(c:Contract)
WITH m, count(c) AS contracts, collect(c) AS cs
UNWIND cs AS c
MATCH (c)-[:AWARDED_TO]->(s:Entity)
RETURN m.key AS municipality, contracts, count(DISTINCT s) AS suppliers
ORDER BY municipality`, nil},
		// Q032: a CASE result null-tested, then collect(DISTINCT c) read by size().
		{"Q032CaseCollectSize", `MATCH (c:Contract)-[:EXECUTED_IN]->(l)
OPTIONAL MATCH (l)-[:PART_OF]->(up:District)
WITH c, l, CASE WHEN l:District THEN l WHEN l:Municipality THEN up END AS d
WHERE d IS NOT NULL
WITH d, collect(DISTINCT c) AS cs, count(DISTINCT CASE WHEN l:Municipality THEN l END) AS municipalities
RETURN d.key AS district, size(cs) AS contracts, municipalities
ORDER BY district`, nil},
		// Q026: three properties of each contract a date range admits.
		{"Q026MultiProperty", `MATCH (c:Contract)
WHERE c.signingDate >= $from AND c.signingDate <= $to
RETURN c.contractId AS contract, c.object AS object, c.price AS awarded
ORDER BY awarded DESC, contract
LIMIT 20`, map[string]expr.Value{"from": from, "to": to}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				res, err := eng.Run(ctx, bc.q, bc.params)
				if err != nil {
					b.Fatal(err)
				}
				n := 0
				for res.Next() {
					n++
				}
				if err := res.Err(); err != nil {
					b.Fatal(err)
				}
				_ = res.Close()
				if n == 0 {
					b.Fatal("no rows")
				}
			}
		})
	}
}
