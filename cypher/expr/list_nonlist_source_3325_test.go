package expr_test

// list_nonlist_source_3325_test.go — rmp #3325: a list comprehension, a
// quantifier (all/any/none/single) or reduce over a non-null source that is not
// a List silently returned [], null or the initial accumulator. It must raise an
// InvalidArgumentType TypeError, as indexing a non-list does (TCK List1 [6]).
// A String, a Map, a Node, a Relationship and a Path are not Lists in
// openCypher. A null source keeps its null-in/null-out result (rmp #3324).
//
// Layer: short.

import (
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// iterationForms3325 returns every expression form that iterates src: the
// list comprehension, the four quantifiers, the reduce expression and the
// legacy reduce function-invocation shape.
func iterationForms3325(src ast.Expression) map[string]ast.Expression {
	lc := func() *ast.ListComprehension {
		return &ast.ListComprehension{Pos: pos, Variable: "x", Source: src, Projection: varExpr("x")}
	}
	quant := func(name string) ast.Expression {
		return &ast.FunctionInvocation{Pos: pos, Name: name, Args: []ast.Expression{
			&ast.ListComprehension{Pos: pos, Variable: "x", Source: src, Predicate: boolLit(true)},
		}}
	}
	return map[string]ast.Expression{
		"comprehension": lc(),
		"all":           quant("all"),
		"any":           quant("any"),
		"none":          quant("none"),
		"single":        quant("single"),
		"reduce": &ast.ReduceExpr{Pos: pos, AccVar: "s", Init: intLit(0), ElemVar: "x",
			Source: src, Projection: varExpr("s")},
		"reduce legacy": &ast.FunctionInvocation{Pos: pos, Name: "reduce", Args: []ast.Expression{
			varExpr("s"), lc(),
		}},
	}
}

func TestNonListIterationSource3325(t *testing.T) {
	t.Parallel()

	node := expr.NodeValue{ID: 1, Labels: []string{"A"}}
	rel := expr.RelationshipValue{ID: 2, Type: "R", StartID: 1, EndID: 3}
	nonLists := map[string]expr.Value{
		"Integer":      expr.IntegerValue(1),
		"Float":        expr.FloatValue(1.5),
		"String":       expr.StringValue("abc"),
		"Bool":         expr.BoolValue(true),
		"Map":          expr.MapValue{"a": expr.IntegerValue(1)},
		"Node":         node,
		"Relationship": rel,
		"Path": expr.PathValue{
			Nodes:         []expr.NodeValue{node, {ID: 3}},
			Relationships: []expr.RelationshipValue{rel},
		},
	}
	// s is bound for the legacy reduce shape, whose accumulator is a variable.
	row := expr.RowContextOf(map[string]expr.Value{"s": expr.IntegerValue(0)})

	for kind, v := range nonLists {
		params := map[string]expr.Value{"src": v}
		for form, e := range iterationForms3325(paramExpr("src")) {
			t.Run(form+"/"+kind, func(t *testing.T) {
				got, err := expr.Eval(e, row, params, noReg)
				if err == nil {
					t.Fatalf("%s over a %s source: got %v (%T), want an InvalidArgumentType error", form, kind, got, got)
				}
				var ee *expr.EvalError
				if !errors.As(err, &ee) {
					t.Fatalf("got %T (%v), want *expr.EvalError", err, err)
				}
				if !strings.HasPrefix(ee.Msg, "InvalidArgumentType:") || !strings.Contains(ee.Msg, "got "+kind) {
					t.Fatalf("message %q: want the InvalidArgumentType prefix and %q", ee.Msg, "got "+kind)
				}
			})
		}
	}

	// Unchanged: a null source is null (the legacy reduce shape returns its
	// accumulator), and a List source is iterated.
	nullWant := map[string]expr.Value{"reduce legacy": expr.IntegerValue(0)}
	for form, e := range iterationForms3325(paramExpr("src")) {
		t.Run(form+"/null", func(t *testing.T) {
			got, err := expr.Eval(e, row, map[string]expr.Value{"src": expr.Null}, noReg)
			if err != nil {
				t.Fatalf("null source: %v", err)
			}
			if want, ok := nullWant[form]; ok {
				if !expr.IsTruthy(got.Equal(want)) {
					t.Fatalf("null source: got %v, want %v", got, want)
				}
			} else if !expr.IsNull(got) {
				t.Fatalf("null source: got %v (%T), want null", got, got)
			}
		})
	}
	listWant := map[string]expr.Value{
		"comprehension": expr.ListValue{expr.IntegerValue(1), expr.IntegerValue(2)},
		"all":           expr.BoolValue(true),
		"any":           expr.BoolValue(true),
		"none":          expr.BoolValue(false),
		"single":        expr.BoolValue(false),
		"reduce":        expr.IntegerValue(0),
		"reduce legacy": expr.IntegerValue(2), // the legacy shape projects x: the last element
	}
	list := expr.ListValue{expr.IntegerValue(1), expr.IntegerValue(2)}
	for form, e := range iterationForms3325(paramExpr("src")) {
		t.Run(form+"/list", func(t *testing.T) {
			got, err := expr.Eval(e, row, map[string]expr.Value{"src": list}, noReg)
			if err != nil {
				t.Fatalf("list source: %v", err)
			}
			if !expr.IsTruthy(got.Equal(listWant[form])) {
				t.Fatalf("list source: got %v, want %v", got, listWant[form])
			}
		})
	}
}
