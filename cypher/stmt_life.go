package cypher

// stmt_life.go — the statement lifecycle (rmp #3224 step 1, docs/design-statement-lifecycle.md
// Part C).
//
// A statement holds resources that outlive a single call frame: today its MVCC
// read snapshot, and for `CALL { … } IN TRANSACTIONS` (rmp #3201) the snapshot
// that drives its batches and the one its final read runs at. stmtLife is the
// one owner of such a snapshot: it opens or borrows it, validates the reads made
// through it, and releases it exactly once.
//
// A STREAMED Result (rmp #3224 step 3, [Engine.RunStreamed]) owns its
// lifecycle: besides the snapshot it holds the operator tree it reads through,
// the context that cancels that tree's workers, and one unit of the engine's
// deferred-result quota. release closes the tree before it ends the snapshot,
// so no read can follow the snapshot's release. A streamed read charges no
// engine-wide memory — its rows are not retained — so the lifecycle carries no
// memory charge (docs/design-statement-lifecycle.md Part D).

import (
	"context"
	"io"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/readfail"
)

// stmtLife owns, or borrows, one statement's read snapshot.
//
// The zero value with g set holds no snapshot. It is a value type so that the
// read path, which keeps it on its stack, pays no allocation for it.
//
// stmtLife is NOT safe for concurrent use: it belongs to the goroutine running
// the statement.
type stmtLife struct {
	g *lpg.Graph[string, float64]
	// snap is the statement's read instant. It may be nil when versioning is
	// disarmed, which [lpg.Graph.BeginRead] reports as a nil snapshot.
	snap *lpg.Snapshot
	// owns reports that release must end snap: false for a snapshot borrowed
	// from an explicit read transaction, which releases it itself.
	owns bool
	// released makes release idempotent.
	released bool
	// pv is the paged read seam of the view the statement's reads go
	// through, nil on the in-memory engine (task 3458). The paged
	// materialisers record read failures on it ([exec.PagedSource.PagedReadFailed])
	// instead of returning them; check surfaces the first one.
	pv exec.PagedSource
	// ctx is the context the statement's operators run under, set by the build:
	// the caller's, which also ends at the first read failure recorded on pv
	// (rmp #4065).
	ctx context.Context //nolint:containedctx // the statement's, for its lifetime

	// starts says which patterns start at their far end ([Engine.seekStarts]), when startsKnown
	// says that this was chosen before the build.
	starts      startChoice
	startsKnown bool

	// The three fields below are set only for a streamed Result.
	//
	// rs is the result set over the operator tree; release closes it, which
	// joins the tree's workers, before ending the snapshot.
	rs *exec.ResultSet
	// cancel cancels the context the operator tree runs under.
	cancel context.CancelFunc
	// quota is the engine's deferred-result counter, decremented on release.
	quota *atomic.Int64
	// mem is a streamed statement's memory account (rmp #3378), closed on
	// release after the operator tree, with memEntry the plan-cache entry that
	// learns its peak. nil when the statement is not accounted.
	mem      *memtrack.Stmt
	memEntry *planCacheEntry
	// open gives the row in hand of a streamed result an account, nil when nothing bounds
	// it, and nodes builds the nodes that row holds, nil until there is one.
	open  memoryOpener
	nodes *streamedNodes
	// chunks are the rows the Result has read ahead, nil when it reads row by row.
	chunks *streamChunks
	// rows and bytes are those that the streamed Result has given out ([Result.life]).
	rows, bytes int64
	// tree is the kept tree that the statement runs, nil when it was built for this execution
	// alone (read_tree.go), and ended that a streamed Result has given out its last row and
	// nothing failed.
	tree  *readTree
	ended bool
	// declined is the selection whose seek the cost gate has declined for this execution.
	declined *ir.Selection
}

// own makes l the owner of snap, which l releases.
func (l *stmtLife) own(snap *lpg.Snapshot) {
	l.snap, l.owns, l.released = snap, true, false
}

// borrow points l at snap without taking ownership; release leaves it open.
func (l *stmtLife) borrow(snap *lpg.Snapshot) {
	l.snap, l.owns, l.released = snap, false, false
}

// check validates every read made through the snapshot so far: nil proves they
// were exact, and [mvcc.ErrSnapshotTooOld] means the snapshot was revoked and the
// results must be discarded ([lpg.Graph.CheckSnapshot]). On the paged engine it
// also returns the first read failure recorded on the statement's view (an I/O
// or corruption error, a cancelled cursor, or a revoked snapshot), so a row
// whose reads failed is never delivered as exact.
func (l *stmtLife) check() error {
	if err := l.viewErr(); err != nil {
		return err
	}
	return l.g.CheckSnapshot(l.snap)
}

