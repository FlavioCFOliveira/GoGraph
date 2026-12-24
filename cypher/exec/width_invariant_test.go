//go:build gograph_invariants

package exec

import (
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/widthseam"
)

// TestWidthInvariant pins that the check refuses a row wider or narrower than its plan
// node, and passes every other through an operator that keeps what it exposes.
func TestWidthInvariant(t *testing.T) {
	testfw.Begin(t)
	for width, want := range map[int]string{0: "emits rows of 1 columns", 1: "", 2: "emits rows of 1 columns"} {
		unwind, err := NewUnwind(NewSingleRowOperator(), func(Row) (expr.ListValue, error) {
			return expr.ListValue{expr.IntegerValue(1), expr.IntegerValue(2)}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		op, ok := widthseam.Check(unwind, width, "node", false).(Operator)
		if !ok {
			t.Fatal("the check returned no operator")
		}
		if _, isUnwind := UnwrapProfiled(op).(*Unwind); !isUnwind {
			t.Errorf("the checked operator hides a %T", UnwrapProfiled(op))
		}
		rows, err := Drain(t.Context(), op)
		if want == "" && (err != nil || len(rows) != 2) || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Errorf("width %d: %d rows, %v, want %q", width, len(rows), err, want)
		}
	}
}
