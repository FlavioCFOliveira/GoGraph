package exec

// close_drops_rows_4212_test.go — an operator of a kept tree holds no row of its child once it is
// closed, also when a LIMIT above it stopped before the child had ended (rmp #4212).

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestCloseDropsTheRowOfTheChild_4212(t *testing.T) {
	testfw.Begin(t)
	child := func() Operator {
		return NewStaticRows([]Row{{expr.StringValue("a")}, {expr.StringValue("b")}})
	}
	unwind, err := NewUnwind(child(), func(Row) (expr.ListValue, error) { return expr.ListValue{expr.IntegerValue(1)}, nil })
	if err != nil {
		t.Fatal(err)
	}
	arg := NewArgument()
	optional := NewOptionalApply(child(), arg, arg, 1)
	for name, op := range map[string]struct {
		Operator
		pull *Row
	}{"Unwind": {unwind, &unwind.pull}, "OptionalApply": {optional, &optional.pull}} {
		if err := op.Init(t.Context()); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var row Row
		if ok, err := op.Next(&row); !ok || err != nil {
			t.Fatalf("%s: %v, %v", name, ok, err)
		}
		if *op.pull == nil {
			t.Fatalf("%s: no row of the child to drop: the test shows nothing", name)
		}
		if err := op.Close(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if *op.pull != nil {
			t.Errorf("%s: the closed operator holds the row %v of its child", name, *op.pull)
		}
	}
}
