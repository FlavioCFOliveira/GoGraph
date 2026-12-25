package pagedcommit_test

// Paged-specific tests of the store/txn commit path (task 3498): the op
// buffer commits atomically through one storage transaction, a failure at any
// point before the COMMIT record leaves nothing visible and restores every
// touched record, first-updater conflicts are waited out and re-run, the op
// kinds DECISION 4877 refuses are refused, edge handles map as NOTE 4878
// states, and the count store follows every commit and no abort.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/txn/pagedcommit"
)

// seed commits the state every atomicity case starts from: p:A{v:1,keep:1},
// q:B, r, p-[T {w:1}]->q (weight 5), q-[]->r.
func seed(t *testing.T, e *env) *state {
	t.Helper()
	e.commitOps(t,
		opLabel("p", "A"), opProp("p", "v", 1), opProp("p", "keep", 1),
		opLabel("q", "B"), opAddNode("r"),
		opEdge("p", "q", 5), opEdgeLabel("p", "q", "T"), opEdgeProp("p", "q", "w", 1),
		opEdge("q", "r", 0),
	)
	st := readState(t, e.g)
	want := []string{
		"N p [A] {keep=i1,v=i1}",
		"N q [B] {}",
		"N r [] {}",
		"R p-[T]->q w=5 {w=i1}",
		"R q-[]->r w=0 {}",
	}
	sameLines(t, "seed", want, st.lines)
	checkCounts(t, e.g, st)
	return st
}

// touchAll is a buffer that writes every seeded record and creates new ones:
// node label add and remove, property set and delete, relationship property
// set and delete, relationship removal, a new node, a new relationship.
func touchAll() []pOp {
	return []pOp{
		opLabel("p", "C"), opUnlabel("p", "A"), opProp("p", "v", 2), opDelProp("p", "keep"),
		opLabel("q", "A"),
		opEdgeProp("p", "q", "w", 2), opDelEdgeProp("p", "q", "w"),
		opRemoveEdge("q", "r"),
		opLabel("n", "New"), opProp("n", "x", 9),
		opEdge("n", "p", 7), opEdgeLabel("n", "p", "U"), opEdgeProp("n", "p", "z", 3),
	}
}

