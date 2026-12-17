package cypher

// constraint_backfill_inforce_3621_test.go — rmp #3621 gate on the
// synchronisation of newConstraintEngineAfterRollback.
//
// The gates in constraint_backfill_snapshot_test.go roll back an eager
// mutation while CREATE CONSTRAINT ... IS UNIQUE waits for it. They used
// straddleDDLWaits, which only requires the DDL not to complete within
// straddleWaitProbe: under load the rollback could run before the DDL started,
// and the arm silently tested a different interleaving. They now roll back only
// once the UNIQUE constraint is in force (constraintDDLInForce), which is set at
// the DDL's creating commit, before it waits for older transactions.
//
// Layer: short.

import (
	"testing"
	"time"

	pagedindex "github.com/FlavioCFOliveira/GoGraph/store/index"
)

// TestAwaitUniqueInForce_WaitsForTheCreatingCommit_3621: with the DDL held
// before its creating commit (the engine's DDL serialiser is taken by the
// test), the wait must not return; once the DDL is released it must return
// with the UNIQUE constraint in force, while the older transaction still holds
// the DDL. The rollback then lets the DDL complete over the committed data.
// The wall-clock wait it replaced returned after straddleWaitProbe with
// nothing in force, which this test fails on.
func TestAwaitUniqueInForce_WaitsForTheCreatingCommit_3621(t *testing.T) {
	t.Parallel()
	e, tx := constraintDupEngine(t, map[string]string{"k1": "a", "k2": "b"},
		`MATCH (n:Person) WHERE n.tag = 'k1' SET n.name = 'b'`)
	anyUnique := (*pagedindex.Constraints).AnyUnique

	type outcome struct {
		err     error
		inForce bool
	}
	e.pagedDDL <- struct{}{} // the DDL cannot pass its serialiser
	ddl := straddleDDLStart(e, constraintSnapshotDDL)
	got := make(chan outcome, 1)
	go func() {
		err := awaitConstraintInForce(e, constraintSnapshotDDL, ddl, anyUnique)
		got <- outcome{err, pagedGraphOf(e.g).Constraints().AnyUnique()}
	}()
	// Three wait probes: the replaced wait returns after one.
	select {
	case o := <-got:
		<-e.pagedDDL
		_ = tx.Rollback()              // the arm has failed; release the DDL's wait
		_ = straddleDDLVerdict(t, ddl) // join the DDL goroutine
		t.Fatalf("the wait returned (err %v, constraint in force %v) while the DDL was held before "+
			"its creating commit", o.err, o.inForce)
	case <-time.After(3 * straddleWaitProbe):
	}
	<-e.pagedDDL

	var o outcome
	select {
	case o = <-got:
	case <-time.After(straddleDDLDeadline):
		t.Fatalf("the wait did not return within %v of the DDL's release", straddleDDLDeadline)
	}
	if o.err != nil || !o.inForce {
		t.Fatalf("the wait returned err %v with constraint in force %v, want nil and true", o.err, o.inForce)
	}
	select {
	case derr := <-ddl:
		t.Fatalf("CREATE CONSTRAINT completed (%v) while an older transaction was still open", derr)
	case <-time.After(straddleWaitProbe):
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if derr := straddleDDLVerdict(t, ddl); derr != nil {
		t.Fatalf("CREATE CONSTRAINT ... IS UNIQUE over distinct committed names: %v", derr)
	}
	if !e.constraintReg.HasUnique("Person", "name") {
		t.Error("CREATE CONSTRAINT registered no UNIQUE constraint on (Person).name")
	}
	if err := straddleRun(e, `MATCH (n:Person) WHERE n.tag = 'k1' SET n.name = 'b'`); err == nil {
		t.Error("a committed duplicate of \"b\" was accepted under the new UNIQUE constraint")
	}
}
