package cypher

// bound_expr_3348_test.go — row plans evaluate their expression with its
// variable references bound to the plan's slots (rmp #3348; rowbind.go
// bindProgram.boundExpr, cypher/expr bind.go).
//
//   - COUNTER: a plan's boxed filter, evaluated through evalRowPooled, performs
//     no RowLayout.Index call after its first row, on the gated and the ungated
//     route; the name-lookup control performs some on every row.
//   - FALLBACK: a statement with a fresh-entity reader evaluates by name, and so
//     does a program whose bound-expression entries are all taken.
//   - EQUIVALENCE: statements over OR/AND/NOT, CASE, comprehensions, reduce and
//     quantifiers rebinding a row name, nested maps and lists, NULL, temporal
//     arithmetic, parameters, EXISTS/COUNT subqueries, CALL arms and pattern
//     comprehensions with outer bindings, aggregation, ORDER BY, UNWIND and a
//     write return the same rows and errors as the same engine with binding
//     disabled (disableBoundExprForTest).
//
// Layer: short.

import (
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/exprseam"
)

// boundExprParse parses text as the single item of a RETURN clause.
func boundExprParse(t *testing.T, text string) ast.Expression {
	t.Helper()
	q, err := parser.Parse("RETURN " + text + " AS out")
	if err != nil {
		t.Fatalf("parse %q: %v", text, err)
	}
	sq, ok := q.(*ast.SingleQuery)
	if !ok || sq.Return == nil || len(sq.Return.Projection.Items) != 1 {
		t.Fatalf("parse %q: unexpected AST %T", text, q)
	}
	return sq.Return.Projection.Items[0].Expr
}

// boundExprFilter is Q055's burst filter over scalar columns a, b and x.
const boundExprFilter = "(b > a OR (b = a AND x > 0)) AND b <= a + 30"

// boundExprPlan returns a plan over the scalar columns a, b, x and y, gated or
// not, with bopts as its build options.
func boundExprPlan(gated bool, bopts *buildOpts) *rowBindPlan {
	schema := map[string]int{"a": 0, "b": 1, "x": 2, "y": 3}
	bopts.scalarCols = map[string]struct{}{"a": {}, "b": {}, "x": {}, "y": {}}
	var use map[string]*nodeScalarUse
	if gated {
		use = map[string]*nodeScalarUse{"a": nil, "b": nil, "x": nil}
	}
	return newRowBindPlan(newRowSchema(schema), bopts, nil, use)
}

// boundExprRow returns row r of the counter tests: the filter holds on some
// rows and not on others.
func boundExprRow(r int) exec.Row {
	return exec.Row{expr.IntegerValue(int64(r % 50)), expr.IntegerValue(int64((r * 7) % 60)), expr.IntegerValue(int64(r%3 - 1)), expr.IntegerValue(int64(r))}
}

// runBoundExprRows evaluates e through plan over rows rows and returns the
// verdicts and the number of RowLayout.Index calls made after the first row.
func runBoundExprRows(t *testing.T, plan *rowBindPlan, e ast.Expression, rows int) ([]string, int64) {
	t.Helper()
	var lookups atomic.Int64
	exprseam.SetIndexProbe(plan.rowLayout(), &lookups)
	out := make([]string, rows)
	for r := range rows {
		v, err := evalRowPooled(e, boundExprRow(r), plan, nil, funcs.DefaultRegistry)
		if err != nil {
			t.Fatalf("row %d: %v", r, err)
		}
		out[r] = v.String()
		if r == 0 {
			lookups.Store(0) // the first row binds
		}
	}
	return out, lookups.Load()
}

func TestBoundExpr_NoNameLookupPerRow(t *testing.T) {
	t.Parallel()
	const rows = 200
	e := boundExprParse(t, boundExprFilter)
	for _, gated := range []bool{true, false} {
		name := "ungated"
		if gated {
			name = "gated"
		}
		t.Run(name, func(t *testing.T) {
			got, n := runBoundExprRows(t, boundExprPlan(gated, &buildOpts{}), e, rows)
			if n != 0 {
				t.Errorf("bound filter made %d name lookups over rows 2..%d, want 0", n, rows)
			}
			want, nCtl := runBoundExprRows(t, boundExprPlan(gated, &buildOpts{boundExprDisabled: true}), e, rows)
			if nCtl == 0 {
				t.Fatal("the name-lookup control made no lookup: the probe is not counting")
			}
			if !slices.Equal(got, want) {
				t.Fatalf("verdicts differ from the name-lookup control:\n got %v\nwant %v", got, want)
			}
			if !slices.Contains(want, "true") || !slices.Contains(want, "false") {
				t.Fatalf("verdicts %v are all alike: the comparison is vacuous", want)
			}
		})
	}
}

