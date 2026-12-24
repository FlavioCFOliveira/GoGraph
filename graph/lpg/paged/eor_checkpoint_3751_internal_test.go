package paged

// Regression test of rmp #3751: the open runs a checkpoint at the end of
// recovery (PostgreSQL's CHECKPOINT_END_OF_RECOVERY), so the redo position
// moves to the recovered end and the WAL a later recovery replays does not
// accumulate across reopens. Before the fix no checkpoint ran at open: after a
// data-file fail-stop the control file kept the old redo position, and every
// reopen redid the whole tail again plus whatever the next run appended (rmp
// #3745: 11.8 MB redone per reopen in the ioerr soak).
//
// Layer: short.

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestEndOfRecoveryCheckpoint: work after the last checkpoint and a fail-stop
// leave a redo tail; the reopen moves the redo position to at least the
// recovered end before the store accepts work, and a second fail-stop and
// reopen redoes only what came after it. A clean close followed by a reopen
// runs no checkpoint (the log ends with the CHECKPOINT record recovery starts
// from).
func TestEndOfRecoveryCheckpoint(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	s := newReopenStore(t)

	g := s.create(ctx, t)
	createNodes(ctx, t, g, testfw.IntBetween(env.Rand(), 8, 32))
	failStopAndClose(t, g)
	before := s.redoPos(t)

	c := s.assemble(ctx, t)
	first := *c.Recovery
	after := s.redoPos(t)
	if first.End <= before {
		t.Fatalf("setup: recovery redid nothing (redo position %d, end %d)", before, first.End)
	}
	if after < first.End {
		t.Fatalf("after recovery the control file's redo position is %d, below the recovered end %d (it was %d): no end-of-recovery checkpoint ran", after, first.End, before)
	}
	g = s.start(ctx, t, c)
	createNodes(ctx, t, g, 2)
	failStopAndClose(t, g)

	c = s.assemble(ctx, t)
	second := *c.Recovery
	if second.RedoLSN < first.End {
		t.Fatalf("the second recovery redid from %d, below the first recovery's end %d: the redo tail accumulates across reopens", second.RedoLSN, first.End)
	}
	g = s.start(ctx, t, c)
	if err := g.Close(ctx); err != nil {
		t.Fatalf("clean close: %v", err)
	}

	clean := s.redoPos(t)
	c = s.assemble(ctx, t)
	if got := c.Checkpoint.Stats().Checkpoints; got != 0 {
		t.Errorf("reopen after a clean close ran %d checkpoints, want 0", got)
	}
	if got := s.redoPos(t); got != clean {
		t.Errorf("reopen after a clean close moved the redo position from %d to %d", clean, got)
	}
	g = s.start(ctx, t, c)
	if err := g.Close(ctx); err != nil {
		t.Fatalf("final close: %v", err)
	}
}
