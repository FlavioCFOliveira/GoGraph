package cypher

// whole_walk_4118_test.go: an analysis finds what it looks for whatever expression stands around
// it (rmp #4118). Each analysis had a walk of its own that left kinds of expression out, and a
// wrong statement was accepted, or a right one planned wrongly, without an error.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/astkinds"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// around holds expressions with the place # for another one, over a variable n that holds a
// node. [TestAroundIsWhole] checks that they cover every field of every kind.
var around = struct {
	row     []string // # is evaluated once for the row, or for the group
	element []string // # is evaluated for an element of a list, for a match of a pattern, or in a subquery
}{
	row: []string{
		"#", "(#).k", "{k: #}.k", "(#):A", "toString(#)", "coalesce(null, #)", "(#) + 1", "1 + (#)", "(#) IS NULL",
		"CASE (#) WHEN 1 THEN 2 ELSE 3 END", "CASE WHEN (#) = 1 THEN 2 ELSE 3 END", "CASE WHEN true THEN # END",
		"CASE WHEN false THEN 1 ELSE # END", "[1, #]", "{k: #}", "n {.v, k: #}", "[#][0]", "[1, 2, 3][#]",
		"[#, 1][0..1]", "[1, 2, 3][#..]", "[1, 2, 3][..#]", "[y IN [#] | y]", "any(y IN [#] WHERE y = 1)",
		"reduce(s = #, y IN [1] | s)", "reduce(s = 0, y IN [#] | y)", "[null, null, n][#]:A", "[y IN [n {.v, k: #}] | y.k]",
	},
	element: []string{
		"[y IN [1, 2] WHERE (#) = 1]", "[y IN [1, 2] | #]", "any(y IN [1, 2] WHERE (#) = 1)", "reduce(s = 0, y IN [1] | #)",
		"[(:P {v: #})-->() | 1]", "[(:P)-->() WHERE (#) = 1 | 1]", "[(:P)-->() | #]", "[y IN [1] WHERE (:P)-->({v: #})]",
		"EXISTS { (:P {v: #})-->() }", "EXISTS { (:P)-->() WHERE (#) = 1 }", "EXISTS { MATCH (:P) WHERE (#) = 1 RETURN 1 }",
		"COUNT { (:P {v: #})-->() }", "COUNT { (:P)-->() WHERE (#) = 1 }", "COUNT { MATCH (:P) WHERE (#) = 1 RETURN 1 }",
		"COLLECT { MATCH (:P) WHERE (#) = 1 RETURN 1 }",
	},
}

func parseExpr(t *testing.T, text string) ast.Expression {
	t.Helper()
	q, err := parser.Parse("RETURN " + text + " AS x")
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return q.(*ast.SingleQuery).Return.Projection.Items[0].Expr
}

// TestAroundIsWhole: around has an expression for every field of every kind of expression.
func TestAroundIsWhole(t *testing.T) {
	testfw.Begin(t)
	kinds, err := astkinds.Expressions("ast")
	if err != nil || len(kinds) < 27 {
		t.Fatalf("%d kinds, %v", len(kinds), err)
	}
	missing := map[string]bool{}
	for kind, fields := range kinds {
		for _, f := range fields {
			missing[kind+"."+f] = true
		}
	}
	// The grammar admits a variable alone before the brace of a map projection.
	delete(missing, "MapProjection.Subject")

	holds := func(v any) bool {
		if n, ok := v.(ast.Node); ok {
			for m := range ast.Walk(n) {
				if x, ok := m.(*ast.Variable); ok && x.Name == "probe" {
					return true
				}
			}
			return false
		}
		return false
	}
	for _, text := range slices.Concat(around.row, around.element) {
		for n := range ast.Walk(parseExpr(t, strings.ReplaceAll(text, "#", "probe"))) {
			if _, ok := n.(ast.Expression); !ok {
				continue
			}
			s := reflect.ValueOf(n).Elem()
			for i := range s.NumField() {
				name := s.Type().Name() + "." + s.Type().Field(i).Name
				f := s.Field(i)
				if f.Kind() != reflect.Slice {
					if pp, ok := n.(*ast.PathPattern); ok && s.Type().Field(i).Name == "Head" && holds(pp) ||
						(f.Kind() == reflect.Interface || f.Kind() == reflect.Pointer) && !f.IsNil() && holds(f.Interface()) {
						delete(missing, name)
					}
					continue
				}
				for j := range f.Len() {
					el := f.Index(j)
					if holds(el.Interface()) {
						delete(missing, name)
					}
					if el.Kind() == reflect.Pointer && el.Elem().Kind() == reflect.Struct {
						for k := range el.Elem().NumField() {
							if sub := el.Elem().Field(k); sub.Kind() == reflect.Interface && holds(sub.Interface()) {
								delete(missing, name+"."+el.Elem().Type().Field(k).Name)
							}
						}
					}
				}
			}
		}
	}
	if len(missing) != 0 {
		t.Errorf("no expression of this test holds something in %v", slices.Sorted(maps.Keys(missing)))
	}
}

