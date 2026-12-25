package cypher_test

// constraint_writeskew_test.go — regression tests for rmp #2353, an ACID
// CONSISTENCY defect: two transactions writing through DIFFERENT substores of the
// same node jointly commit a state that violates a declared NOT NULL constraint,
// though neither transaction violates it on its own snapshot.
//
// # The anomaly
//
//	CREATE CONSTRAINT acct_email_nn ON (n:Acct) ASSERT n.email IS NOT NULL
//	CREATE (n:Plain {k:'n1', email:'x'})   -- has the property, NOT the label
//	T1: REMOVE n.email    -- property substore
//	T2: SET n:Acct        -- label substore
//	T1: COMMIT -> nil
//	T2: COMMIT -> nil
//	final: 1 node carrying :Acct with NO email.
//
// Neither transaction is wrong on its own view, which is why both are admitted:
// T1 removed the property and sees no constrained label on the node, so it has
// nothing to check; T2 added the label and its snapshot predates T1's commit, so it
// still sees email='x'. The violation exists only in the MERGED state.
//
// On the in-memory engine conflict detection did not catch it either, because
// conflicts were per SUBSTORE (the paged engine's node-granular conflicts refuse
// the second writer instead; see TestConstraint_NotNullWriteSkewAcrossSubstores):
// node labels and node properties carry separate delta chains and separate head
// stamps (mvcc.StoreNodeLabels vs mvcc.StoreNodeProperties). Two transactions
// touching the same node through different substores never collide.
//
// This is the classic write-skew anomaly, which plain Snapshot Isolation permits by
// definition — two adjacent anti-dependencies. It is nevertheless a breach of this
// project's ACID CONSISTENCY mandate, which requires every committed transaction to
// leave the graph satisfying every declared invariant.
//
// The openCypher TCK does not cover concurrent transactions, so nothing here is —
// or is claimed as — TCK coverage.

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// notNullSetup is the fixture both directions of the skew start from: a constraint
// on :Acct.email, and a node that carries the property but not yet the label.
var notNullSetup = []string{
	`CREATE CONSTRAINT acct_email_nn ON (n:Acct) ASSERT n.email IS NOT NULL`,
	`CREATE (n:Plain {k:'n1', email:'x'})`,
}

const (
	dropProperty = `MATCH (n {k:'n1'}) REMOVE n.email`
	addLabel     = `MATCH (n:Plain {k:'n1'}) SET n:Acct`
)

// TestConstraint_NotNullViolationInOneTransactionIsRejected is the ORACLE CONTROL,
// and it must be read before any of the skew assertions mean anything: it proves the
// commit-time existence check can see this violation AT ALL.
//
// Without it, a skew test that observed "no violation committed" would be satisfied
// by a checker that never fires.
func TestConstraint_NotNullViolationInOneTransactionIsRejected(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		stmts []string
	}{
		{name: "drop property then add label", stmts: []string{dropProperty, addLabel}},
		{name: "add label then drop property", stmts: []string{addLabel, dropProperty}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, ctx := newLabelConflictEngine(t, notNullSetup...)

			tx, err := eng.BeginTx(ctx)
			if err != nil {
				t.Fatalf("BeginTx: %v", err)
			}
			for _, q := range tc.stmts {
				if err := execInTx(tx, q); err != nil {
					t.Fatalf("%s: the check belongs at COMMIT, not at the statement: %v", q, err)
				}
			}
			if err := tx.Commit(); err == nil {
				t.Fatal("ORACLE BROKEN: one transaction committed :Acct with no email; " +
					"every write-skew assertion in this file is worthless until this passes")
			}

			if got := countQ(t, ctx, eng,
				`MATCH (n:Acct) WHERE n.email IS NULL RETURN count(n) AS c`); got != 0 {
				t.Fatalf("%d node(s) committed carrying :Acct with no email", got)
			}
		})
	}
}

