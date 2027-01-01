package cypher

// constraint_straddle_release_before_test.go — a transaction that releases a
// value before a UNIQUE constraint exists and takes it again while the
// constraint DDL waits for it commits when its final state is valid (rmp #2948).
// A value held by anything the transaction did not release never ends up
// duplicated under a live constraint. On the paged engine the DDL waits for
// every older transaction, so it runs on its own goroutine (DECISION 5787).
//
// Layer: short.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
)

const straddleUniqueDDL = "CREATE CONSTRAINT us FOR (n:L) REQUIRE n.s IS UNIQUE"

// TestConstraintStraddle_ReleaseBeforeReserveAfterCommits: T frees 'a' from
// node 1 before the constraint exists and puts it on a new node after; T alone
// holds 'a' at the end, so T commits and 'a' stays reserved for the new node.
// Before the fix the CREATE was refused at the statement, because no release
// mark was recorded before the constraint existed.
func TestConstraintStraddle_ReleaseBeforeReserveAfterCommits(t *testing.T) {
	releases := []struct{ name, q string }{
		{"label", `MATCH (n {id: 1}) REMOVE n:L`},
		{"value", `MATCH (n {id: 1}) SET n.s = 'x'`},
		{"property", `MATCH (n {id: 1}) REMOVE n.s`},
		{"life", `MATCH (n {id: 1}) DETACH DELETE n`},
	}
	reserves := []struct{ name, q string }{
		{"newNode", `CREATE (:L {id: 9, s: 'a'})`},
		{"node2", `MATCH (n {id: 2}) SET n:L, n.s = 'a'`},
	}
	for _, rel := range releases {
		for _, res := range reserves {
			t.Run(rel.name+"/"+res.name, func(t *testing.T) {
				straddleWirings(t, func(t *testing.T, walBacked bool) {
					eng, _, _ := straddleEngine(t, walBacked)
					if err := straddleRun(eng, `CREATE (:L {id: 1, s: 'a'}), ({id: 2, s: 'b'})`); err != nil {
						t.Fatal(err)
					}
					tx, err := eng.BeginTx(context.Background())
					if err != nil {
						t.Fatal(err)
					}
					straddleExec(t, tx, rel.q)
					ddl := straddleDDLWaits(t, eng, straddleUniqueDDL)
					if err := txExecErr(tx, res.q); err != nil {
						_ = tx.Rollback()
						t.Fatalf("%s after %s was refused although the transaction alone holds 'a': %v", res.q, rel.q, err)
					}
					if err := tx.Commit(); err != nil {
						t.Fatalf("commit refused although the final state is valid: %v", err)
					}
					if err := straddleDDLVerdict(t, ddl); err != nil {
						t.Fatalf("CREATE CONSTRAINT over a valid committed state: %v", err)
					}
					if n := straddleNodes(t, eng, "a"); n != 1 {
						t.Fatalf("%d :L nodes hold s = 'a', want 1", n)
					}
					if err := straddleRun(eng, `CREATE (:L {s: 'a'})`); !errors.Is(err, exec.ErrConstraintViolation) {
						t.Fatalf("a second node with s = 'a' returned %v, want ErrConstraintViolation", err)
					}
				})
			})
		}
	}
}

// TestConstraintStraddle_ReleaseBeforeStillRefusesOtherHolder: the deferral
// covers only a value the transaction itself released. T releases 'a' before
// the constraint exists, then takes 'b', which a committed node T never touched
// holds; in a second engine T releases 'a' and takes 'x', which a peer that
// began after the DDL also takes. Whatever the serial order, no two :L nodes
// may hold a value under a live UNIQUE constraint.
func TestConstraintStraddle_ReleaseBeforeStillRefusesOtherHolder(t *testing.T) {
	straddleWirings(t, func(t *testing.T, walBacked bool) {
		ctx := context.Background()
		eng, _, _ := straddleEngine(t, walBacked)
		if err := straddleRun(eng, `CREATE (:L {id: 1, s: 'a'}), (:L {id: 2, s: 'b'})`); err != nil {
			t.Fatal(err)
		}
		tx, err := eng.BeginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		straddleExec(t, tx, `MATCH (n {id: 1}) REMOVE n:L`)
		ddl := straddleDDLWaits(t, eng, straddleUniqueDDL)
		txErr := txExecErr(tx, `CREATE (:L {s: 'b'})`)
		if txErr == nil {
			txErr = tx.Commit()
		}
		if txErr != nil {
			_ = tx.Rollback()
		}
		portIStraddleSerial(t, eng, []error{txErr}, straddleDDLVerdict(t, ddl), "a", "b")

		eng2, _, _ := straddleEngine(t, walBacked)
		if err := straddleRun(eng2, `CREATE (:L {id: 1, s: 'a'})`); err != nil {
			t.Fatal(err)
		}
		tx2, err := eng2.BeginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		straddleExec(t, tx2, `MATCH (n {id: 1}) REMOVE n:L`)
		ddl2 := straddleDDLWaits(t, eng2, straddleUniqueDDL)
		peer, err := eng2.BeginTx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		peerErr := txExecErr(peer, `CREATE (:L {s: 'x'})`)
		tx2Err := txExecErr(tx2, `CREATE (:L {s: 'x'})`)
		if tx2Err == nil {
			tx2Err = tx2.Commit()
		}
		if tx2Err != nil {
			_ = tx2.Rollback()
		}
		if peerErr == nil {
			peerErr = peer.Commit()
		}
		if peerErr != nil {
			_ = peer.Rollback()
		}
		portIStraddleSerial(t, eng2, []error{tx2Err, peerErr}, straddleDDLVerdict(t, ddl2), "a", "x")
	})
}