// TestBoundExpr_FallbackWhenNotBindable covers the routes that keep the name
// lookup: a statement with a fresh-entity reader, and an expression arriving
// after a program's bound entries are all taken.
func TestBoundExpr_FallbackWhenNotBindable(t *testing.T) {
	t.Parallel()
	const rows = 40
	e := boundExprParse(t, boundExprFilter)
	want, _ := runBoundExprRows(t, boundExprPlan(true, &buildOpts{boundExprDisabled: true}), e, rows)

	t.Run("fresh-entity statement", func(t *testing.T) {
		bopts := &buildOpts{fresh: &freshReader{written: &writtenEntities{}}}
		plan := boundExprPlan(true, bopts)
		if plan.boundExpr(e) != e {
			t.Fatal("a fresh-entity statement bound its expression")
		}
		got, n := runBoundExprRows(t, plan, e, rows)
		if n == 0 {
			t.Error("a fresh-entity statement read its variables without a name lookup")
		}
		if !slices.Equal(got, want) {
			t.Fatalf("verdicts %v, want %v", got, want)
		}
	})

	t.Run("entries exhausted", func(t *testing.T) {
		plan := boundExprPlan(true, &buildOpts{})
		others := make([]ast.Expression, boundExprCap)
		for i := range others {
			others[i] = boundExprParse(t, "a + "+strings.Repeat("1", i+1))
			if plan.boundExpr(others[i]) == others[i] {
				t.Fatalf("expression %d of %d was not bound", i+1, boundExprCap)
			}
		}
		if plan.boundExpr(e) != e {
			t.Fatal("an expression past the bound was bound")
		}
		for i, o := range others {
			if b1, b2 := plan.boundExpr(o), plan.boundExpr(o); b1 != b2 || b1 == o {
				t.Fatalf("expression %d: the stored bound form is not returned on reuse", i)
			}
		}
		got, n := runBoundExprRows(t, plan, e, rows)
		if n == 0 {
			t.Error("an unbound expression read its variables without a name lookup")
		}
		if !slices.Equal(got, want) {
			t.Fatalf("verdicts %v, want %v", got, want)
		}
	})
}

// TestBoundExpr_ConcurrentBindingStoresOne binds one expression on one plan
// from several goroutines at once: every caller gets the one stored form.
// Meaningful under -race.
func TestBoundExpr_ConcurrentBindingStoresOne(t *testing.T) {
	t.Parallel()
	plan := boundExprPlan(true, &buildOpts{})
	e := boundExprParse(t, boundExprFilter)
	const workers = 8
	got := make([]ast.Expression, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Go(func() { got[i] = plan.boundExpr(e) })
	}
	wg.Wait()
	for i := range got {
		if got[i] == e || got[i] != got[0] {
			t.Fatalf("worker %d got %p, worker 0 got %p (source %p)", i, got[i], got[0], e)
		}
	}
	if plan.boundExpr(e) != got[0] {
		t.Fatal("a later call did not return the stored form")
	}
}

