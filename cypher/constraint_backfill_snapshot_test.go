package cypher

// constraint_backfill_snapshot_test.go — rmp #2792 gate: CREATE CONSTRAINT's two
// enforcement structures are both built from COMMITTED state, at one instant.
//
// # The defect these tests pin
//
// A UNIQUE constraint is enforced by TWO structures that have to agree:
//
//   - the VALUE-SET in [exec.ConstraintRegistry], which every write is checked
//     against, and
//   - the BACKING HASH INDEX "__uniq__<label>.<prop>", which a NodeByIndexSeek
//     reads.
//
// Before this fix each was populated by its own read of the LIVE graph — the
// value-set from [Engine.scanLabelProperty], the index from
// [Engine.backfillNodeHashIndex] — and the live graph carries an explicit
// transaction's EAGER, UNCOMMITTED mutations. [ExplicitTx.Rollback] then
// discarded that transaction's [exec.IndexBuffer] WITHOUT inverting it, correctly,
// since the buffer describes changes that were never fanned out to any index — so
// whatever the backfill had written stayed there permanently.
//
// This is rmp #2778's defect on the CREATE CONSTRAINT path, which that fix
// deliberately left on the live view. Measured on the pre-fix build, one
// goroutine, NO CONCURRENCY, after `SET n.name = 'seed-1-ghost'` on tag k7 was
// rolled back mid-backfill:
//
//	CONSTRAINT backing index: ['seed-1-ghost'] = 1 entries (want 0)
//	                          ['seed-7']       = 0 entries (want 1)
//	n.name = 'seed-1-ghost' -> rows=[k7]  plan=NodeByIndexSeek   <- FABRICATED ROW
//	n.name = 'seed-7'       -> rows=[]                            <- LOST ROW
//
// # And UNIQUE ENFORCEMENT was wrong in BOTH directions, which #2778's path is not
//
// The value-set was seeded from the same live read, so it was wrong at the same
// instant — and that is a Consistency breach rather than merely a wrong row.
// Measured on the pre-fix build, per mutation shape:
//
//	setProperty  write 'seed-1-ghost' (never committed) -> REFUSED   (want ACCEPTED)
//	createNode   write 'seed-1-ghost' (never committed) -> REFUSED   (want ACCEPTED)
//	setProperty  write 'seed-7' (a live duplicate)      -> ACCEPTED  (want REFUSED)
//	removeLabel  write 'seed-7' (a live duplicate)      -> ACCEPTED  (want REFUSED)
//	deleteNode   write 'seed-7' (a live duplicate)      -> ACCEPTED  (want REFUSED)
//
// After the duplicate was accepted, a label scan found TWO committed Person nodes
// named 'seed-7' under an ACTIVE UNIQUE constraint, while the backing index
// reported only the newer one. That is why this is not a one-line copy of #2778:
// the index content and the enforcement verdict are two separate observables and
// the fix has to move both, in the right direction.
//
// # How the two are made to answer at the same instant
//
// The backfill now runs through a read view bound to ONE snapshot, opened INSIDE
// the visibility barrier, and it RECORDS THE VALUES IT READS into a
// [uniqueValueSeed] that the value-set is then seeded from. So the two structures
// come not merely from the same instant but from the SAME READ of each node, and
// cannot disagree about a node even in principle. See [uniqueValueSeed] and
// [Engine.createConstraintLocked].
//
// The VALIDATION scan reads committed state as well since rmp #2946; an open
// transaction's eager duplicate is refused at its own commit instead — see
// TestCreateConstraint_UncommittedDuplicateIsRefusedAtItsCommit.
//
// # What the oracle is
//
// A label scan over the SAME predicate on a SECOND engine that carries no
// constraint and has run the SAME transaction and rollback. The assertion is set
// equality, so a fabricated row and a lost row are both caught and neither can
// mask the other. Where an enforcement verdict is asserted, the committed
// duplicate count is taken from a predicate-free projection (`MATCH (n:Person)
// RETURN n.name`), which no index can serve, so the count cannot be reported by
// the very structure under test.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	pagedindex "github.com/FlavioCFOliveira/GoGraph/store/index"
)

// constraintSnapshotDDL is the statement under test on every arm. The seed's
// names are distinct, so the constraint is valid over the committed data.
const constraintSnapshotDDL = `CREATE CONSTRAINT c_name FOR (n:Person) REQUIRE n.name IS UNIQUE`