// TestConstraint_NotNullWriteSkewAcrossSubstores is the defect: the same violation,
// split across two transactions — one drops the property, the other adds the
// constrained label to the same node.
//
// On the paged engine a node record carries its labels and properties in one
// version and the node is the unit of conflict (D19, graph/lpg/paged/doc.go), so
// the skew is unreachable by construction: the transaction that writes the node
// SECOND meets the first one's uncommitted version and is refused (first updater
// wins), at its statement or at its commit. Both write orders are covered,
// because the anomaly is symmetric. The invariant is the one the in-memory
// engine's test pinned: the two transactions never both commit, one of them
// does, and the committed state satisfies the constraint (rmp #3532, lane E).
func TestConstraint_NotNullWriteSkewAcrossSubstores(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		firstWriter string // which transaction writes the node first
	}{
		{name: "property-remover writes first", firstWriter: "T1"},
		{name: "label-adder writes first", firstWriter: "T2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, eng, ctx := newLabelConflictGraph(t, notNullSetup...)
			before := portIPaged(t, g).WriteCounts()
			t1, t2 := beginTwo(t, ctx, eng)

			// T1 drops the property, T2 adds the label.
			first, firstQ, second, secondQ := t1, dropProperty, t2, addLabel
			if tc.firstWriter == "T2" {
				first, firstQ, second, secondQ = t2, addLabel, t1, dropProperty
			}
			if err := execInTx(first, firstQ); err != nil {
				t.Fatalf("first writer %q: %v", firstQ, err)
			}
			// The second writer meets the first one's uncommitted version of the
			// node: refused at the write, or at the latest at its commit.
			secondErr := execInTx(second, secondQ)
			if secondErr == nil {
				secondErr = second.Commit()
			} else {
				_ = second.Rollback()
			}
			firstErr := first.Commit()

			// EXACTLY ONE commits: never both (the skew), never neither (no
			// progress). The first writer holds the node, so it is the one.
			if firstErr != nil && secondErr != nil {
				t.Errorf("both transactions were refused; one of them must be able to make progress "+
					"(first=%v second=%v)", firstErr, secondErr)
			}
			if firstErr == nil && secondErr == nil {
				t.Errorf("WRITE SKEW: both transactions committed")
			}

			// THE COMMITTED STATE SATISFIES THE INVARIANT, asserted with Errorf so a
			// failure below cannot hide a corrupted graph.
			if got := countQ(t, ctx, eng,
				`MATCH (n:Acct) WHERE n.email IS NULL RETURN count(n) AS c`); got != 0 {
				t.Errorf("CONSISTENCY: %d node(s) committed carrying :Acct with no email", got)
			}

			// A real conflict, not a lucky interleaving: the counter must have moved.
			after := portIPaged(t, g).WriteCounts()
			if d := after.Conflicts - before.Conflicts; d != 1 {
				t.Errorf("doomed transactions counted: got %d, want 1", d)
			}

			// The refusal is the module's own write-write conflict, so a caller
			// retries through the path it already has; the first writer commits.
			if firstErr != nil {
				t.Errorf("the first writer was refused: %v", firstErr)
			}
			assertSerializationConflict(t, secondErr, "the second writer")
		})
	}
}

// TestConstraint_DisjointNodesUnderConstraintDoNotConflict is the control against
// the lazy fix: making constrained nodes conflict must not make EVERY write to a
// constrained label conflict.
//
// Two transactions doing the very same work on DIFFERENT nodes must both commit.
func TestConstraint_DisjointNodesUnderConstraintDoNotConflict(t *testing.T) {
	t.Parallel()
	eng, ctx := newLabelConflictEngine(t,
		`CREATE CONSTRAINT acct_email_nn ON (n:Acct) ASSERT n.email IS NOT NULL`,
		`CREATE (a:Plain {k:'a', email:'x'})`,
		`CREATE (b:Plain {k:'b', email:'y'})`)
	t1, t2 := beginTwo(t, ctx, eng)

	if err := execInTx(t1, `MATCH (n:Plain {k:'a'}) SET n:Acct`); err != nil {
		t.Fatalf("T1 on node a: %v", err)
	}
	if err := execInTx(t2, `MATCH (n:Plain {k:'b'}) SET n:Acct`); err != nil {
		t.Fatalf("T2 on node b: %v", err)
	}
	if err := t1.Commit(); err != nil {
		t.Fatalf("T1 commit (node a, email present): %v", err)
	}
	if err := t2.Commit(); err != nil {
		t.Fatalf("T2 commit (node b, email present) must not conflict with T1 on node a: %v", err)
	}
	if got := countQ(t, ctx, eng, `MATCH (n:Acct) RETURN count(n) AS c`); got != 2 {
		t.Fatalf("both disjoint transactions should have committed: :Acct count=%d, want 2", got)
	}
}

