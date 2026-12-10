package cypher

// bound_expr_3348_bench_test.go — rmp #3348: the per-row cost of a boxed
// filter that reads its variables by name, against the same filter with its
// variable references bound to the plan's slots. BenchmarkQ055Shape3343
// (filter_row_bound_3343_bench_test.go) is the Q055 shape; this file holds the
// generic shape: a filter outside the typed grammar over six row variables.
//
// Layer: short (benchmarks run only under -bench).

import "testing"

// qBoxedFilter3348 filters every contract on a boolean combination of four of
// six row variables, which no typed or columnar route takes.
const qBoxedFilter3348 = `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)
WITH b, c, c.price AS p, c.f00 AS f, b.key AS k, c.signingDate AS d
WHERE (p > k OR f < 150) AND (d >= date('2012-03-01') OR p = 1) AND NOT (p = 3 AND k = 1)
RETURN count(*)`

func BenchmarkBoxedFilter3348(b *testing.B) {
	e := NewEngine(wideBagGraph(b, 100, 200, 2))
	benchCount(b, e, qBoxedFilter3348)
}
