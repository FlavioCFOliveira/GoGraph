package cypher

// constraint_straddle_audit_test.go — the assertion helpers of the straddler
// audits of rmp #2936, shared by the constraint test files.
//
// The audit's tests (P1, P2, P4, P8 and the H1 interleaving family) were
// deleted (rmp #3532): each held a transaction open on the test goroutine while
// the same goroutine ran CREATE or DROP CONSTRAINT. The paged engine's
// constraint DDL waits until every transaction that began before it has ended
// (paged.Graph.awaitSnapshotsFrom), so that interleaving cannot occur and the
// tests deadlocked; the commit-time straddler validation they probed
// (ConstraintRegistry.ValidateStraddler) is no longer wired. The waiting
// contract is pinned by constraint_straddle_test.go.

import (
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
)

// straddleAssertUniqueExact asserts, for every candidate value, that at most one
// :L node carries it, that a second node with a held value is refused, and that
// a value no node holds is accepted — no duplicate and no phantom reservation.
func straddleAssertUniqueExact(t *testing.T, eng *Engine, values ...string) {
	t.Helper()
	for _, v := range values {
		n := straddleNodes(t, eng, v)
		if n > 1 {
			t.Errorf("s = %q: %d :L nodes under a live UNIQUE constraint", v, n)
			continue
		}
		err := straddleRun(eng, fmt.Sprintf(`CREATE (:L {s: '%s'})`, v))
		switch {
		case n == 1 && !errors.Is(err, exec.ErrConstraintViolation):
			t.Errorf("s = %q is held by a node, yet a second node with it returned %v", v, err)
		case n == 0 && err != nil:
			t.Errorf("s = %q is held by no node, yet a node with it was refused (%v): a phantom reservation", v, err)
		}
	}
}

// straddleAssertNoNull asserts that no :L node lacks s.
func straddleAssertNoNull(t *testing.T, eng *Engine) {
	t.Helper()
	if n := commitStateCount(t, eng, `MATCH (n:L) WHERE n.s IS NULL RETURN count(n) AS c`); n != 0 {
		t.Errorf("%d :L nodes lack s under a live NOT NULL constraint", n)
	}
}

// txExecErr runs q inside tx and returns its verdict.
func txExecErr(tx *ExplicitTx, q string) error {
	res, err := tx.ExecAny(q, nil)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	err = res.Err()
	_ = res.Close()
	return err
}
