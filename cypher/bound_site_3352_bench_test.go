package cypher

// bound_site_3352_bench_test.go — rmp #3352: Q055's pairing with the two
// conjuncts of its burst filter that read a node-property bound, which the
// typed row path decides. The whole Q055 filter, OR included, is
// BenchmarkQ055Shape3343.
//
// BenchmarkBoundExprSite3352 isolates the per-row cost of reaching a site's
// bound expression.
//
// Layer: short (benchmarks run only under -bench).

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
)

// q055Bound3352 is Q055's pairing filtered on its node-property bounds alone.
const q055Bound3352 = `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract)
WITH b, collect(c) AS cs
UNWIND cs AS c1
UNWIND cs AS c2
WITH b, c1, c2
WHERE c2.signingDate > c1.signingDate
  AND c2.signingDate <= c1.signingDate + duration({days: 30})
RETURN count(*)`

func BenchmarkQ055Bound3352(b *testing.B) {
	e := NewEngine(wideBagGraph(b, 100, 30, 22))
	benchCount(b, e, q055Bound3352)
}

// BenchmarkBoundExprSite3352 is the per-row cost of evaluating Q055's burst
// filter over scalar columns through one row plan, its expression in the
// first or the last of the program's bound-expression entries: the position a
// site finds it at when other sites sharing the program through the layout
// memo bound theirs first.
func BenchmarkBoundExprSite3352(b *testing.B) {
	e, err := parser.Parse("RETURN " + boundExprFilter + " AS out")
	if err != nil {
		b.Fatal(err)
	}
	filter := e.(*ast.SingleQuery).Return.Projection.Items[0].Expr
	for _, c := range []struct {
		name   string
		others int
	}{{"Entry1", 0}, {"Entry8", boundExprCap - 1}} {
		b.Run(c.name, func(b *testing.B) {
			plan := boundExprPlan(true, &buildOpts{})
			// The other sites are other plans sharing the program, as plans
			// of one cached statement share it through the layout memo.
			for i := range c.others {
				q, err := parser.Parse(fmt.Sprintf("RETURN a + %d AS out", i))
				if err != nil {
					b.Fatal(err)
				}
				other := boundExprPlan(true, &buildOpts{})
				other.prog.Store(plan.program())
				other.boundExpr(q.(*ast.SingleQuery).Return.Projection.Items[0].Expr)
			}
			rows := make([]exec.Row, 64)
			for r := range rows {
				rows[r] = boundExprRow(r)
			}
			b.ReportAllocs()
			r := 0
			for b.Loop() {
				if _, err := evalRowPooled(filter, rows[r&63], plan, nil, funcs.DefaultRegistry); err != nil {
					b.Fatal(err)
				}
				r++
			}
		})
	}
}
