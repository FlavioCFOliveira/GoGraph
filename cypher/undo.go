package cypher

// undo.go — in-memory transaction-undo log for write queries.
//
// A Cypher write query applies its mutations to the live in-memory graph
// EAGERLY, row by row, inside the write visibility barrier
// ([lpg.Graph.ApplyAtomically]) so that later rows of the same statement read
// the writes of earlier rows. If the statement then errors or panics on a later
// row, the WAL transaction and the secondary-index buffer roll back, but the
// rows already applied to the in-memory graph would otherwise remain — an
// in-memory-vs-durable divergence that violates Atomicity: concurrent
// snapshot readers and the next query observe a partial transaction
// until the process restarts and recovery rebuilds the graph from the WAL.
//
// undoLog closes that gap. As each mutation is applied to the in-memory graph
// the mutator adapter records its inverse here; on a pipeline error or panic the
// executor replays the log in reverse, while the visibility barrier is still
// held, so no reader ever observes the partial transaction. On success the log
// is discarded without replaying.
//
// The log is owned by the per-statement mutator adapter. It is deliberately
// allocated lazily — a read query never opens one, and a write query allocates
// the backing slice only on its first recorded mutation — so the read hot path
// pays nothing. undoLog is NOT safe for concurrent use: a single physical
// operator tree owns exactly one adapter, and all recording happens on the
// executing goroutine under the write barrier.
//
// The design keeps the undo entries as closures captured against the underlying
// *lpg.Graph rather than a typed op enum, because (a) the set of invertible
// operations is small and stable, (b) each inverse needs a different pre-image
// (a prior property value, a captured edge weight, a label), and (c) the
// upcoming Bolt real-transaction work (multi-statement transactions that replay
// undo on ROLLBACK) can accumulate entries across statements by sharing one
// undoLog instance — no per-statement reset is required, only a single replay
// at rollback time.
//
// # The paged engine does not use it
//
// On a store-backed graph (graph/lpg/paged, sprint 382 task 3450) every write
// is an in-place stamped write of the storage transaction with its
// before-image in the transaction's undo pages, and a failed statement, a
// panic and Rollback abort that transaction (format §15.5). The paged write
// adapter (cypher/paged_mutator.go) records nothing here, and the paged
// statement paths (cypher/paged_write.go) never open an undoLog.