// checkHandover is [stmtLife.check] for rows that were read through l and that another
// snapshot is about to go on with. The caller has opened that snapshot before.
//
// The rows name entities by id, and an id is given to a new entity once no snapshot holds the
// deleted one. While l is not revoked, it holds every entity it saw. So when it is found
// unrevoked after the other snapshot was opened, no id of its rows had a new owner by then, and
// the other snapshot does not see an owner that came later. A check made before the other
// snapshot is open proves nothing about the time between the two (rmp #4075).
//
// The rows after `CALL { … } IN TRANSACTIONS` also name entities that l never saw, because its
// batches created them. The check covers those too: l is older than the batches, so while it is
// not revoked it holds back every deletion made since, and no id is freed by one.
func (l *stmtLife) checkHandover() error { return l.check() }

// viewErr returns the first read failure recorded on the statement's view, or nil.
func (l *stmtLife) viewErr() error {
	if v, ok := l.pv.(pagedViewErr); ok {
		return v.Err()
	}
	return nil
}

// endAtReadFailure returns ctx for a statement that reads through ps: its error is also the
// first read failure recorded on ps, so the operators and the expressions of the statement end
// there (rmp #4065). room holds the context.
func endAtReadFailure(ctx context.Context, ps exec.PagedSource, room *readfail.Statement) context.Context {
	v, _ := ps.(readfail.Source)
	return room.Bind(ctx, v)
}

// pagedViewErr is the failure report of a paged read view
// (graph/lpg/paged ReadView.Err): the first read failure recorded on it.
type pagedViewErr interface {
	Err() error
}

// release ends an owned snapshot, exactly once. Releasing a borrowed snapshot,
// or releasing twice, does nothing.
func (l *stmtLife) release() {
	if l.released {
		return
	}
	l.released = true
	if l.cancel != nil {
		l.cancel()
	}
	closed := l.rs != nil && l.closeTree()
	if l.nodes != nil {
		l.nodes.mem.close()
	}
	if l.chunks != nil {
		l.chunks.drop()
	}
	if l.tree != nil {
		l.nodes = nil // it holds the context of the tree
		l.endTree(l.ended && closed)
	}
	if l.mem != nil {
		endStmtMemory(l.memEntry, l.mem)
		l.mem = nil
	}
	if l.owns {
		l.g.EndRead(l.snap)
	}
	if l.quota != nil {
		l.quota.Add(-1)
	}
}

// closeTree closes the streamed operator tree. A tree whose iteration ended in
// a panic may panic again as it closes; that second panic is dropped, because
// the first one is already the iteration's error and the snapshot must still be
// released.
// It reports whether the tree closed without an error.
func (l *stmtLife) closeTree() (clean bool) {
	defer func() { _ = recover() }()
	return l.rs.Close() == nil // the tree's error, if any, is already on the ResultSet
}

// runMaterialised runs the operator tree op and returns its Result, drained. A
// panic below it — a function of the host, an operator — leaves here with the
// tree closed and what the Result charged engine-wide returned, so nothing of the
// statement stays open when the caller ends its snapshot or its transaction
// (rmp #4016). The caller recovers the panic. fresh is nil for a reading statement
// and mem for one that is not accounted: its rows get an account once they are many.
func (e *Engine) runMaterialised(ctx context.Context, op exec.Operator, cols []string, maxRows, maxBytes int64, mem *memtrack.Stmt, fresh *freshReader) *Result {
	if e.treeForTest != nil {
		op = e.treeForTest(op)
	}
	rs := exec.Run(ctx, op, cols)
	var open io.Closer = rs
	ended := false
	defer func() { closeUnlessEnded(open, &ended) }()
	r := newResultWithLimit(rs, cols, maxRows, maxBytes)
	open = r // closes the tree too
	r.globalMem = e.globalMem
	r.mem.Bind(mem)
	if mem == nil && e.memPool != nil {
		r.late = listMemory{ctx: ctx, open: (*poolMemory)(e)}
		defer r.late.close()
	}
	r.materializeFresh(ctx, fresh)
	r.guard(e)
	ended = true
	return r
}

// closeUnlessEnded, deferred, closes c unless its use ended as it should. It serves
// a call that may be left by a panic: a second panic, by Close, is dropped, so that
// it does not hide the first. The error of Close is dropped too, because the failure
// that ended the use is the one reported.
func closeUnlessEnded(c io.Closer, ended *bool) {
	if *ended {
		return
	}
	defer func() { _ = recover() }()
	_ = c.Close()
}
