package cypher

// zz_portIint_test.go — helpers shared by the internal test files ported to
// the paged engine in lane I of rmp #3532. Every identifier carries the portI
// prefix.

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// portIStraddleSerial asserts the serial outcome of a UNIQUE (:L).s constraint
// DDL that waited for older transactions (the paged DDL waits for every
// transaction that began before it): txErrs are the verdicts of those
// transactions, ddlErr the DDL's. A transaction may commit or be refused with a
// constraint violation or a serialization conflict; the DDL may succeed or be
// refused with a constraint violation. When it succeeded, every value in values
// is held by at most one :L node and is reserved exactly (straddleAssertUniqueExact);
// when it was refused, the committed state must hold a duplicate of one of
// values, the only reason to refuse it.
func portIStraddleSerial(t *testing.T, eng *Engine, txErrs []error, ddlErr error, values ...string) {
	t.Helper()
	for i, err := range txErrs {
		if err != nil && !errors.Is(err, exec.ErrConstraintViolation) && !errors.Is(err, mvcc.ErrSerializationConflict) {
			t.Errorf("transaction %d: %v, want nil, a constraint violation or a serialization conflict", i, err)
		}
	}
	if ddlErr == nil {
		straddleAssertUniqueExact(t, eng, values...)
		return
	}
	if !errors.Is(ddlErr, exec.ErrConstraintViolation) {
		t.Fatalf("CREATE CONSTRAINT: %v, want nil or a constraint violation", ddlErr)
	}
	for _, v := range values {
		if straddleNodes(t, eng, v) > 1 {
			return
		}
	}
	t.Fatalf("CREATE CONSTRAINT was refused (%v), yet no value of %v is duplicated", ddlErr, values)
}
