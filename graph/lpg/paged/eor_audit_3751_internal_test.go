package paged

// Storage-audit tests of the end-of-recovery checkpoint (rmp #3751, audit
// findings F1 and F3): a checkpoint whose control-file mark fails leaves the
// previous redo position in force and the next open recovers with exact
// counts; a loser the open checkpoint captures ABORTING is still found and
// rolled back by the next recovery, which starts at the new redo position.
//
// Layer: short.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
)

// failRenameWALFS is the operating-system WAL filesystem whose Rename fails
// while fail is set: the control file is replaced by a rename, so the
// checkpoint's mark (wal.Writer.MarkCheckpoint) fails.
type failRenameWALFS struct {
	faultfs.OSWALFS
	fail atomic.Bool
}

// Rename implements the WAL filesystem's Rename.
func (f *failRenameWALFS) Rename(from, to string) error {
	if f.fail.Load() {
		return errors.New("injected control-file rename failure")
	}
	return f.OSWALFS.Rename(from, to)
}

// exactNodes returns the store's node count through the count store and
// fails t unless the count is exact (served without the exact path).
func exactNodes(ctx context.Context, t *testing.T, g *Graph[int, int64]) int64 {
	t.Helper()
	slot, snap := g.pin()
	defer g.unpin(slot)
	n, exact, err := g.c.Kernel.Counts(snap, nil).Nodes(ctx, count.AnyLabel)
	if err != nil {
		t.Fatalf("node count: %v", err)
	}
	if !exact {
		t.Fatalf("node count %d is not exact after recovery", n)
	}
	return n
}

// TestEORMarkFailure: the open checkpoint fails at its control-file mark;
// the open fails, the redo position is unchanged, and the next open
// recovers from it — redoing the failed checkpoint's records — with an exact
// node count.
func TestEORMarkFailure(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	s := newReopenStore(t)
	g := s.create(ctx, t)
	nodes := testfw.IntBetween(env.Rand(), 3, 12)
	createNodes(ctx, t, g, nodes)
	failStopAndClose(t, g)
	before := s.redoPos(t)

	fsys := &failRenameWALFS{}
	fsys.fail.Store(true)
	o := s.options()
	o.WALFS = fsys
	c, err := Assemble(ctx, s.dir, o)
	if err == nil {
		_ = c.Close(context.Background()) // the test fails on the open's success
		t.Fatal("the open succeeded although its end-of-recovery checkpoint could not mark")
	}
	if got := s.redoPos(t); got != before {
		t.Fatalf("a failed mark moved the redo position from %d to %d", before, got)
	}

	fsys.fail.Store(false)
	c, err = Assemble(ctx, s.dir, o)
	if err != nil {
		t.Fatalf("reopen after the failed mark: %v", err)
	}
	if c.Recovery.RedoLSN != before || c.Recovery.EndsAtCheckpoint {
		t.Fatalf("reopen redid from %d (ends at checkpoint %t), want %d and a tail past the failed checkpoint", c.Recovery.RedoLSN, c.Recovery.EndsAtCheckpoint, before)
	}
	if got := c.Checkpoint.Stats().Checkpoints; got != 1 {
		t.Fatalf("reopen ran %d checkpoints, want 1", got)
	}
	g = s.start(ctx, t, c)
	if got := exactNodes(ctx, t, g); got != int64(nodes) {
		t.Errorf("node count %d after the reopen, want %d", got, nodes)
	}
	if err := g.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestEORLoser: a loser left by a fail-stop is captured ABORTING by the open
// checkpoint; the store closes before Start, so no rollback runs; the next
// recovery, starting at the new redo position, finds the loser and rolls it
// back, and a clean close leaves none.
func TestEORLoser(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	s := newReopenStore(t)
	g := s.create(ctx, t)
	nodes := testfw.IntBetween(env.Rand(), 3, 12)
	createNodes(ctx, t, g, nodes)
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for range testfw.IntBetween(env.Rand(), 1, 8) {
		if _, err := tx.CreateNode(ctx, []string{"L"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	loser := tx.TxID()
	g.c.quiesceWait = 20 * time.Millisecond // Close stops waiting for tx, which stays open
	failStopAndClose(t, g)

	c := s.assemble(ctx, t)
	first := *c.Recovery
	if len(first.Losers) != 1 || first.Losers[0].TxID != loser {
		t.Fatalf("setup: losers %v, want %#x", first.Losers, loser)
	}
	if got := c.Checkpoint.Stats().Checkpoints; got != 1 {
		t.Fatalf("setup: the open ran %d checkpoints, want 1", got)
	}
	if err := c.Close(context.Background()); err != nil { // unstarted: no rollback ran
		t.Fatalf("close before Start: %v", err)
	}

	c = s.assemble(ctx, t)
	second := *c.Recovery
	if second.RedoLSN < first.End {
		t.Fatalf("the second recovery redid from %d, below the first recovery's end %d", second.RedoLSN, first.End)
	}
	if len(second.Losers) != 1 || second.Losers[0].TxID != loser {
		t.Fatalf("the second recovery found losers %v, want %#x: the open checkpoint lost it", second.Losers, loser)
	}
	g = s.start(ctx, t, c)
	deadline := time.Now().Add(time.Minute)
	for g.c.Rollback.Stats().Completed < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("the loser was not rolled back within a minute: %+v", g.c.Rollback.Stats())
		}
		time.Sleep(time.Millisecond)
	}
	if got := exactNodes(ctx, t, g); got != int64(nodes) {
		t.Errorf("node count %d after the rollback, want %d", got, nodes)
	}
	if err := g.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}

	c = s.assemble(ctx, t)
	if n := len(c.Recovery.Losers); n != 0 {
		t.Errorf("%d losers after a clean close, want 0", n)
	}
	g = s.start(ctx, t, c)
	if got := exactNodes(ctx, t, g); got != int64(nodes) {
		t.Errorf("node count %d after the clean reopen, want %d", got, nodes)
	}
	if err := g.Close(ctx); err != nil {
		t.Fatalf("final close: %v", err)
	}
}