// constraintSnapshotGhost is a value NO committed node holds. The rolled-back
// transaction writes it; a seek for it must return nothing and a committed write
// of it must be accepted.
const constraintSnapshotGhost = "seed-1-ghost"

// constraintSnapshotReal is the committed value of the node every mutation below
// targets (tag k7). It is the other half of the defect: the entry the backfill
// should have written and did not, and the value whose duplicate must be refused.
const constraintSnapshotReal = "seed-7"

// constraintSnapshotMutation is one shape of eager, uncommitted write the
// backfill and the value-set seed must not observe. The four shapes cover each
// thing the scan resolves — the property VALUE, node EXISTENCE in both
// directions, and the LABEL — and they are the same four rmp #2778 uses, so the
// two gates are comparable arm for arm.
//
// setProperty and createNode FABRICATE an entry; removeLabel and deleteNode LOSE
// one. Both directions are needed, which is why the query-level oracle is set
// equality rather than "no unexpected rows".
type constraintSnapshotMutation struct {
	name string
	stmt string
}

func constraintSnapshotMutations() []constraintSnapshotMutation {
	return []constraintSnapshotMutation{
		{"setProperty", `MATCH (n:Person) WHERE n.tag = 'k7' SET n.name = '` + constraintSnapshotGhost + `'`},
		{"createNode", `CREATE (m:Person {tag: 'ghostnode', name: '` + constraintSnapshotGhost + `'})`},
		{"removeLabel", `MATCH (n:Person) WHERE n.tag = 'k7' REMOVE n:Person`},
		{"deleteNode", `MATCH (n:Person) WHERE n.tag = 'k7' DETACH DELETE n`},
	}
}

// newConstraintEngineAfterRollback builds a seeded engine, opens an explicit
// transaction, runs stmt inside it, runs ddl while that transaction is still
// OPEN, and only then rolls the transaction back. An empty ddl builds the oracle:
// the same seed and the same rolled-back transaction with no constraint, so its
// answers come from a label scan.
//
// On the paged engine the DDL waits for the open transaction, so it runs on its
// own goroutine and completes after the rollback. The rollback runs only once
// the DDL has put its constraint in force (constraintDDLInForce), so the DDL is
// waiting while the eager mutation is in place on every run, however loaded the
// host (rmp #3621).
func newConstraintEngineAfterRollback(tb testing.TB, ddl, stmt string) *Engine {
	tb.Helper()
	e := NewEngine(constraintSnapshotSeed(tb))
	ctx := context.Background()

	tx, err := e.BeginTx(ctx)
	if err != nil {
		tb.Fatalf("BeginTx: %v", err)
	}
	sres, serr := tx.Exec(stmt, nil)
	drainConstraintStmt(tb, sres, serr)

	// The DDL starts while the transaction is still open. On the paged engine it
	// waits for that transaction, so it runs on its own goroutine and is joined
	// after the rollback. The seeded engine starts with no constraint, so the
	// first UNIQUE constraint in force is the one ddl creates.
	var done <-chan error
	if ddl != "" {
		done = constraintDDLInForce(tb, e, ddl, (*pagedindex.Constraints).AnyUnique)
	}

	if err := tx.Rollback(); err != nil {
		tb.Fatalf("Rollback: %v", err)
	}
	if done != nil {
		if derr := straddleDDLVerdict(tb, done); derr != nil {
			tb.Fatalf("%q: %v", ddl, derr)
		}
	}
	return e
}

// constraintSnapshotSeedSize is the number of Person nodes the two gates over
// newConstraintEngineAfterRollback start from. It covers the tags the arms
// touch (k7, k11, k12). It is not a race window: constraintDDLInForce
// establishes the interleaving by event. The 20 000 nodes of
// backfillSnapshotSeed made each engine cost ~19 s under -race and gave the DDL
// a backfill of the same order, which a fixed deadline then failed under load
// (rmp #3621).
const constraintSnapshotSeedSize = 16

// constraintSnapshotSeed builds the graph of backfillSnapshotSeed with
// constraintSnapshotSeedSize nodes: Person nodes with a distinct name
// "seed-<i>" and a tag that is the node's own key "k<i>".
func constraintSnapshotSeed(tb testing.TB) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpgtest.StringFloat64(tb)
	backfillSeedBatched(tb, g, constraintSnapshotSeedSize, func(w lpg.WriteView[string, float64], i int) error {
		key := fmt.Sprintf("k%d", i)
		if err := w.SetNodeLabel(key, "Person"); err != nil {
			return fmt.Errorf("label: %w", err)
		}
		if err := w.SetNodeProperty(key, "name", lpg.StringValue(fmt.Sprintf("seed-%d", i))); err != nil {
			return fmt.Errorf("name: %w", err)
		}
		if err := w.SetNodeProperty(key, "tag", lpg.StringValue(key)); err != nil {
			return fmt.Errorf("tag: %w", err)
		}
		return nil
	})
	return g
}