// TestCommitOps_FailureBeforeCommitLeavesNothing: a buffer that writes every
// seeded record and then fails — by a refused op, a constraint of the record
// model, an unknown handle, a nested list value, or a cancelled context —
// returns the error,
// leaves no write visible to a new snapshot, restores every touched record
// (abort via undo), leaves the count store as it was, and keeps the store
// usable.
func TestCommitOps_FailureBeforeCommitLeavesNothing(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		last []pOp
		ctx  func(context.Context) context.Context
		want error
	}{
		{name: "refused-instance-removal", last: []pOp{{Kind: txn.OpRemoveEdgeInstanceByHandle, Src: "p", Dst: "q", Handle: 1}}, want: txn.ErrNotSupportedByPagedStore},
		{name: "refused-schema-ddl", last: []pOp{{Kind: txn.OpCreateIndex, Label: "A", Key: "v", ConstraintName: "i"}}, want: txn.ErrNotSupportedByPagedStore},
		{name: "refused-second-type", last: []pOp{opEdge("r", "p", 0), opEdgeLabel("r", "p", "X"), opEdgeLabel("r", "p", "Y")}, want: txn.ErrNotSupportedByPagedStore},
		{name: "refused-retype", last: []pOp{opEdgeLabel("p", "q", "Other")}, want: txn.ErrNotSupportedByPagedStore},
		{name: "node-with-relationships", last: []pOp{opRemoveNode("q")}, want: paged.ErrNodeHasRelationships},
		{name: "nested-list-node", last: []pOp{{Kind: txn.OpSetNodeProperty, Src: "p", Key: "k", Value: nestedList()}}, want: txn.ErrNestedPropertyList},
		{name: "nested-list-new-edge", last: []pOp{opEdge("r", "q", 0), {Kind: txn.OpSetEdgeProperty, Src: "r", Dst: "q", Key: "k", Value: nestedList()}}, want: txn.ErrNestedPropertyList},
		{name: "nested-list-edge-handle", last: []pOp{{Kind: txn.OpSetEdgePropertyByHandle, Src: "p", Dst: "q", Handle: 1, Key: "k", Value: nestedList()}}, want: txn.ErrNestedPropertyList},
		{name: "unknown-handle", last: []pOp{opEdgePropH("p", "q", 1<<40, "k", 1)}, want: paged.ErrRelNotFound},
		{name: "unknown-handle-type", last: []pOp{opEdgeLabelH("p", "q", 1<<40, "T")}, want: paged.ErrRelNotFound},
		{name: "cancelled-context", ctx: func(ctx context.Context) context.Context {
			c, cancel := context.WithCancel(ctx)
			cancel()
			return c
		}, want: context.Canceled},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := openEnv(t)
			before := seed(t, e)
			ctx := t.Context()
			if c.ctx != nil {
				ctx = c.ctx(ctx)
			}
			ops := append(touchAll(), c.last...)
			var created int
			err := e.b.CommitOpsCreated(ctx, ops, func(uint64, uint64) { created++ })
			if !errors.Is(err, c.want) {
				t.Fatalf("CommitOps = %v, want %v", err, c.want)
			}
			if created != 0 {
				t.Fatalf("a failed commit reported %d created relationships", created)
			}
			after := readState(t, e.g)
			sameLines(t, "after the failed commit", before.lines, after.lines)
			checkCounts(t, e.g, after)
			// The store stays usable, and the same buffer without its failing
			// tail commits whole.
			e.commitOps(t, touchAll()...)
			sameLines(t, "after the retry", []string{
				"N n [New] {x=i9}",
				"N p [C] {v=i2}",
				"N q [A B] {}",
				"N r [] {}",
				"R n-[U]->p w=7 {z=i3}",
				"R p-[T]->q w=5 {}",
			}, readState(t, e.g).lines)
			checkCounts(t, e.g, readState(t, e.g))
		})
	}
}

// TestCommitOps_CancelAtEveryPointIsAllOrNothing cancels the commit of one
// buffer at its k-th context check, for every k until a commit succeeds:
// each run either commits the whole buffer or leaves the seeded state, never
// a part of it, and the count store agrees with the records every time.
func TestCommitOps_CancelAtEveryPointIsAllOrNothing(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	seeded := seed(t, e)
	const maxChecks = 10_000
	for k := int64(0); ; k++ {
		if k > maxChecks {
			t.Fatalf("no commit succeeded within %d context checks", maxChecks)
		}
		ctx := newCountdownCtx(t.Context(), k)
		err := e.b.CommitOps(ctx, touchAll())
		st := readState(t, e.g)
		checkCounts(t, e.g, st)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("k=%d: CommitOps = %v, want context.Canceled", k, err)
			}
			sameLines(t, fmt.Sprintf("k=%d cancelled", k), seeded.lines, st.lines)
			continue
		}
		if ctx.fired() {
			// The countdown fired after the commit was decided: the commit
			// stands, as CommitTS documents.
			t.Logf("k=%d: committed with a context cancelled after the decision", k)
		}
		if st.nodes != seeded.nodes+1 || !slices.Contains(st.lines, "N n [New] {x=i9}") {
			t.Fatalf("k=%d: committed state is not the whole buffer:\n%v", k, st.lines)
		}
		t.Logf("committed at k=%d after %d cancelled attempts", k, k)
		return
	}
}

