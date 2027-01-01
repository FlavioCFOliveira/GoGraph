package exec

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestBindingListKeepsItsLength_4000: an element without a Cypher value reads as null
// in the properties of a deleted relationship, as everywhere else; it was left out.
func TestBindingListKeepsItsLength_4000(t *testing.T) {
	testfw.Begin(t)
	got := exprMapFromLPGProps(map[string]lpg.PropertyValue{
		"l": lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(1), lpg.BytesValue([]byte("x")), lpg.Int64Value(2)}),
	})
	l, ok := got["l"].(expr.ListValue)
	if !ok || len(l) != 3 || l[0] != expr.IntegerValue(1) || !expr.IsNull(l[1]) || l[2] != expr.IntegerValue(2) {
		t.Fatalf("the list reads as %v", got["l"])
	}
}