// drainConstraintStmt drains a statement result that must have succeeded.
func drainConstraintStmt(tb testing.TB, res *Result, err error) {
	tb.Helper()
	if err != nil {
		tb.Fatalf("statement: %v", err)
	}
	for res.Next() {
	}
	if derr := res.Err(); derr != nil {
		tb.Fatalf("drain: %v", derr)
	}
	_ = res.Close()
}

// runConstraintWrite runs a committed (autocommit) write and returns the error
// the caller saw, which is the UNIQUE enforcement verdict: nil means the write
// was ACCEPTED, non-nil means it was REFUSED.
func runConstraintWrite(tb testing.TB, e *Engine, stmt string) error {
	tb.Helper()
	res, err := e.RunAny(context.Background(), stmt, nil)
	if err != nil {
		return err
	}
	for res.Next() {
	}
	verdict := res.Err()
	_ = res.Close()
	return verdict
}

// countCommittedName counts, over a PREDICATE-FREE projection that no index can
// serve, how many committed Person nodes hold value under name. It is the oracle
// for an enforcement verdict: the structure under test must not be the thing that
// reports whether it kept its promise.
func countCommittedName(tb testing.TB, e *Engine, value string) int {
	tb.Helper()
	const query = `MATCH (n:Person) RETURN n.name`
	if plan := planOf(tb, e, query, nil); strings.Contains(plan, "NodeByIndexSeek") {
		tb.Fatalf("the duplicate count is not independent of the index — %q plans a seek:\n%s", query, plan)
	}
	res, err := e.Run(context.Background(), query, nil)
	if err != nil {
		tb.Fatalf("Run %q: %v", query, err)
	}
	n := 0
	for res.Next() {
		if sv, ok := res.ValueAt(0).(expr.StringValue); ok && string(sv) == value {
			n++
		}
	}
	if derr := res.Err(); derr != nil {
		tb.Fatalf("drain %q: %v", query, derr)
	}
	_ = res.Close()
	return n
}

// TestCreateConstraint_BackingIndexMatchesCommittedState, the CONTENT gate over
// the in-memory UNIQUE backing hash index, was deleted (rmp #3532): on the paged
// engine that index is a catalogue descriptor the store never populates (the
// paged store serves every seek), so its content no longer describes anything.
// The query-level and enforcement gates below keep the property.

// TestCreateConstraint_BackingIndexAnswersWhatTheGraphHolds is the QUERY-level
// gate: a seek served by the UNIQUE backing index must return exactly what a
// label scan over the same predicate returns.
//
// The oracle is a second engine with no constraint, carrying the same seed and
// the same rolled-back transaction. Non-vacuity is asserted on the REAL value,
// where the index is chosen in both builds — asserting it on the ghost value
// would be asserting the defect, since a fabricated entry is part of what makes
// the planner choose the index for an absent value.
func TestCreateConstraint_BackingIndexAnswersWhatTheGraphHolds(t *testing.T) {
	t.Parallel()
	for _, mut := range constraintSnapshotMutations() {
		t.Run(mut.name, func(t *testing.T) {
			t.Parallel()
			indexed := newConstraintEngineAfterRollback(t, constraintSnapshotDDL, mut.stmt)
			oracle := newConstraintEngineAfterRollback(t, "", mut.stmt)

			for _, value := range []string{constraintSnapshotGhost, constraintSnapshotReal} {
				query := `MATCH (n:Person) WHERE n.name = '` + value + `' RETURN n.tag`
				if plan := planOf(t, oracle, query, nil); strings.Contains(plan, "NodeByIndexSeek") {
					t.Fatalf("%s: the oracle is not an oracle — no constraint was created on it, "+
						"yet its plan uses a seek:\n%s", query, plan)
				}
				want := backfillSnapshotRows(t, oracle, query)
				got := backfillSnapshotRows(t, indexed, query)
				if !sameStringSet(want, got) {
					t.Fatalf("%s\nafter %q was rolled back mid-backfill:\n"+
						"  constrained engine = %d rows %v\n"+
						"  label scan         = %d rows %v\n"+
						"  constrained plan   = %s\n"+
						"the two must be identical: extra rows are FABRICATED (the graph does "+
						"not hold them) and missing rows are LOST",
						query, mut.stmt, len(got), summariseRows(got), len(want), summariseRows(want),
						planOf(t, indexed, query, nil))
				}
			}

			realProbe := `MATCH (n:Person) WHERE n.name = '` + constraintSnapshotReal + `' RETURN n.tag`
			if plan := planOf(t, indexed, realProbe, nil); !strings.Contains(plan, "NodeByIndexSeek") {
				t.Fatalf("%s: the comparison above was vacuous — the constrained engine's plan "+
					"does not use the backing index after %q was rolled back mid-backfill:\n%s",
					realProbe, mut.stmt, plan)
			}
		})
	}
}

