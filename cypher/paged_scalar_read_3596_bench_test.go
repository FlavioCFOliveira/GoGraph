package cypher_test

// paged_scalar_read_3596_bench_test.go — the read paths of rmp #3596: a paged
// node-property read in the columnar filter and projection (int64, float64),
// the aggregation filler's Date read, and a statement-constant call evaluated
// per row. One op is one query over bench3596Rows nodes.
//
// Run with GOGRAPH_FSYNC_LATENCY=off and the RAM-drive -exec (CLAUDE.md).

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

const bench3596Rows = 2000

func BenchmarkPagedScalarRead_3596(b *testing.B) {
	g := lpgtest.StringFloat64(b)
	day := time.Date(2013, 5, 17, 0, 0, 0, 0, time.UTC)
	for i := 0; i < bench3596Rows; i++ {
		k := "n" + strconv.Itoa(i)
		if err := g.AddNode(k); err != nil {
			b.Fatal(err)
		}
		for _, p := range []struct {
			key string
			v   lpg.PropertyValue
		}{
			{"v", lpg.Int64Value(int64(1000 + i))},
			{"f", lpg.Float64Value(float64(i) + 0.5)},
			{"d", lpg.DateValue(day.AddDate(0, 0, i%500))},
		} {
			if err := g.SetNodeProperty(k, p.key, p.v); err != nil {
				b.Fatal(err)
			}
		}
	}
	eng := cypher.NewEngineWithOptions(g, cypher.EngineOptions{DisableParallelScan: true})
	params := map[string]expr.Value{"ref": expr.StringValue("2025-01-01")}
	for _, bc := range []struct{ name, query string }{
		{"int64", "MATCH (n) WHERE n.v >= 0 RETURN n.v AS x"},
		{"float64", "MATCH (n) WHERE n.f >= 0.0 RETURN n.f AS x"},
		{"date_min", "MATCH (n) RETURN min(n.d) AS a"},
		{"const_call", "MATCH (n) RETURN count(date($ref)) AS c"},
	} {
		b.Run(bc.name, func(b *testing.B) {
			bench3596Drain(b, eng, bc.query, params) // warm the plan cache and pools
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				bench3596Drain(b, eng, bc.query, params)
			}
		})
	}
}

// bench3596Drain runs query on eng and drains its result.
func bench3596Drain(b *testing.B, eng *cypher.Engine, query string, params map[string]expr.Value) {
	b.Helper()
	res, err := eng.Run(context.Background(), query, params)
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
