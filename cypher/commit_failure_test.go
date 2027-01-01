package cypher

// commit_failure_test.go — rmp #2364: a serialization conflict outranks a NOT
// NULL violation recorded by the same commit.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// TestCommitFailure_ConflictOutranksNotNullEndToEnd drives one autocommit
// statement that both collides with a peer's uncommitted label removal — a
// conflict recorded by a primitive that cannot return it — and leaves a node
// violating a NOT NULL constraint. RunInTx must report the conflict: the doomed
// transaction's own view is a premise that will never commit (rmp #2354).
//
// The two controls prove each failure fires on its own in this setup, so the
// combined case is a real tie that precedence decides.
func TestCommitFailure_ConflictOutranksNotNullEndToEnd(t *testing.T) {
	t.Parallel()
	const (
		constraint = `CREATE CONSTRAINT acct_email_nn ON (n:Acct) ASSERT n.email IS NOT NULL`
		seed       = `CREATE (n:Acct:Extra {k:'n1', email:'x'})`
		remove     = `MATCH (n {k:'n1'}) REMOVE n:Extra`
		violate    = `CREATE (:Acct {k:'n2'})`
		both       = `MATCH (n {k:'n1'}) REMOVE n:Extra CREATE (:Acct {k:'n2'})`
	)
	ctx := context.Background()
	run := func(t *testing.T, peer bool, q string) error {
		t.Helper()
		eng := NewEngine(lpgtest.StringFloat64(t))
		for _, s := range []string{constraint, seed} {
			r, err := eng.RunInTx(ctx, s, nil)
			if err != nil {
				t.Fatalf("%s: %v", s, err)
			}
			_ = r.Close()
		}
		if peer {
			tx, err := eng.BeginTx(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback() })
			r, err := tx.Exec(remove, nil)
			if err != nil {
				t.Fatalf("peer REMOVE: %v", err)
			}
			for r.Next() {
			}
			if err := r.Err(); err != nil {
				t.Fatalf("peer REMOVE: %v", err)
			}
			_ = r.Close()
		}
		r, err := eng.RunInTx(ctx, q, nil)
		if r != nil {
			if err == nil {
				err = r.Err()
			}
			_ = r.Close()
		}
		return err
	}

	if err := run(t, false, violate); !errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("control: NOT NULL alone = %v, want ErrConstraintViolation", err)
	}
	if err := run(t, true, remove); !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("control: conflict alone = %v, want ErrSerializationConflict", err)
	}
	err := run(t, true, both)
	if !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("conflict and NOT NULL together = %v, want ErrSerializationConflict", err)
	}
	if errors.Is(err, exec.ErrConstraintViolation) {
		t.Fatalf("conflict and NOT NULL together reported the NOT NULL verdict too: %v", err)
	}
}
