package expr_test

// slice_types_4138_test.go — a slice of a value that is no List, or with a bound that is no
// Integer, is an InvalidArgumentType TypeError; it was null (rmp #4138).

import (
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// values4138 returns a value of every kind but the graph views.
func values4138() []expr.Value {
	node := expr.NodeValue{ID: 1}
	return []expr.Value{
		expr.Null, expr.IntegerValue(1), expr.FloatValue(1), expr.StringValue("abc"), expr.BoolValue(true),
		expr.ListValue{expr.IntegerValue(7), expr.IntegerValue(8)}, expr.MapValue{"a": expr.IntegerValue(1)},
		node, expr.RelationshipValue{ID: 2, Type: "R", StartID: 1, EndID: 1}, expr.PathValue{Nodes: []expr.NodeValue{node}},
		expr.DateValue{}, expr.DateTimeValue{}, expr.LocalDateTimeValue{}, expr.TimeValue{}, expr.LocalTimeValue{},
		expr.DurationValue{}, expr.PointValue{},
	}
}

// bound4138 is the variable name or integer s as a bound, and none for "".
func bound4138(s string) ast.Expression {
	switch s {
	case "":
		return nil
	case "0":
		return intLit(0)
	case "1":
		return intLit(1)
	}
	return varExpr(s)
}

func TestSliceTypes4138(t *testing.T) {
	testfw.Begin(t).Parallel()
	list := expr.ListValue{expr.IntegerValue(7), expr.IntegerValue(8)}
	kinds := map[expr.Kind]bool{}
	for _, v := range values4138() {
		kinds[v.Kind()] = true
		row := expr.RowContextOf(map[string]expr.Value{"v": v, "l": list, "z": expr.Null})
		_, isList := v.(expr.ListValue)
		_, isInteger := v.(expr.IntegerValue)
		for _, c := range []struct {
			name      string
			src, from string
			to        string
			right     bool // v is of the type its place needs
			null      bool // another operand is null
		}{
			{"operand", "v", "", "", isList, false},
			{"operand with bounds", "v", "0", "1", isList, false},
			{"operand with a null bound", "v", "z", "", isList, true},
			{"lower bound", "l", "v", "", isInteger, false},
			{"lower bound of two", "l", "v", "1", isInteger, false},
			{"upper bound", "l", "", "v", isInteger, false},
			{"upper bound of two", "l", "0", "v", isInteger, false},
			{"bound of null", "z", "v", "v", isInteger, true},
			{"lower bound beside null", "l", "v", "z", isInteger, true},
			{"upper bound beside null", "l", "z", "v", isInteger, true},
		} {
			got, err := expr.Eval(sliceExpr(varExpr(c.src), bound4138(c.from), bound4138(c.to)), row, nil, nil)
			var typeErr *expr.EvalError
			switch {
			case c.null || expr.IsNull(v):
				if err != nil || !expr.IsNull(got) {
					t.Errorf("%s %s: %v, error %v, want null", c.name, v.Kind(), got, err)
				}
			case c.right:
				if _, ok := got.(expr.ListValue); err != nil || !ok {
					t.Errorf("%s %s: %v, error %v, want a list", c.name, v.Kind(), got, err)
				}
			case !errors.As(err, &typeErr) || !strings.HasPrefix(typeErr.Msg, "InvalidArgumentType: ") || !strings.Contains(typeErr.Msg, v.Kind().String()):
				t.Errorf("%s %s: %v, error %v, want an InvalidArgumentType that names the type", c.name, v.Kind(), got, err)
			}
		}
	}
	if len(kinds) != len(values4138()) {
		t.Errorf("%d kinds among %d values", len(kinds), len(values4138()))
	}
}
