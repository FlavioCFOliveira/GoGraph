package cypher

// constraint_straddle_r5_test.go — the fifth ACID audit's probes of rmp #2936,
// ported as regression tests (R5-1). A straddler released a value judging from
// its snapshot, a peer that committed before the constraint existed had moved
// that value to a node the straddler never touched, and the straddler's write
// then took the value: the reservation inserted nothing, yet the commit
// validation treated it as the straddler's own — skipping the check, and
// releasing the value at commit when the write was given up.
//
// On the paged engine the constraint DDL waits for every older transaction, so
// each interleaving runs the DDL on its own goroutine, requires it to wait for
// the straddler, and asserts the serial outcome (rmp #3532, DECISION 5787).
//
// Layer: short.

import (
	"context"
	"testing"
)

// r5StaleSpend runs the R5-1 interleaving on the paged engine and returns the
// straddler's commit verdict and the constraint DDL's: node 1 holds 'v' when T
// begins; a peer moves 'v' from node 1 to a new node 3 before the constraint
// exists; the constraint DDL then starts on its own goroutine and must wait for
// T (the paged DDL waits for every older transaction, DECISION 5787); T, whose
// snapshot still shows node 1 with 'v', releases node 1 by release, runs each
// of writes and ends; the DDL is then joined.
func r5StaleSpend(t *testing.T, walBacked bool, release string, writes ...string) (*Engine, error, error) {
	t.Helper()
	ctx := context.Background()
	eng, _, _ := straddleEngine(t, walBacked)
	if err := straddleRun(eng, `CREATE (:L {id: 1, s: 'v'})`); err != nil {
		t.Fatal(err)
	}
	tx, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := straddleRun(eng, `MATCH (n:L {id: 1}) SET n.s = 'x' CREATE (:L {id: 3, s: 'v'})`); err != nil {
		t.Fatalf("peer: %v", err)
	}
	ddl := straddleDDLWaits(t, eng, r4Unique)
	var txErr error
	for _, q := range append([]string{release}, writes...) {
		if txErr = txExecErr(tx, q); txErr != nil {
			break
		}
	}
	if txErr == nil {
		txErr = tx.Commit()
	}
	if txErr != nil {
		_ = tx.Rollback()
	}
	return eng, txErr, straddleDDLVerdict(t, ddl)
}

// TestConstraintStraddle_R5A_StaleReleaseSpend is the auditor's probe 8: T
// creates a second node with 'v' while node 3 holds it. Whatever the serial
// order, no two :L nodes may hold 'v' under a live UNIQUE constraint. Before
// the fix T committed and two :L nodes held 'v', on both wirings.
func TestConstraintStraddle_R5A_StaleReleaseSpend(t *testing.T) {
	straddleWirings(t, func(t *testing.T, walBacked bool) {
		eng, txErr, ddlErr := r5StaleSpend(t, walBacked, `MATCH (n:L {id: 1}) REMOVE n:L`, `CREATE (:L {id: 2, s: 'v'})`)
		portIStraddleSerial(t, eng, []error{txErr}, ddlErr, "v", "x")
	})
}

// TestConstraintStraddle_R5A_StaleReleaseSpendDelete is probe 8's second shape,
// the release made by DELETE. The deletion collides with the peer's write to
// node 1; it guards the life side of the same interleaving.
func TestConstraintStraddle_R5A_StaleReleaseSpendDelete(t *testing.T) {
	straddleWirings(t, func(t *testing.T, walBacked bool) {
		eng, txErr, ddlErr := r5StaleSpend(t, walBacked, `MATCH (n:L {id: 1}) DELETE n`, `CREATE (:L {id: 2, s: 'v'})`)
		portIStraddleSerial(t, eng, []error{txErr}, ddlErr, "v", "x")
	})
}

// TestConstraintStraddle_R5B_StaleReserveThenGiveUp is the auditor's probe 10:
// T takes 'v' without inserting it and deletes that node again, so T holds no
// 'v' and may commit; its commit must not release 'v', which node 3 still holds.
// Before the fix the commit released it and a fresh CREATE of 'v' was
// accepted: two :L nodes with one UNIQUE value, on both wirings.
func TestConstraintStraddle_R5B_StaleReserveThenGiveUp(t *testing.T) {
	straddleWirings(t, func(t *testing.T, walBacked bool) {
		eng, txErr, ddlErr := r5StaleSpend(t, walBacked, `MATCH (n:L {id: 1}) REMOVE n:L`,
			`CREATE (:L {id: 2, s: 'v'})`, `MATCH (n:L {id: 2}) DELETE n`)
		// T's release writes node 1, which the peer wrote after T began, so the
		// paged engine may refuse T retryably (first updater wins); either way
		// the serial outcome must hold.
		portIStraddleSerial(t, eng, []error{txErr}, ddlErr, "v", "x")
	})
}
