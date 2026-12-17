package cypher

// constraint_notnull_commit_order_3619_test.go — rmp #3619: the two orders in
// which a transaction holding an eager null and a concurrent CREATE CONSTRAINT
// ... IS NOT NULL can meet, each forced deterministically by holding the
// engine's DDL serialiser (Engine.pagedDDL) so that the DDL cannot reach its
// creating commit until the test lets it.
//
// The DDL puts its constraint in force at its creating commit, waits for every
// transaction that began before, and validates the newest committed state
// (paged.Graph.CreateConstraint). So:
//
//   - a transaction that commits BEFORE the constraint is in force meets no
//     constraint and commits its null; the DDL's validation then refuses the
//     constraint, and nothing is registered — the graph never holds a
//     constraint over violating data;
//   - a transaction that commits AFTER the constraint is in force is refused at
//     its commit, and the DDL succeeds.
//
// TestCreateConstraint_NotNull_EagerNullIsRefusedAtItsCommit tests the second
// order; its wall-clock wait could, under load, let the first happen instead,
// which is the failure rmp #3619 recorded. These tests pin the first order's
// outcome and the synchronisation that now guarantees the second.
//
// Layer: short.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
)

// TestCreateConstraint_NotNull_CommitBeforeInForceRefusesDDL_3619 forces the
// first order: the transaction commits while the DDL is held before its
// creating commit. The commit must succeed (no constraint exists), the DDL must
// then be refused over the committed null, and nothing must be registered.
// This is the outcome rmp #3619 observed; it is correct, and it is what
// PostgreSQL (ALTER TABLE ... SET NOT NULL: AccessExclusiveLock, then a
// verification scan that fails with "contains null values") and Neo4j (label
// write lock, then verification) produce for the same order.
func TestCreateConstraint_NotNull_CommitBeforeInForceRefusesDDL_3619(t *testing.T) {
	t.Parallel()
	e := notNullEngine(t, notNullCompliantFixture())
	tx, err := e.BeginTx(context.Background())
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	sres, serr := tx.Exec(`CREATE (m:Person {tag: 'ghost'})`, nil)
	drainConstraintStmt(t, sres, serr)

	e.pagedDDL <- struct{}{} // the DDL cannot pass its serialiser
	ddl := straddleDDLStart(e, notNullDDL)
	cerr := tx.Commit()
	<-e.pagedDDL
	derr := straddleDDLVerdict(t, ddl)

	if cerr != nil {
		t.Errorf("the transaction committed before any constraint existed, yet was refused: %v", cerr)
	}
	if derr == nil {
		t.Error("CREATE CONSTRAINT ... IS NOT NULL SUCCEEDED over a committed :Person with no email")
	} else if !strings.Contains(derr.Error(), notNullViolationMsg) {
		t.Errorf("CREATE CONSTRAINT was refused, but not for the null: %v", derr)
	}
	if e.constraintReg.HasNotNull("Person", "email") {
		t.Error("the refused CREATE CONSTRAINT left a NOT NULL constraint registered on (Person).email")
	}
	if pagedGraphOf(e.g).Constraints().AnyChecked() {
		t.Error("the refused CREATE CONSTRAINT left a NOT NULL constraint in force in the store")
	}
	if n := commitStateCount(t, e, `MATCH (n:Person) WHERE n.email IS NULL RETURN count(n) AS c`); n != 1 {
		t.Errorf("%d committed :Person nodes carry no email, want 1 (the committed ghost)", n)
	}
}

// TestAwaitNotNullInForce_WaitsForTheCreatingCommit_3619 is the regression
// gate on the test synchronisation: with the DDL held before its creating
// commit, awaitNotNullInForce must not return, and once the DDL is released it
// must return with the constraint in force, so a commit that follows it is the
// second order. The wall-clock wait it replaced returned after
// straddleWaitProbe with nothing in force, which this test fails on.
func TestAwaitNotNullInForce_WaitsForTheCreatingCommit_3619(t *testing.T) {
	t.Parallel()
	e := notNullEngine(t, notNullCompliantFixture())
	tx, err := e.BeginTx(context.Background())
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	sres, serr := tx.Exec(`CREATE (m:Person {tag: 'ghost'})`, nil)
	drainConstraintStmt(t, sres, serr)

	type outcome struct {
		err     error
		inForce bool
	}
	e.pagedDDL <- struct{}{} // the DDL cannot pass its serialiser
	ddl := straddleDDLStart(e, notNullDDL)
	got := make(chan outcome, 1)
	go func() {
		err := awaitNotNullInForce(e, notNullDDL, ddl)
		got <- outcome{err, pagedGraphOf(e.g).Constraints().AnyChecked()}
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
	cerr := tx.Commit()
	if derr := straddleDDLVerdict(t, ddl); derr != nil {
		t.Errorf("CREATE CONSTRAINT ... IS NOT NULL over compliant committed data: %v", derr)
	}
	if !errors.Is(cerr, exec.ErrConstraintViolation) {
		t.Errorf("the commit after the constraint came into force returned %v, want a constraint violation", cerr)
	}
	if !e.constraintReg.HasNotNull("Person", "email") {
		t.Error("CREATE CONSTRAINT registered no NOT NULL constraint on (Person).email")
	}
}