// TestLabelIndex_NotNullRefusalLeavesNoStaleCandidate is the CONTROL for the
// stale-label-index defect the write-skew fix uncovered. It is NOT the test that
// pins that defect — it passes with and without the fix, and it is here to record
// which shapes are clean, because that boundary was measured and is narrower than
// it first looked.
//
// # The defect, and where it is actually pinned
//
// A label scan returned a node that DOES NOT CARRY THE LABEL:
//
//	MATCH (n {k:'n1'}) RETURN labels(n)   -> ["Plain"]
//	MATCH (n:Acct) RETURN n.k             -> one ROW, k='n1'
//	MATCH (n {k:'n1'}) WHERE n:Acct       -> 0
//
// Not a bad count — an actual row. Graph.setNodeLabelInfo adds to the label bitmap
// IMMEDIATELY, but its undo's removal was DEFERRED, stamped with the aborting
// transaction's record, and then CANCELLED by withdrawAbortedIndexRemovals on the
// reasoning that "a removal the transaction never committed must not fire" — true
// for new work, false for the withdrawal of the transaction's own add.
// deferLabelIndexRemoval now declines to defer while the transaction is unwinding,
// the same exemption writeCtx.undoing already grants the conflict test.
//
// It is pinned by TestConstraint_NotNullWriteSkewAcrossSubstores above, whose
// CONSISTENCY assertion fails against a build carrying the constraint stamp but not
// the exemption. That was verified by reverting the exemption alone.
//
// # What this control records
//
// Only a transaction refused by the SERIALIZATION-CONFLICT backstop leaves the
// residue. Refusal by the commit-time NOT NULL check does not, and that was probed
// rather than assumed: autocommit and explicit transaction, each with and without a
// concurrent open reader, and with a peer committing on the same node and on an
// unrelated one — six shapes, all clean. This test keeps two of them honest, so a
// future change cannot quietly extend the defect to the NOT NULL path.
func TestLabelIndex_NotNullRefusalLeavesNoStaleCandidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		holder bool
	}{
		{name: "no concurrent reader", holder: false},
		{name: "a concurrent reader holds an older snapshot", holder: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, ctx := newLabelConflictEngine(t,
				`CREATE CONSTRAINT acct_email_nn ON (n:Acct) ASSERT n.email IS NOT NULL`,
				`CREATE (n:Plain {k:'n1'})`) // NO email: the label add is refused at commit

			if tc.holder {
				h, err := eng.BeginTx(ctx)
				if err != nil {
					t.Fatalf("BeginTx (holder): %v", err)
				}
				t.Cleanup(func() { _ = h.Rollback() })
			}

			// The statement succeeds; the commit-time check refuses the transaction,
			// so the eager add is undone inside the barrier.
			if _, err := eng.RunInTx(ctx, addLabel, nil); err == nil {
				t.Fatal("the NOT NULL check should have refused this commit")
			}

			// The label is gone from the store...
			if got := countQ(t, ctx, eng,
				`MATCH (n {k:'n1'}) WHERE n:Acct RETURN count(n) AS c`); got != 0 {
				t.Fatalf("per-row label predicate says the node carries :Acct: count=%d, want 0", got)
			}
			// ...so the label SCAN must not yield it either. Asserted on ROWS and not
			// only on a count: a count can be wrong on its own (rmp #2325/#2326), and a
			// row is the stronger statement — it proves the scan handed a caller a node
			// that does not match the pattern.
			r, err := eng.Run(ctx, `MATCH (n:Acct) RETURN n.k AS k`, nil)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			rows := 0
			for r.Next() {
				rows++
				t.Errorf("label scan yielded k=%v, a node whose labels do not include :Acct", r.Record()["k"])
			}
			if rerr := r.Err(); rerr != nil {
				t.Errorf("rows err: %v", rerr)
			}
			_ = r.Close()
			if got := countQ(t, ctx, eng, `MATCH (n:Acct) RETURN count(n) AS c`); got != 0 {
				t.Errorf("MATCH (n:Acct) count=%d, want 0 (rows seen: %d)", got, rows)
			}
		})
	}
}

// assertSerializationConflict asserts err is the module's write-write conflict. The
// store attribution is NOT pinned here: which substore reports the collision is an
// implementation choice, unlike rmp #2354 where the label store was the defect's
// location and therefore part of the assertion.
func assertSerializationConflict(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected a serialization conflict, got nil", what)
	}
	if !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("%s: expected mvcc.ErrSerializationConflict, got %v", what, err)
	}
}
