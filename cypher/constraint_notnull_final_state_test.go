package cypher_test

// constraint_notnull_final_state_test.go — sprint 382, task 3532 (TEST 5835,
// lane E item 2).
//
// A NOT NULL constraint holds on the transaction's final state, checked at
// commit (cypher/constraint_check.go; Neo4j applies its property-existence
// enforcer as a decorator of the commit-time transaction-state visitor,
// KernelTransactionImplementation.enforceConstraints). The paged write surface
// refused a property removal at the clause that wrote it, so a later clause or
// statement of the same transaction could not make the final state valid.

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// TestNotNull_FinalStateDecides: removing the property and then restoring it,
// or removing the constrained label, within one transaction is accepted; a
// removal the transaction leaves in place is still refused atomically.
func TestNotNull_FinalStateDecides(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		write  string
		reject bool
		email  any // n.email after the write (nil: absent)
	}{
		{"set null then set again", `MATCH (n:Acct {id:1}) SET n.email = null SET n.email = 'b@x'`, false, "b@x"},
		{"remove then set again", `MATCH (n:Acct {id:1}) REMOVE n.email SET n.email = 'c@x'`, false, "c@x"},
		{"remove prop then label", `MATCH (n:Acct {id:1}) REMOVE n.email REMOVE n:Acct`, false, nil},
		{"set null then remove label", `MATCH (n:Acct {id:1}) SET n.email = null REMOVE n:Acct`, false, nil},
		{"remove prop and keep label", `MATCH (n:Acct {id:1}) REMOVE n.email SET n.id = 2`, true, "a@x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, ctx := newExistenceEngine(t)
			if err := drainWrite(eng.RunInTx(ctx, `CREATE (n:Acct:Tmp {id:1, email:'a@x'})`, nil)); err != nil {
				t.Fatalf("seed: %v", err)
			}
			err := drainWrite(eng.RunInTx(ctx, tc.write, nil))
			switch {
			case tc.reject && !errors.Is(err, exec.ErrConstraintViolation):
				t.Fatalf("want ErrConstraintViolation, got %v", err)
			case !tc.reject && err != nil:
				t.Fatalf("final state satisfies the constraint, wrongly rejected: %v", err)
			}
			res, err := eng.Run(ctx, `MATCH (n:Tmp) RETURN n.email AS e`, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Close() }()
			if !res.Next() {
				t.Fatal("node missing")
			}
			got := res.Record()["e"]
			if tc.email == nil {
				if v, isValue := got.(expr.Value); got != nil && (!isValue || !expr.IsNull(v)) {
					t.Fatalf("email = %v, want absent", got)
				}
			} else if valueText(got) != tc.email {
				t.Fatalf("email = %v, want %v", got, tc.email)
			}
		})
	}
}

// TestNotNull_ExplicitTx_RemovePropThenLabelAcrossStatements: the check is at
// commit, so two statements of one explicit transaction that together leave
// the node outside the constraint commit.
func TestNotNull_ExplicitTx_RemovePropThenLabelAcrossStatements(t *testing.T) {
	t.Parallel()
	eng, ctx := newExistenceEngine(t)
	if err := drainWrite(eng.RunInTx(ctx, `CREATE (n:Acct:Tmp {id:1, email:'a@x'})`, nil)); err != nil {
		t.Fatalf("seed: %v", err)
	}
	tx, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`MATCH (n:Acct {id:1}) REMOVE n.email`, nil); err != nil {
		_ = tx.Rollback()
		t.Fatalf("statement 1 refused before commit: %v", err)
	}
	if _, err := tx.Exec(`MATCH (n:Acct {id:1}) REMOVE n:Acct`, nil); err != nil {
		_ = tx.Rollback()
		t.Fatalf("statement 2: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit of a valid final state rejected: %v", err)
	}
}