// TestCommitOps_FailureLeavesOtherTransactionIntact: a failed commit
// rolls back only its own versions — a concurrent transaction's in-flight
// writes to other records, and its later commit, are untouched.
func TestCommitOps_FailureLeavesOtherTransactionIntact(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	seed(t, e)
	ctx := t.Context()
	other, err := e.g.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	id, _, err := other.MergeNode(ctx, "o")
	if err != nil {
		t.Fatalf("MergeNode: %v", err)
	}
	if _, err := other.AddLabel(ctx, id, "Other"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}
	err = e.b.CommitOps(ctx, []pOp{opLabel("r", "R"), opProp("n2", "x", 1), opRemoveNode("q")})
	if !errors.Is(err, paged.ErrNodeHasRelationships) {
		t.Fatalf("CommitOps = %v, want ErrNodeHasRelationships", err)
	}
	if err := other.Commit(ctx); err != nil {
		t.Fatalf("commit of the other transaction: %v", err)
	}
	st := readState(t, e.g)
	if !slices.Contains(st.lines, "N o [Other] {}") || !slices.Contains(st.lines, "N r [] {}") {
		t.Fatalf("unexpected state:\n%v", st.lines)
	}
	checkCounts(t, e.g, st)
}

// TestCommitOps_WaitsOutAndRerunsAConflict: a buffer that writes a record a
// bounded transaction (Graph.Update) still holds is refused by
// first-updater-wins, waits for the holder to end, and re-runs on a fresh
// snapshot: after a holder commit it overwrites the holder's value, after a
// holder rollback it writes over the original; either way the buffer commits
// exactly once, with every op of the final attempt (an applier reused across
// attempts carries nothing of the refused one).
func TestCommitOps_WaitsOutAndRerunsAConflict(t *testing.T) {
	t.Parallel()
	errHolderAbort := errors.New("holder aborts")
	for _, holderCommits := range []bool{true, false} {
		t.Run(fmt.Sprintf("holder-commits=%v", holderCommits), func(t *testing.T) {
			t.Parallel()
			e := openEnv(t)
			seed(t, e)
			ctx := t.Context()
			pid := readState(t, e.g).nodeIDs["p"]
			held, release := make(chan struct{}), make(chan struct{})
			holderDone := make(chan error, 1)
			go func() {
				var once bool
				holderDone <- e.g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
					if once {
						return errors.New("the holder was re-run")
					}
					once = true
					if err := tx.SetNodeProperty(ctx, pid, "v", lpg.Int64Value(100)); err != nil {
						return err
					}
					close(held)
					<-release
					if holderCommits {
						return nil
					}
					return errHolderAbort
				})
			}()
			<-held
			base := e.g.WriteCounts()
			done := make(chan error, 1)
			go func() {
				// A first write to another record makes the refused attempt a
				// writer, so its abort is counted (the wait below observes it).
				done <- e.b.CommitOps(ctx, []pOp{
					opProp("r", "seen", 1), opEdge("r", "q", 4), opEdgeProp("r", "q", "k", 1),
					opProp("p", "v", 200),
				})
			}()
			deadline := time.Now().Add(10 * time.Second)
			for e.g.WriteCounts().Aborts == base.Aborts {
				select {
				case err := <-done:
					close(release)
					t.Fatalf("CommitOps returned (%v) while the holder still held p", err)
				default:
				}
				if time.Now().After(deadline) {
					close(release)
					t.Fatal("the conflicting commit never aborted an attempt")
				}
				time.Sleep(time.Millisecond)
			}
			select {
			case err := <-done:
				close(release)
				t.Fatalf("CommitOps returned (%v) instead of waiting for the holder", err)
			case <-time.After(20 * time.Millisecond):
			}
			close(release)
			herr := <-holderDone
			if holderCommits && herr != nil || !holderCommits && !errors.Is(herr, errHolderAbort) {
				t.Fatalf("holder = %v", herr)
			}
			if err := <-done; err != nil {
				t.Fatalf("CommitOps after the holder ended: %v", err)
			}
			got := readState(t, e.g)
			if !slices.Contains(got.lines, "N p [A] {keep=i1,v=i200}") || !slices.Contains(got.lines, "N r [] {seen=i1}") {
				t.Fatalf("re-run did not commit its buffer once:\n%v", got.lines)
			}
			if n := len(got.relIDs["r->q"]); n != 1 {
				t.Fatalf("r->q has %d relationships, want 1 (one committed attempt)", n)
			}
			checkCounts(t, e.g, got)
		})
	}
}