// answerOf returns the rows of stmt, or its error.
func answerOf(t *testing.T, e *Engine, stmt string) (rows []string, err error) {
	t.Helper()
	res, err := e.Run(t.Context(), stmt, nil)
	if err != nil {
		return nil, err
	}
	for res.Next() {
		row := ""
		for i := range res.Columns() {
			row += res.ValueAt(i).String() + "|"
		}
		rows = append(rows, row)
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		return nil, err
	}
	return rows, nil
}

// sameAnswer checks that stmt gives the answer of staged, which computes the probe in a clause
// of its own, so that nothing stands around it.
func sameAnswer(t *testing.T, e, plain *Engine, stmt, staged string) (rows int) {
	t.Helper()
	want, wantErr := answerOf(t, plain, staged)
	got, err := answerOf(t, e, stmt)
	msg := func(err error) string {
		var ee *expr.EvalError
		if errors.As(err, &ee) {
			return ee.Msg
		}
		return fmt.Sprint(err)
	}
	if msg(err) != msg(wantErr) || !slices.Equal(got, want) {
		t.Errorf("%s\n gives  %v, %v\n%s\n gives  %v, %v", stmt, got, err, staged, want, wantErr)
	}
	return len(got)
}

func TestAnalysesSeeThroughEveryExpression(t *testing.T) {
	testfw.Begin(t).Parallel()
	g := lpgtest.StringFloat64(t)
	plain := NewEngineWithOptions(g, EngineOptions{DisableParallelScan: true, DisableHashJoin: true})
	e := NewEngineWithOptions(g, EngineOptions{ParallelScanThreshold: 1})
	for _, stmt := range []string{
		"UNWIND range(1, 70) AS i CREATE (:B {v: i})<-[:R]-(:A {v: i})-[:R]->(:C {v: i})", // the hash join wants 64 nodes
		"UNWIND range(1, 3) AS i CREATE (:S {v: i})",
		"CREATE (:P {v: 1})-[:Q]->(:P2 {v: 2})",
	} {
		if err := drainAll(plain.RunInTx(context.Background(), stmt, nil)); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(stmt string, reasons ...string) {
		t.Helper()
		rows, err := answerOf(t, e, stmt)
		if err == nil || !slices.ContainsFunc(reasons, func(r string) bool { return strings.Contains(err.Error(), r) }) {
			t.Errorf("%s\n gives %v, %v; want one of %v", stmt, rows[:min(len(rows), 4)], err, reasons)
		}
	}
	answers := 0
	for _, text := range slices.Concat(around.row, around.element) {
		inRow := slices.Contains(around.row, text)
		in := func(probe string) string { return strings.ReplaceAll(text, "#", probe) }

		// A name that is not defined, and a parameter that is not given.
		refused("MATCH (n:A) RETURN "+in("zz")+" AS x", "UndefinedVariable")
		refused("MATCH (n:A) WHERE ["+in("zz")+"] <> [7] RETURN n.v AS x", "UndefinedVariable")
		refused("MATCH (n:A) RETURN "+in("$gone")+" AS x", "ParameterMissing")

		// A read of a pattern, in the row and in a filter, with workers.
		for _, read := range []string{"n.v", "COUNT { (n)-->() }", "head([(n)-->(q) | q.v])", "size(COLLECT { MATCH (n)-->(q) RETURN q })"} {
			answers += sameAnswer(t, e, plain, "MATCH (n:A) WHERE n.v < 3 RETURN n.v AS k, "+in(read)+" AS x ORDER BY k",
				"MATCH (n:A) WHERE n.v < 3 WITH n, "+read+" AS p RETURN n.v AS k, "+in("p")+" AS x ORDER BY k")
		}

		// An aggregate.
		if inRow {
			answers += sameAnswer(t, e, plain, "MATCH (n:A)-->(q) WHERE n.v < 3 RETURN n.v AS k, n, "+in("count(q)")+" AS x ORDER BY k",
				"MATCH (n:A)-->(q) WHERE n.v < 3 WITH n, count(q) AS p RETURN n.v AS k, n, "+in("p")+" AS x ORDER BY k")
			refused("MATCH (n:A)-->(q) RETURN n, "+in("count(q) + q.v")+" AS x", "AmbiguousAggregation")
		} else {
			refused("MATCH (n:A)-->(q) RETURN n, "+in("count(q)")+" AS x", "InvalidAggregation")
		}
		refused("MATCH (n:A)-->(q) WHERE ["+in("count(q)")+"] <> [7] RETURN n", "InvalidAggregation")
		// An aggregate within an aggregate, on either side of what stands between.
		refused("MATCH (n:A)-->(q) RETURN n, collect("+in("count(q)")+") AS x", "NestedAggregation", "InvalidAggregation")
		refused("MATCH (n:A)-->(q) RETURN n, "+in("collect(count(q))")+" AS x", "NestedAggregation", "InvalidAggregation")
		// rand() in an aggregate, and in what stands around it.
		refused("MATCH (n:A)-->(q) RETURN n, count("+in("rand()")+") AS x", "inside an aggregate function")
		if inRow {
			refused("MATCH (n:A)-->(q) RETURN n, "+in("count(rand())")+" AS x", "inside an aggregate function")
		}

		// A variable of the row where there is no row.
		refused("MATCH (n:A) RETURN n.v AS v LIMIT size(["+in("n.v")+"])", "InvalidArgumentType")
		refused("MATCH (n:A) RETURN n.v AS v SKIP size(["+in("v")+"])", "InvalidArgumentType")
		refused("MATCH (n:A) WITH n, 0.0 AS p RETURN n, percentileDisc(n.v, 0.0 * size(["+in("p")+"])) AS x", "NumberOutOfRange", "property access needs")
		if constant := in("1"); text != "(#).k" && !strings.ContainsAny(constant, "n:") || strings.HasPrefix(text, "{") {
			answers += sameAnswer(t, e, plain, "MATCH (n:A) RETURN n.v AS v ORDER BY v LIMIT size(["+in("1")+"])", "MATCH (n:A) RETURN n.v AS v ORDER BY v LIMIT 1")
		}

		// The two sides of a join.
		for _, read := range []string{"b.v", "COUNT { (b)<--() }"} {
			side := "size([" + strings.ReplaceAll(strings.NewReplacer("n {", "b {", "n]", "b]").Replace(text), "#", read) + "])"
			staged := "size([" + strings.ReplaceAll(strings.NewReplacer("n {", "b {", "n]", "b]").Replace(text), "#", "p") + "])"
			answers += sameAnswer(t, e, plain, "MATCH (a:S), (b:B) WHERE a.v + "+side+" = b.v + 1 RETURN count(*) AS x",
				"MATCH (a:S), (b:B) WITH a, b, "+read+" AS p WHERE a.v + "+staged+" = b.v + 1 RETURN count(*) AS x")
		}
	}
	if answers < 300 {
		t.Errorf("%d rows were compared; the statements that answer are too few", answers)
	}
}

// TestDecisionsAreSafeAroundEveryExpression asks the walks that decide on a plan directly: they
// give the safe answer whatever stands around what they look for.
func TestDecisionsAreSafeAroundEveryExpression(t *testing.T) {
	testfw.Begin(t)
	for _, text := range slices.Concat(around.row, around.element) {
		in := func(probe string) ast.Expression { return parseExpr(t, strings.ReplaceAll(text, "#", probe)) }
		reads := func(names map[string]struct{}, all bool) bool { _, ok := names["r"]; return ok || !all }
		random, read := in("rand()"), in("r")
		names := map[string]struct{}{}
		outer, inner := classifySide(read, map[string]struct{}{"r": {}}, nil)
		for what, safe := range map[string]bool{
			"ExprIsDeterministic":            !ir.ExprIsDeterministic(random),
			"exprHasNonScalar":               exprHasNonScalar(random),
			"elemExprOK rand":                !elemExprOK(random, func(string) bool { return true }),
			"pruneExprSafe rand":             !pruneExprSafe(random, ""),
			"ReadsRow":                       ir.ReadsRow(read),
			"exprVarRefs":                    reads(names, exprVarRefs(read, names)),
			"exprVars":                       reads(exprVars(read)),
			"exprMayRead":                    exprMayRead(read, "r", ""),
			"elemExprOK":                     !elemExprOK(read, func(name string) bool { return name != "r" }),
			"pruneExprSafe":                  !pruneExprSafe(read, "r"),
			"classifySide":                   outer || inner,
			"exprHasOrderSensitiveConstruct": exprHasOrderSensitiveConstruct(in("collect(r)")) || holdsGraphRead(read),
		} {
			if !safe {
				t.Errorf("%s: %s gives the unsafe answer", text, what)
			}
		}
		if use := nodeRefsUse(read); use != nil && use["r"] == nil {
			t.Errorf("%s: nodeRefsUse knows %v", text, slices.Collect(maps.Keys(use)))
		}
	}
}

// holdsGraphRead reports whether e holds a pattern or a subquery.
func holdsGraphRead(e ast.Expression) bool {
	for n := range ast.Walk(e) {
		if !ast.ReadsPartsOnly(n) {
			return true
		}
	}
	return false
}
