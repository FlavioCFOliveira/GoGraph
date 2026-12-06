package cypher

// commit_failure_test.go — rmp #2364: the three mutually exclusive commit-time
// failures of a Result share one field, and their precedence is pinned here.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// TestCommitFailurePrecedence pins the order conflict, then NOT NULL, then WAL,
// whatever order the failures are recorded in, on both reporting surfaces:
// Result.Err and the error RunInTx returns.
func TestCommitFailurePrecedence(t *testing.T) {
	errConflict := errors.New("conflict")
	errNotNull := errors.New("not null")
	errWAL := errors.New("wal")
	byKind := map[commitFailureKind]error{
		commitFailConflict: errConflict,
		commitFailNotNull:  errNotNull,
		commitFailWAL:      errWAL,
	}
	for _, tc := range []struct {
		name  string
		order []commitFailureKind
		want  commitFailureKind
	}{
		{"conflict-notnull-wal", []commitFailureKind{commitFailConflict, commitFailNotNull, commitFailWAL}, commitFailConflict},
		{"wal-notnull-conflict", []commitFailureKind{commitFailWAL, commitFailNotNull, commitFailConflict}, commitFailConflict},
		{"notnull-conflict", []commitFailureKind{commitFailNotNull, commitFailConflict}, commitFailConflict},
		{"wal-notnull", []commitFailureKind{commitFailWAL, commitFailNotNull}, commitFailNotNull},
		{"notnull-wal", []commitFailureKind{commitFailNotNull, commitFailWAL}, commitFailNotNull},
		{"wal", []commitFailureKind{commitFailWAL}, commitFailWAL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var r Result
			for _, k := range tc.order {
				r.recordCommitFailure(k, byKind[k])
			}
			want := byKind[tc.want]
			if r.commitFail != tc.want {
				t.Fatalf("kind = %d, want %d", r.commitFail, tc.want)
			}
			if got := r.Err(); !errors.Is(got, want) {
				t.Fatalf("Err() = %v, want %v", got, want)
			}
			got := r.commitFailureError()
			if !errors.Is(got, want) {
				t.Fatalf("RunInTx error = %v, want one wrapping %v", got, want)
			}
			// Only a WAL failure is wrapped; the other two are returned as recorded.
			if wrapped := got.Error() != want.Error(); wrapped != (tc.want == commitFailWAL) {
				t.Fatalf("RunInTx error %q: wrapped=%v for kind %d", got, wrapped, tc.want)
			}
		})
	}
	var none Result
	if none.commitFailureError() != nil {
		t.Fatal("a Result with no recorded failure reports one")
	}
}

// TestCommitFailure_ConflictOutranksNotNullEndToEnd drives one autocommit
// statement that both collides with a peer's uncommitted label removal — a
// conflict recorded by a primitive that cannot return it — and leaves a node
// violating a NOT NULL constraint. RunInTx must report the conflict: the doomed
// transaction's own view is a premise that will never commit (rmp #2354).
//
// The two controls prove each failure fires on its own in this setup, so the
// combined case is a real tie that precedence decides.
func TestCommitFailure_ConflictOutranksNotNullEndToEnd(t *testing.T) {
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
		eng := NewEngine(lpg.New[string, float64](adjlist.Config{}))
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
