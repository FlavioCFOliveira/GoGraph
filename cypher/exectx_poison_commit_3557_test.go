package cypher_test

// exectx_poison_commit_3557_test.go — task 3557: Commit of a poisoned explicit
// transaction rolls it back and releases it, so a caller that only checks
// Commit's error leaks nothing; a later Rollback is a no-op returning nil.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// TestExplicitTx_CommitRollsBackPoisonedTx_3557 poisons a transaction with a
// statement the validator refuses, calls only Commit, and asserts that the
// storage transaction is gone (no writer registered), none of its writes
// survive, a later Rollback returns nil, a second Commit returns
// ErrTxFinished, and the store closes at once.
func TestExplicitTx_CommitRollsBackPoisonedTx_3557(t *testing.T) {
	t.Parallel()
	o, eng, closeStore := openPanicStore(t, nil)
	g := o.Graph()
	ctx := context.Background()

	tx, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	execPanicTx(t, tx, "CREATE (:Good {v: 1})")
	g.SetValidator(&failAlwaysRejector{key: "poison"})
	res, execErr := tx.Exec("CREATE (:Bad {poison: 'x'})", nil)
	if execErr == nil {
		execErr = drainExec(t, res)
	}
	g.SetValidator(nil)
	if execErr == nil {
		t.Fatal("the refused statement succeeded: the transaction is not poisoned")
	}

	if err := tx.Commit(); !errors.Is(err, cypher.ErrTxPoisoned) {
		t.Fatalf("Commit of a poisoned transaction = %v, want ErrTxPoisoned", err)
	}
	// No Rollback yet: Commit alone must have ended the storage transaction.
	assertNoWriterRemains(t, o, "after Commit of a poisoned transaction")
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback after a poisoned Commit = %v, want nil (a no-op)", err)
	}
	if err := tx.Commit(); !errors.Is(err, cypher.ErrTxFinished) {
		t.Fatalf("second Commit = %v, want ErrTxFinished", err)
	}
	res, err = eng.Run(ctx, "MATCH (n:Good) RETURN count(n) AS c", nil)
	if err != nil {
		t.Fatal(err)
	}
	var got any
	for res.Next() {
		got = res.Record()["c"]
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		t.Fatal(err)
	}
	if c, ok := got.(expr.IntegerValue); !ok || c != 0 {
		t.Fatalf("count of :Good = %v, want 0: a poisoned transaction's write survived", got)
	}
	assertCloseCompletes(t, closeStore)
}