// TestCreateConstraint_UniqueEnforcementAfterRollbackMidBackfill is the
// ENFORCEMENT gate, and it is the assertion that makes this fix not a copy of rmp
// #2778: the value-set is the structure a write is actually checked against, so a
// fix that repaired the index and moved an enforcement verdict would have traded
// a wrong row for a wrong write.
//
// Both directions are asserted, on every mutation shape:
//
//	A. A COMMITTED write of the ROLLED-BACK value must be ACCEPTED — the graph
//	   never held it — and a SECOND write of it must then be REFUSED, which is
//	   what proves the acceptance was enforcement working rather than enforcement
//	   absent.
//	B. A write that would DUPLICATE the value the graph actually holds must be
//	   REFUSED, and the committed graph must still hold exactly ONE node with it.
//
// Pre-fix, A was refused on setProperty and createNode (a legitimate write
// rejected against a value nothing committed) and B was accepted on setProperty,
// removeLabel and deleteNode, leaving two committed nodes sharing one value under
// an active UNIQUE constraint.
func TestCreateConstraint_UniqueEnforcementAfterRollbackMidBackfill(t *testing.T) {
	t.Parallel()
	for _, mut := range constraintSnapshotMutations() {
		t.Run(mut.name+"/rolledBackValueIsWritable", func(t *testing.T) {
			t.Parallel()
			e := newConstraintEngineAfterRollback(t, constraintSnapshotDDL, mut.stmt)

			first := `MATCH (n:Person) WHERE n.tag = 'k11' SET n.name = '` + constraintSnapshotGhost + `'`
			if err := runConstraintWrite(t, e, first); err != nil {
				t.Fatalf("after %q was rolled back mid-backfill, a COMMITTED write of %q was "+
					"REFUSED (%v) — the graph holds no node with that value, so the value-set "+
					"was seeded from the rolled-back transaction's uncommitted state and is "+
					"refusing a legitimate write", mut.stmt, constraintSnapshotGhost, err)
			}
			second := `MATCH (n:Person) WHERE n.tag = 'k12' SET n.name = '` + constraintSnapshotGhost + `'`
			if err := runConstraintWrite(t, e, second); err == nil {
				t.Fatalf("after %q was rolled back mid-backfill, a SECOND committed write of %q "+
					"was ACCEPTED — enforcement is absent, not merely correct, so the acceptance "+
					"of the first write proves nothing", mut.stmt, constraintSnapshotGhost)
			}
			if got := countCommittedName(t, e, constraintSnapshotGhost); got != 1 {
				t.Errorf("after %q was rolled back mid-backfill and one accepted write of %q, "+
					"%d committed nodes hold it, want exactly 1",
					mut.stmt, constraintSnapshotGhost, got)
			}
		})

		t.Run(mut.name+"/committedValueCannotBeDuplicated", func(t *testing.T) {
			t.Parallel()
			e := newConstraintEngineAfterRollback(t, constraintSnapshotDDL, mut.stmt)

			dup := `MATCH (n:Person) WHERE n.tag = 'k11' SET n.name = '` + constraintSnapshotReal + `'`
			err := runConstraintWrite(t, e, dup)
			got := countCommittedName(t, e, constraintSnapshotReal)
			if err == nil {
				t.Fatalf("after %q was rolled back mid-backfill, a committed write DUPLICATING "+
					"%q was ACCEPTED, and %d committed nodes now hold it under an ACTIVE UNIQUE "+
					"constraint — the value-set lost the committed value because it was seeded "+
					"from the transaction's uncommitted state. This is a Consistency breach, not "+
					"a wrong row.", mut.stmt, constraintSnapshotReal, got)
			}
			if got != 1 {
				t.Errorf("after %q was rolled back mid-backfill, %d committed nodes hold %q, "+
					"want exactly 1", mut.stmt, got, constraintSnapshotReal)
			}
		})
	}
}