// TestCommitOps_ExplicitHolderRefusesAtOnce: a buffer blocked by an explicit
// transaction (Graph.Begin, which may run caller code across round-trips) is
// refused at once with a serialization conflict (mvcc.CommitStatus.MayWait),
// writes nothing, and the explicit transaction then commits.
func TestCommitOps_ExplicitHolderRefusesAtOnce(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	seeded := seed(t, e)
	ctx := t.Context()
	holder, err := e.g.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if err := holder.SetNodeProperty(ctx, seeded.nodeIDs["p"], "v", lpg.Int64Value(100)); err != nil {
		t.Fatalf("holder write: %v", err)
	}
	err = e.b.CommitOps(ctx, []pOp{opProp("r", "seen", 1), opProp("p", "v", 200)})
	if !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("CommitOps = %v, want a serialization conflict", err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatalf("holder commit: %v", err)
	}
	got := readState(t, e.g)
	if !slices.Contains(got.lines, "N p [A] {keep=i1,v=i100}") || !slices.Contains(got.lines, "N r [] {}") {
		t.Fatalf("unexpected state:\n%v", got.lines)
	}
	checkCounts(t, e.g, got)
}

// TestCommitOps_RerunsAfterAStaleSnapshot is the regression test of the
// first-committer-wins re-run (FINDING on task 3498): a commit of the same
// record lands after the buffer's attempt took its snapshot and before it
// writes the record. paged.Graph.Update returns that conflict without
// re-running (its head is committed: nothing to wait for); the in-memory
// engine's commit re-runs its apply, so the paged store must re-run the
// buffer on a fresh snapshot and commit it over the other commit.
func TestCommitOps_RerunsAfterAStaleSnapshot(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	seed(t, e)
	other, err := pagedcommit.New(e.g)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Err call 1 is the begin's check, before the snapshot; call 2 is the
	// first check after it, before the first write.
	ctx := newHookCtx(t.Context(), 2, func() {
		if err := other.CommitOps(context.Background(), []pOp{opProp("p", "v", 100)}); err != nil {
			t.Errorf("the interleaved commit: %v", err)
		}
	})
	if err := e.b.CommitOps(ctx, []pOp{opProp("p", "v", 200), opLabel("p", "Mine")}); err != nil {
		t.Fatalf("CommitOps after an interleaved commit of the same record: %v", err)
	}
	if !ctx.fired.Load() {
		t.Fatal("the interleaved commit never ran")
	}
	got := readState(t, e.g)
	if !slices.Contains(got.lines, "N p [A Mine] {keep=i1,v=i200}") {
		t.Fatalf("the buffer did not commit over the interleaved commit:\n%v", got.lines)
	}
	checkCounts(t, e.g, got)
}