import (
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ErrUndoFailed is returned when the in-memory transaction-undo replay itself
// fails — an inverse operation panicked while rolling back a write query's
// eager mutations. It is the in-memory analogue of
// [txn.ErrCommittedNotApplied]: it signals that the graph may be left in a
// state that neither fully contains nor fully excludes the failed transaction,
// so the inconsistency is surfaced to the caller (and counted via metrics)
// rather than silently ignored. A WAL-backed store reconciles to the durable
// state on the next reopen; the in-memory engine has no such backstop, so the
// caller must treat the graph as suspect. Callers may match it with
// [errors.Is].
var ErrUndoFailed = errors.New("cypher: in-memory transaction undo failed; graph may be inconsistent until reopen")

// undoLog accumulates the inverse of every in-memory mutation a write query
// applies, so the executor can roll the live graph back on error or panic. The
// zero value is an empty, ready-to-use log; the backing slice is allocated on
// the first call to record.
type undoLog struct {
	// inverses holds one closure per recorded mutation, in application order.
	// replay runs them in reverse (LIFO) so dependent mutations unwind in the
	// correct order (e.g. a property set on a node is undone before the node
	// that carried it is tombstoned).
	inverses []func()
	// inline is the array inverses starts out on, so a statement that records a
	// handful of mutations allocates no slice at all.
	//
	// Measured (rmp #2339, -memprofilerate=1 over 200 000 commits of
	// BenchmarkWriteScaling/mem/writers=1): one `CREATE (n:Account {id: $id})`
	// records exactly three inverses — the node, its label, its property — and
	// growing the nil slice through capacities 1, 2 and 4 cost THREE mallocs and
	// 56 B on every commit, making undo.go:104 the single heaviest allocating
	// line on the write path. Four entries cover that shape and the
	// two-property one; past it append spills to the heap exactly as before, so
	// nothing is capped and no statement is refused.
	inline [4]func()
	// wtx is the write transaction whose work this log unwinds, installed by
	// [undoLog.bindTx] when the bracket opens (rmp #2320).
	//
	// replay needs it for ONE thing: to mark the transaction as unwinding for the
	// duration, so its own inverses are not refused by the write-write conflict
	// check. An undo has to run precisely when the transaction is doomed, and a
	// doomed transaction refuses further writes — so without this the rollback
	// silently applied nothing and the writes the statement had already made
	// stayed committed. See [lpg.WriteTx.EnterUndo] for the measurement.
	//
	// The zero value carries no transaction, which makes the bracket a no-op —
	// correct for a log built outside any bracket, as the tests do.
	wtx lpg.WriteTx
}

// bindTx installs the write transaction whose work this log unwinds. It is a
// no-op on a nil log, so callers thread an optional *undoLog without nil checks,
// exactly as record does.
func (u *undoLog) bindTx(wtx lpg.WriteTx) {
	if u == nil {
		return
	}
	u.wtx = wtx
}

// record appends inv as the inverse of a just-applied mutation. inv must be
// non-nil and must, when invoked, leave the in-memory graph exactly as it was
// immediately before the mutation this entry inverts. record is a no-op when
// the log is nil, which lets callers thread an optional *undoLog without nil
// checks at every call site (a nil log means "this adapter does not track
// undo", e.g. a read-only adapter).
func (u *undoLog) record(inv func()) {
	if u == nil {
		return
	}
	// Start on the inline array rather than on nil. Done here rather than at
	// construction because the zero undoLog must stay usable: callers build one
	// with &undoLog{} and the tests with a bare var, and neither runs an
	// initialiser.
	if u.inverses == nil {
		u.inverses = u.inline[:0]
	}
	u.inverses = append(u.inverses, inv)
}

// replay undoes every recorded mutation in reverse order and reports whether
// the rollback completed cleanly. After replay the log is emptied so a second
// call is a no-op (idempotent): the executor's error path and a defensive
// panic-path call must not double-apply inverses.
//
// Each inverse runs under its own recover guard. A panic in one inverse is
// logged with its stack, counted via the cypher.RunInTx.undo.errors metric, and
// does not stop the remaining inverses from running (best-effort rollback);
// replay then returns false so the caller surfaces [ErrUndoFailed]. The recover
// guard also guarantees replay never itself unwinds past the visibility
// barrier, which would leave visMu held forever.
func (u *undoLog) replay() (ok bool) {
	if u == nil || len(u.inverses) == 0 {
		return true
	}
	// Mark the transaction as unwinding for the whole replay, so its inverses are
	// judged as withdrawals of its own work rather than as new updates. Deferred
	// rather than cleared at the end of the loop so it is restored even if the
	// loop is left by a panic that escaped runUndo's guard.
	u.wtx.EnterUndo()
	defer u.wtx.ExitUndo()
	ok = true
	for i := len(u.inverses) - 1; i >= 0; i-- {
		inv := u.inverses[i]
		if inv == nil {
			continue
		}
		if !runUndo(inv) {
			ok = false
		}
	}
	// Empty the log so a repeat replay (error path followed by a defensive
	// panic-path call) is a clean no-op. The elements are zeroed BEFORE the
	// slice is dropped: since rmp #2339 the backing array is usually `inline`,
	// part of the undoLog itself, so nilling the header alone would leave every
	// inverse — and everything each closure captured — reachable for as long as
	// the log is. clear covers the spilled-to-heap case at no cost.
	clear(u.inverses)
	u.inverses = nil
	return ok
}

// runUndo invokes a single inverse under a recover guard, returning false when
// it panicked. The recovered panic is logged with a stack trace and counted; it
// is never re-raised, so one corrupt inverse cannot abort the rollback of the
// rest of the transaction or escape the visibility barrier.
func runUndo(inv func()) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			ok = false
			cmetrics.IncCounter("cypher.RunInTx.undo.errors", 1)
			slog.Default().Error("cypher: panic while undoing in-memory write-query mutation",
				slog.Any("panic", r),
				slog.String("stack", string(debug.Stack())))
		}
	}()
	inv()
	return true
}

// replayUndoOnPanic is the deferred in-barrier panic handler for a write
// query's ApplyAtomically closure. When a panic is in flight it replays the
// transaction-undo log — rolling the live in-memory graph back to its
// pre-statement state WHILE the visibility barrier (visMu) is still held by the
// enclosing [lpg.Graph.ApplyAtomically] frame — and then RE-RAISES the same
// panic value so the outer write-path recover ([recoverWriteQueryPanic]) still
// performs its WAL-transaction rollback and converts the panic to
// [ErrInternalPanic]. Replaying here, rather than after ApplyAtomically
// returns, is the whole point of #1282: the deferred visMu.Unlock lives in
// ApplyAtomically's frame and runs only once this closure has fully unwound, so
// a recover sited here observes the lock still held and no concurrent
// snapshot reader can ever see the partial transaction.
//
// When no panic is in flight it is a no-op, so the happy path is unaffected.
// undo may be nil (no mutations tracked); replay tolerates that.
func replayUndoOnPanic(undo *undoLog) {
	if r := recover(); r != nil {
		// Best-effort in-memory rollback; a failed inverse is logged and counted
		// inside replay. We re-raise regardless so the panic boundary still
		// deregisters the WAL writer — never leave it held.
		undo.replay()
		panic(r)
	}
}

// wrapUndoFailure combines a primary error with [ErrUndoFailed] so the caller
// can match either with errors.Is. cause is the error that triggered the
// rollback (the pipeline error, or the converted panic); the returned error
// reports that the rollback that followed also failed. When cause is nil — the
// panic path sets the primary error separately — it returns ErrUndoFailed
// alone, still wrapped for a consistent "cypher:" reading.
func wrapUndoFailure(cause error) error {
	if cause == nil {
		return fmt.Errorf("cypher: %w", ErrUndoFailed)
	}
	return fmt.Errorf("%w (additionally: %w)", cause, ErrUndoFailed)
}