// TestCreateConstraint_CommittedDuplicateHiddenByOpenTxRefusesTheConstraint pins
// the OTHER defect the live seed carried, in the opposite direction: a duplicate
// that the COMMITTED graph holds and an open transaction has eagerly removed.
//
// Pre-fix the live scan could not see it, so CREATE CONSTRAINT succeeded and the
// rollback restored the duplicate: measured on the pre-fix build, the constraint
// was REGISTERED (`constraint registered = true`) over committed data holding
// "dup" twice. Post-fix the seed reads committed state,
// [exec.ConstraintRegistry.SeedUniqueValues] finds the duplicate, and the
// pre-existing unwind refuses the constraint with nothing registered.
//
// This is the reason the "unreachable in practice" note on that seed error was
// removed rather than kept: it is now the path that closes this hole.
func TestCreateConstraint_CommittedDuplicateHiddenByOpenTxRefusesTheConstraint(t *testing.T) {
	t.Parallel()
	e, tx := constraintDupEngine(t, map[string]string{"k1": "dup", "k2": "dup", "k3": "c"},
		`MATCH (n:Person) WHERE n.tag = 'k1' SET n.name = 'other'`)

	// The paged engine's DDL waits for the transaction that began before it
	// (straddleDDLWaits); the rollback releases it, and its verdict is read
	// after.
	ddl := straddleDDLWaits(t, e, constraintSnapshotDDL)
	if rerr := tx.Rollback(); rerr != nil {
		t.Fatalf("Rollback: %v", rerr)
	}
	err := straddleDDLVerdict(t, ddl)
	if err == nil {
		t.Errorf("CREATE CONSTRAINT succeeded while the COMMITTED graph held \"dup\" twice and " +
			"an open transaction had eagerly removed one of them: the constraint is now active " +
			"over violating committed data, which is a Consistency breach. The value-set must be " +
			"seeded from committed state so the duplicate is seen.")
	}
	// The paged engine reports the duplicate as `value "dup" already exists`.
	if err != nil && !strings.Contains(err.Error(), `value "dup" already exists`) {
		t.Errorf("CREATE CONSTRAINT was refused, but not for the duplicate: %v", err)
	}
	if e.constraintReg.HasUnique("Person", "name") {
		t.Errorf("the refused CREATE CONSTRAINT left a UNIQUE constraint registered on " +
			"(Person).name — the unwind did not run")
	}
	if got := countCommittedName(t, e, "dup"); got != 2 {
		t.Fatalf("this test is not testing what it claims: after the rollback the committed graph "+
			"holds %d nodes named \"dup\", want 2", got)
	}
}

// TestCreateConstraint_UncommittedDuplicateIsRefusedAtItsCommit is the
// counterweight to the test above, rewritten by rmp #2946.
//
// An explicit transaction that has EAGERLY written a duplicate has not committed
// it, so the committed data satisfies UNIQUE and the DDL, which validates
// committed state only, must SUCCEED. The transaction began before the
// constraint existed, and it must then be refused at its own COMMIT by the
// straddler validation (rmp #2936), so the committed graph never holds the
// duplicate under the active constraint.
//
// Before rmp #2946 the validation read the live graph and refused the DDL, which
// refused a constraint the committed data satisfies. Before rmp #2936 that
// refusal was the only protection, because nothing checked UNIQUE at the commit
// of a statement that ran before the constraint existed; the commit assertion
// below is what proves the check is there.
//
// Paged engine (rmp #3532): the DDL waits for the transaction, so it may also
// be serialised after it; the test accepts either serial order and forbids only
// a duplicate committed under an active constraint.
func TestCreateConstraint_UncommittedDuplicateIsRefusedAtItsCommit(t *testing.T) {
	t.Parallel()
	e, tx := constraintDupEngine(t, map[string]string{"k1": "a", "k2": "b", "k3": "c"},
		`MATCH (n:Person) WHERE n.tag = 'k1' SET n.name = 'b'`)
	// The paged engine's DDL waits for the transaction that began before it
	// (straddleDDLWaits), so the two are serialised one way or the other, and
	// either serial order is correct:
	//   - the DDL first: the constraint is registered and the transaction's
	//     duplicate is refused at its commit;
	//   - the transaction first: it commits its duplicate, and the DDL, which
	//     then validates committed state holding "b" twice, is refused with
	//     nothing registered.
	// What must never happen is the duplicate committed under an active
	// constraint.
	ddl := straddleDDLWaits(t, e, constraintSnapshotDDL)
	cerr := tx.Commit()
	derr := straddleDDLVerdict(t, ddl)
	registered := e.constraintReg.HasUnique("Person", "name")
	got := countCommittedName(t, e, "b")
	switch {
	case cerr != nil:
		if !errors.Is(cerr, exec.ErrConstraintViolation) {
			t.Errorf("the commit was refused, but not as a constraint violation: %v", cerr)
		}
		if derr != nil || !registered {
			t.Errorf("the duplicate was refused at its commit, yet CREATE CONSTRAINT returned %v "+
				"and registered=%v: the committed data holds no duplicate", derr, registered)
		}
		if got != 1 {
			t.Errorf("the committed graph holds %d nodes named \"b\" after the refused commit, want 1", got)
		}
	default:
		if derr == nil || registered {
			t.Errorf("the transaction COMMITTED its duplicate of \"b\", yet CREATE CONSTRAINT "+
				"returned %v and registered=%v: the constraint is active over a duplicate", derr, registered)
		}
		if got != 2 {
			t.Errorf("the committed graph holds %d nodes named \"b\" after the commit, want 2", got)
		}
	}
}