// TestStore_RefusesWhatThePagedModelCannotExpress: through the txn.Store API,
// the op kinds and the WAL-only commit DECISION 4877 refuses are refused with
// ErrNotSupportedByPagedStore, and nothing of their transaction is written.
func TestStore_RefusesWhatThePagedModelCannotExpress(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	seed(t, e)
	want := readState(t, e.g).lines
	cases := []struct {
		name string
		op   func(tx *txn.Tx[string, int64]) error
		end  func(tx *txn.Tx[string, int64]) error
	}{
		{"RemoveEdgeInstanceByHandle", func(tx *txn.Tx[string, int64]) error {
			return tx.RemoveEdgeInstanceByHandle("p", "q", 1)
		}, nil},
		{"CreateConstraint", func(tx *txn.Tx[string, int64]) error {
			return tx.CreateConstraint(txn.ConstraintUnique, "A", "v", "c")
		}, nil},
		{"DropConstraint", func(tx *txn.Tx[string, int64]) error {
			return tx.DropConstraint(txn.ConstraintUnique, "A", "v", "c")
		}, nil},
		{"CreateIndex", func(tx *txn.Tx[string, int64]) error {
			return tx.CreateIndex(txn.IndexKindHash, "A", "v", "i")
		}, nil},
		{"DropIndex", func(tx *txn.Tx[string, int64]) error { return tx.DropIndex("i") }, nil},
		{"CreatePropertyTypeConstraint", func(tx *txn.Tx[string, int64]) error {
			return tx.CreatePropertyTypeConstraint("A", "v", "t", "INTEGER")
		}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tx := e.s.Begin()
			if err := tx.SetNodeLabel("p", "Z"); err != nil {
				t.Fatalf("SetNodeLabel: %v", err)
			}
			if err := c.op(tx); err != nil {
				t.Fatalf("buffer: %v", err)
			}
			end := c.end
			if end == nil {
				end = func(tx *txn.Tx[string, int64]) error { return tx.Commit() }
			}
			if err := end(tx); !errors.Is(err, txn.ErrNotSupportedByPagedStore) {
				t.Fatalf("commit = %v, want ErrNotSupportedByPagedStore", err)
			}
			sameLines(t, c.name, want, readState(t, e.g).lines)
		})
	}
}

// TestHandles_MapAsDocumented covers the handle contract of a paged store
// (NOTE 4878): a creation's label and property ops by handle are folded into
// it; a handle names the relationship an earlier OpAddEdgeH of the buffer
// created even after later creations; CommitOpsCreated reports each surviving
// creation once with its record id (ids start at 1, D550), none removed in
// the same buffer and none on failure; a later transaction addresses the
// relationship by that record id.
func TestHandles_MapAsDocumented(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	ctx := t.Context()
	got := map[uint64]uint64{}
	err := e.b.CommitOpsCreated(ctx, []pOp{
		opEdgeH("a", "b", 1, 11), opEdgeLabelH("a", "b", 11, "T"), opEdgePropH("a", "b", 11, "k", 1),
		opEdgeH("a", "b", 2, 12),
		opEdgeH("b", "c", 3, 13), opEdgeLabelH("b", "c", 13, "U"),
		opEdgePropH("a", "b", 11, "late", 2), // 11 was flushed by 12: an update of a created record
		opEdgePropH("a", "b", 12, "k", 9), opDelEdgePropH("a", "b", 12, "k"),
		opEdgeH("c", "a", 0, 14), opRemoveEdgeH("c", "a", 14),
	}, func(h, id uint64) {
		if _, dup := got[h]; dup {
			t.Errorf("handle %d reported twice", h)
		}
		got[h] = id
	})
	if err != nil {
		t.Fatalf("CommitOpsCreated: %v", err)
	}
	st := readState(t, e.g)
	sameLines(t, "handles", []string{
		"N a [] {}",
		"N b [] {}",
		"N c [] {}",
		"R a-[T]->b w=1 {k=i1,late=i2}",
		"R a-[]->b w=2 {}",
		"R b-[U]->c w=3 {}",
	}, st.lines)
	if len(got) != 3 {
		t.Fatalf("reported %v, want handles 11, 12, 13 (14 was removed in the same buffer)", got)
	}
	ids := map[uint64]bool{}
	for h, id := range got {
		if id == 0 {
			t.Fatalf("handle %d reported relationship id 0 (ids start at 1)", h)
		}
		ids[id] = true
	}
	for _, id := range append(st.relIDs["a->b"], st.relIDs["b->c"]...) {
		if !ids[id] {
			t.Fatalf("relationship %d is not among the reported ids %v", id, got)
		}
	}
	for k, id := range st.nodeIDs {
		if id == 0 {
			t.Fatalf("node %q has id 0 (ids start at 1)", k)
		}
	}
	// A later transaction addresses the relationships by record id.
	e.commitOps(t,
		opEdgePropH("a", "b", got[11], "k", 5), opDelEdgePropH("a", "b", got[11], "late"),
		opEdgeLabelH("b", "c", got[13], "U"), // its own type: accepted
		opRemoveEdgeH("a", "b", got[12]),
		opRemoveEdgeH("a", "b", got[12]), // already removed: a no-op
	)
	st = readState(t, e.g)
	sameLines(t, "by record id", []string{
		"N a [] {}",
		"N b [] {}",
		"N c [] {}",
		"R a-[T]->b w=1 {k=i5}",
		"R b-[U]->c w=3 {}",
	}, st.lines)
	checkCounts(t, e.g, st)
	// Nothing is reported for a failed buffer.
	reported := 0
	err = e.b.CommitOpsCreated(ctx, []pOp{opEdgeH("a", "c", 0, 21), opRemoveNode("b")}, func(uint64, uint64) { reported++ })
	if !errors.Is(err, paged.ErrNodeHasRelationships) || reported != 0 {
		t.Fatalf("failed CommitOpsCreated = %v with %d reports, want ErrNodeHasRelationships and none", err, reported)
	}
}

