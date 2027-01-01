package txn

// A property-type constraint whose type text is over the token cap is refused
// at staging (rmp #2202).

import (
	"testing"
)

func TestCreatePropertyTypeConstraint_RejectsOverlongType(t *testing.T) {
	t.Parallel()
	tx := &Tx[string, float64]{}
	long := make([]byte, maxWALSchemaStringLen+1)
	if err := tx.CreatePropertyTypeConstraint("L", "p", "c", string(long)); err == nil {
		t.Fatal("an over-long type text was staged")
	}
}