// constraintDupEngine builds a small Person graph from tag -> name, opens an
// explicit transaction and runs stmt eagerly inside it, returning the engine and
// the still-OPEN transaction. The caller decides whether to commit or roll back,
// which is the variable the two tests above differ on.
func constraintDupEngine(tb testing.TB, names map[string]string, stmt string) (*Engine, *ExplicitTx) {
	tb.Helper()
	g := lpgtest.StringFloat64(tb)
	for key, name := range names {
		if err := g.SetNodeLabel(key, "Person"); err != nil {
			tb.Fatalf("seed label %s: %v", key, err)
		}
		if err := g.SetNodeProperty(key, "name", lpg.StringValue(name)); err != nil {
			tb.Fatalf("seed name %s: %v", key, err)
		}
		if err := g.SetNodeProperty(key, "tag", lpg.StringValue(key)); err != nil {
			tb.Fatalf("seed tag %s: %v", key, err)
		}
	}
	e := NewEngine(g)
	tx, err := e.BeginTx(context.Background())
	if err != nil {
		tb.Fatalf("BeginTx: %v", err)
	}
	sres, serr := tx.Exec(stmt, nil)
	drainConstraintStmt(tb, sres, serr)
	return e, tx
}

// TestUniqueValueSeed_CoversNonStringValues pins the one detail that makes the
// seed correct where the index alone would not be: the two structures cover
// DIFFERENT value sets by design.
//
// The backing hash index takes only [projectStringPropValue]-projectable strings,
// while [exec.ConstraintRegistry.SeedUniqueValues] canonicalises every non-null
// value, numbers included. The seed is therefore recorded BEFORE the projection.
// Recording it after would silently drop numeric values from the value-set and
// stop UNIQUE being enforced over a numeric property at all — a defect no
// string-valued test could observe.
func TestUniqueValueSeed_CoversNonStringValues(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	for i := 0; i < 4; i++ {
		key := fmt.Sprintf("n%d", i)
		if err := g.SetNodeLabel(key, "Acct"); err != nil {
			t.Fatalf("label %d: %v", i, err)
		}
		if err := g.SetNodeProperty(key, "num", lpg.Int64Value(int64(i))); err != nil {
			t.Fatalf("num %d: %v", i, err)
		}
	}
	e := NewEngine(g)

	if err := runConstraintWrite(t, e,
		`CREATE CONSTRAINT c_num FOR (n:Acct) REQUIRE n.num IS UNIQUE`); err != nil {
		t.Fatalf("CREATE CONSTRAINT on a numeric property: %v", err)
	}
	// n0 holds 0; writing 0 onto n3 must be refused by the value-set, which is
	// the only structure that can refuse it — the hash index never indexed a
	// number.
	if err := runConstraintWrite(t, e, `MATCH (n:Acct) WHERE n.num = 3 SET n.num = 0`); err == nil {
		t.Fatalf("a committed write duplicating the numeric value 0 was ACCEPTED: the UNIQUE " +
			"value-set was seeded from values that had already been filtered through the hash " +
			"index's string projection, so no numeric value ever reached it")
	}
}