// TestStore_LocalHandles: on a paged store Tx.AddEdge mints a local handle
// per edge, so two AddEdge of one pair in one transaction create two
// relationships, and a pair op after them addresses the first relationship
// from src to dst the transaction sees (or the pending creation).
func TestStore_LocalHandles(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	tx := e.s.Begin()
	for _, err := range []error{
		tx.AddEdge("a", "b", 1),
		tx.SetEdgeLabel("a", "b", "T"),
		tx.AddEdge("a", "b", 2),
		tx.SetEdgeProperty("a", "b", "k", lpg.Int64Value(1)),
	} {
		if err != nil {
			t.Fatalf("buffer: %v", err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	st := readState(t, e.g)
	sameLines(t, "local handles", []string{
		"N a [] {}",
		"N b [] {}",
		"R a-[T]->b w=1 {}",
		"R a-[]->b w=2 {k=i1}",
	}, st.lines)
	checkCounts(t, e.g, st)
}

// TestCommitOps_CountDeltasFollowCommits drives a sequence of commits that
// add and remove nodes, labels and relationships, with failed commits in
// between, and checks the count store against a scan after each.
func TestCommitOps_CountDeltasFollowCommits(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	steps := [][]pOp{
		{opLabel("a", "X"), opLabel("b", "X"), opLabel("b", "Y"), opEdge("a", "b", 0), opEdgeLabel("a", "b", "R")},
		{opEdge("b", "a", 0), opEdgeLabel("b", "a", "R"), opEdge("a", "a", 0), opRemoveNode("ghost")},
		{opUnlabel("b", "X"), opLabel("c", "Y"), opEdge("c", "a", 0), opEdgeLabel("c", "a", "S")},
		{opRemoveEdge("a", "b"), opRemoveEdge("a", "a"), opLabel("a", "Y")},
		{opRemoveEdge("b", "a"), opRemoveEdge("c", "a"), opRemoveNode("c"), opUnlabel("a", "X")},
	}
	for i, ops := range steps {
		// A failing commit first: its deltas must be abandoned.
		failing := append(slices.Clone(ops), pOp{Kind: txn.OpDropIndex, Label: "i"})
		if err := e.b.CommitOps(t.Context(), failing); !errors.Is(err, txn.ErrNotSupportedByPagedStore) {
			t.Fatalf("step %d: failing commit = %v", i, err)
		}
		checkCounts(t, e.g, readState(t, e.g))
		e.commitOps(t, ops...)
		checkCounts(t, e.g, readState(t, e.g))
	}
	st := readState(t, e.g)
	sameLines(t, "final", []string{"N a [Y] {}", "N b [Y] {}"}, st.lines)
}

// TestBackend_ConcurrentCommits: many goroutines commit disjoint buffers
// through one Backend (its pooled appliers) and through the txn.Store, all
// commit, and the count store matches the records.
func TestBackend_ConcurrentCommits(t *testing.T) {
	t.Parallel()
	const (
		workers = 8
		each    = 20
	)
	e := openEnv(t)
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for w := range workers {
		wg.Go(func() {
			for i := range each {
				k := fmt.Sprintf("w%d-%d", w, i)
				var err error
				if w%2 == 0 {
					err = e.b.CommitOps(t.Context(), []pOp{opLabel(k, "W"), opProp(k, "i", int64(i)), opEdge(k, "hub", int64(i))})
				} else {
					tx := e.s.Begin()
					err = errors.Join(tx.SetNodeLabel(k, "W"), tx.SetNodeProperty(k, "i", lpg.Int64Value(int64(i))), tx.AddEdge(k, "hub", int64(i)))
					if err == nil {
						err = tx.Commit()
					}
				}
				if err != nil {
					mu.Lock()
					errs = append(errs, fmt.Errorf("%s: %w", k, err))
					mu.Unlock()
				}
			}
		})
	}
	wg.Wait()
	if len(errs) != 0 {
		t.Fatalf("%d commits failed; first: %v", len(errs), errs[0])
	}
	st := readState(t, e.g)
	if st.nodes != workers*each+1 || st.rels != workers*each || st.byLabel["W"] != workers*each {
		t.Fatalf("nodes %d rels %d W %d, want %d %d %d", st.nodes, st.rels, st.byLabel["W"], workers*each+1, workers*each, workers*each)
	}
	checkCounts(t, e.g, st)
}

// TestNewStore_Wiring covers the constructors' refusals and the paged store's
// fixed facts.
func TestNewStore_Wiring(t *testing.T) {
	t.Parallel()
	if _, err := pagedcommit.New[string, int64](nil); err == nil {
		t.Fatal("New(nil) = nil error")
	}
	if _, err := pagedcommit.NewStore[string, int64](nil, storeOptions(), 0); err == nil {
		t.Fatal("NewStore(nil) = nil error")
	}
	e := openEnv(t)
	if _, err := pagedcommit.NewStore(e.lg, txn.Options[string, int64]{}, 0); err == nil {
		t.Fatal("NewStore without a codec = nil error")
	}
	if !e.s.IsPaged() {
		t.Fatal("IsPaged = false")
	}
	if e.s.Graph() != e.lg {
		t.Fatal("Store.Graph is not the graph the store was built over")
	}
	if err := e.b.CommitOps(t.Context(), nil); err != nil {
		t.Fatalf("empty CommitOps = %v", err)
	}
	if err := e.s.Begin().Commit(); err != nil {
		t.Fatalf("empty Commit = %v", err)
	}
}

// nestedList is a list property value holding a list: not a property value.
func nestedList() lpg.PropertyValue {
	return lpg.ListValue([]lpg.PropertyValue{lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(1)})})
}

// TestCommitOps_EdgeOpOnAbsentPairIsNoOp: an edge label or property op on a
// (src, dst) pair with no relationship — endpoints absent, or present and
// unlinked — is a no-op, as in the in-memory engine; the rest of the buffer
// commits and no node is created for an absent endpoint.
func TestCommitOps_EdgeOpOnAbsentPairIsNoOp(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	before := seed(t, e)
	e.commitOps(t,
		opEdgeLabel("ghost", "phantom", "X"),
		opEdgeProp("ghost", "phantom", "k", 1),
		opEdgeLabel("r", "q", "X"),
		opEdgeProp("r", "q", "k", 1),
		opProp("r", "after", 1),
	)
	after := readState(t, e.g)
	want := slices.Clone(before.lines)
	for i, l := range want {
		if l == "N r [] {}" {
			want[i] = "N r [] {after=i1}"
		}
	}
	sameLines(t, "after the no-op edge ops", want, after.lines)
	checkCounts(t, e.g, after)
}

// TestHandleOfAnotherPair_4077: record ids are used again, so a handle that a caller kept can have
// become the relationship of another pair. An op that names it with the old pair changes nothing.
func TestHandleOfAnotherPair_4077(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	var other uint64
	if err := e.b.CommitOpsCreated(t.Context(), []pOp{
		opEdge("a", "b", 1),
		opEdgeH("c", "d", 2, 11), opEdgeLabelH("c", "d", 11, "T"), opEdgePropH("c", "d", 11, "k", 7),
	}, func(_, id uint64) { other = id }); err != nil {
		t.Fatal(err)
	}
	want := readState(t, e.g).lines
	for _, pair := range [][2]string{{"a", "b"}, {"d", "c"}, {"c", "nobody"}, {"nobody", "d"}} {
		for name, op := range map[string]pOp{
			"set":    opEdgePropH(pair[0], pair[1], other, "k", 1),
			"delete": opDelEdgePropH(pair[0], pair[1], other, "k"),
			"type":   opEdgeLabelH(pair[0], pair[1], other, "T"),
			"remove": opRemoveEdgeH(pair[0], pair[1], other),
		} {
			err := e.b.CommitOps(t.Context(), []pOp{op})
			if name == "remove" { // of nothing: as for a relationship that is gone
				if err != nil {
					t.Errorf("%s of %v: %v", name, pair, err)
				}
			} else if !errors.Is(err, paged.ErrRelNotFound) {
				t.Errorf("%s of %v: %v, want ErrRelNotFound", name, pair, err)
			}
			sameLines(t, name, want, readState(t, e.g).lines)
		}
	}
	// Beside ops with its own pair, with which it could be written at once.
	for _, ops := range [][]pOp{
		{opEdgePropH("c", "d", other, "x", 1), opEdgePropH("a", "b", other, "x", 2)},
		{opEdgePropH("a", "b", other, "x", 2), opEdgePropH("c", "d", other, "x", 1)},
		{opEdgePropH("c", "d", other, "x", 1), opDelEdgePropH("a", "b", other, "k"), opEdgePropH("c", "d", other, "x", 3)},
	} {
		for name, commit := range map[string]func() error{
			"CommitOps":        func() error { return e.b.CommitOps(t.Context(), ops) },
			"CommitOpsCreated": func() error { return e.b.CommitOpsCreated(t.Context(), ops, nil) },
		} {
			if err := commit(); !errors.Is(err, paged.ErrRelNotFound) {
				t.Errorf("%s of two pairs: %v, want ErrRelNotFound", name, err)
			}
			sameLines(t, name, want, readState(t, e.g).lines)
		}
	}
	// Of a relationship that the same commit creates, before and after it is written.
	for _, wrong := range []pOp{opEdgePropH("a", "b", 21, "x", 2), opDelEdgePropH("a", "b", 21, "x"), opEdgeLabelH("a", "b", 21, "")} {
		for _, between := range [][]pOp{nil, {opAddNode("n")}} {
			ops := append([]pOp{opEdgeH("e", "f", 1, 21)}, append(between, wrong)...)
			if err := e.b.CommitOps(t.Context(), ops); !errors.Is(err, paged.ErrRelNotFound) {
				t.Errorf("op kind %d on a new relationship of another pair: %v, want ErrRelNotFound", wrong.Kind, err)
			}
			sameLines(t, "new relationship", want, readState(t, e.g).lines)
		}
	}
	e.commitOps(t, opEdgeH("e", "f", 1, 21), opRemoveEdgeH("a", "b", 21), opEdgePropH("e", "f", 21, "x", 2))
	if got := readState(t, e.g).lines; !slices.Contains(got, "R e-[]->f w=1 {x=i2}") {
		t.Errorf("a removal with another pair took the new relationship: %v", got)
	}
	e.commitOps(t, opRemoveEdge("e", "f"), opRemoveNode("e"), opRemoveNode("f"))
	e.commitOps(t, opEdgePropH("c", "d", other, "k", 8), opDelEdgePropH("c", "d", other, "none"))
	e.commitOps(t, opRemoveEdgeH("c", "d", other))
	if got := readState(t, e.g).lines; len(got) != len(want)-1 {
		t.Errorf("with its own pair the relationship stays: %v", got)
	}
}