// boundExprEquivalence lists statements whose evaluation reads row variables
// through every expression shape rmp #3348 names.
var boundExprEquivalence = []struct{ kind, q string }{
	{"Q055 burst filter", q055Shape3343},
	{"Q055 burst rows", `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract) WITH b, collect(c) AS cs UNWIND cs AS c1 UNWIND cs AS c2 WITH b, c1, c2
WHERE (c2.signingDate > c1.signingDate OR (c2.signingDate = c1.signingDate AND c2.f00 > c1.f00)) AND c2.signingDate <= c1.signingDate + duration({days: 30})
RETURN b.key, c1.price, c2.price`},
	{"OR/AND/NOT", `MATCH (c:Contract) WHERE NOT (c.price > 5 OR c.f00 IS NULL) AND (c.signingDate >= date('2012-03-01') OR c.price = 1) RETURN c.price, c.f00`},
	{"CASE", `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract) RETURN b.key, CASE WHEN c.price > 4 THEN c.f00 WHEN c.price IS NULL THEN -1 ELSE b.key END AS v, CASE c.price WHEN 2 THEN 'two' ELSE c.f01 END AS w`},
	{"comprehension shadowing", `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract) WITH b, collect(c) AS cs RETURN b.key, [c IN cs WHERE c.price > b.key | c.price] AS ps, any(b IN cs WHERE b.price = 3) AS a, [x IN cs | [b IN [1, 2] | b + x.price]] AS n`},
	{"reduce shadowing", `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract) WITH b, collect(c) AS cs RETURN b.key, reduce(b = 0, c IN cs | b + c.price) AS s, reduce(acc = b.key, x IN cs | acc + x.f00) AS t`},
	{"nested maps and lists", `MATCH (c:Contract)-[:AWARDED_BY]->(b) RETURN {k: b.key, l: [c.price, {d: c.signingDate, n: null}], m: c {.price, k: b.key}} AS m, [[c.price], [b.key, [c.f00]]][1][1][0] AS x`},
	{"null", `MATCH (b:Entity) OPTIONAL MATCH (b)<-[:AWARDED_BY]-(c:Contract) WHERE c.price > 100 RETURN b.key, c.price IS NULL OR c.price > 0 AS x, coalesce(c.price, b.key) AS y, c.price = null AS z`},
	{"temporal", `MATCH (c:Contract) WHERE c.signingDate + duration({days: 30}) > date('2013-01-01') OR c.signingDate.month = 2 RETURN c.signingDate, duration.between(date('2012-01-01'), c.signingDate).days AS d`},
	{"parameters", `MATCH (c:Contract) WHERE c.price > $lo OR c.f00 IN $set RETURN c.price + $lo AS p, c.f00`},
	{"EXISTS outer binding", `MATCH (b:Entity) WHERE EXISTS { MATCH (b)<-[:AWARDED_BY]-(c:Contract) WHERE c.price > b.key + 3 } OR b.key = 0 RETURN b.key`},
	{"COUNT outer binding", `MATCH (b:Entity) RETURN b.key, COUNT { (b)<-[:AWARDED_BY]-(c:Contract) WHERE c.price > b.key } AS n`},
	{"CALL arm outer binding", `MATCH (b:Entity) CALL { WITH b MATCH (b)<-[:AWARDED_BY]-(c:Contract) WHERE c.price > b.key OR c.f00 IS NULL RETURN count(c) AS n } RETURN b.key, n`},
	{"pattern comprehension", `MATCH (b:Entity) RETURN b.key, [(b)<-[:AWARDED_BY]-(c:Contract) WHERE c.price > b.key | c.price + b.key] AS ps`},
	{"aggregation", `MATCH (b:Entity)<-[:AWARDED_BY]-(c:Contract) RETURN b.key, sum(CASE WHEN c.price > 3 OR b.key = 1 THEN c.price ELSE 0 END) AS s, max(c.signingDate) AS m`},
	{"ORDER BY and UNWIND", `MATCH (c:Contract) WITH c, [c.price, c.f00] AS l UNWIND l + [c.price * 2] AS x RETURN x, c.price ORDER BY x DESC, c.price LIMIT 20`},
	{"WITH WHERE", `MATCH (c:Contract) WITH c.price AS p, c.f00 AS f WHERE p > 2 OR f < 3 RETURN p, f`},
	{"error", `MATCH (c:Contract) RETURN c.price + true`},
}

func TestBoundExpr_EngineEquivalence(t *testing.T) {
	t.Parallel()
	g := wideBagGraph(t, 6, 8, 2)
	bound, byName := NewEngine(g), NewEngine(g)
	byName.disableBoundExprForTest = true
	params := map[string]expr.Value{"lo": expr.IntegerValue(4), "set": expr.ListValue{expr.IntegerValue(101), expr.IntegerValue(302)}}
	for _, c := range boundExprEquivalence {
		want := lazyListRun(t, byName, c.q, params)
		got := lazyListRun(t, bound, c.q, params)
		slices.Sort(want)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s:\n got %v\nwant %v", c.kind, got, want)
		}
		if len(want) == 0 {
			t.Errorf("%s: no row: the comparison is vacuous", c.kind)
		}
	}
}

// TestBoundExpr_WriteEquivalence runs one write statement on two identical
// graphs, bound and by name: the fresh-entity route is taken, and the rows
// agree.
func TestBoundExpr_WriteEquivalence(t *testing.T) {
	t.Parallel()
	const q = `MATCH (c:Contract) WHERE c.price > 6 OR c.f00 = 102 SET c.flag = c.price + 1 RETURN c.price, c.flag`
	bound, byName := NewEngine(wideBagGraph(t, 3, 8, 2)), NewEngine(wideBagGraph(t, 3, 8, 2))
	byName.disableBoundExprForTest = true
	want := lazyListRun(t, byName, q, nil)
	got := lazyListRun(t, bound, q, nil)
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) || len(want) == 0 {
		t.Fatalf("got %v\nwant %v", got, want)
	}
}
