// Package store provides the composed open and teardown of a WAL-backed
// store. [Open] / [OpenCtx] run the one correct reopen sequence (recovery, the
// clean gate, the WAL open, and the transactional store built from the
// recovery result); [DB] bundles the durability pieces — a [wal.Writer] and an
// optional background [checkpoint.Checkpointer] — and closes them in the single
// crash-safe order.
//
// # Why a composed Open exists
//
// Reopening a directory by hand is four steps (recovery, the clean gate,
// wal.Open, building the store from the recovery result), and every step
// carries state the next one must not drop: the recovered transaction
// sequence, the replay op cap, the codecs, and the schema. rmp #2522 measured
// that every hand-written reopen in the module dropped the sequence. [Open]
// performs the sequence once, so recovered state cannot be dropped by
// omission. See docs/persistence.md ("Composed open").
//
// # Why a composed Close exists
//
// The persistence pieces each have their own lifecycle method ([wal.Writer.Close],
// [checkpoint.Checkpointer.Stop]), but closing them in the wrong order is a
// silent correctness bug: if the WAL is closed BEFORE the checkpoint goroutine
// is stopped, the still-running checkpoint loop calls [wal.Writer.Sync] /
// [wal.Writer.Truncate] on a closed writer, those calls return
// [wal.ErrWriterClosed], and the error is swallowed into the checkpointer's
// [checkpoint.Stats.LastError] rather than surfaced to the caller — and the
// goroutine keeps running past the process's shutdown intent until its own
// ticker happens to observe a stop signal. [DB.Close] performs the one correct
// order so every embedder gets it right without re-deriving it.
//
// # Teardown order
//
// [DB.Close] runs these steps, each idempotent and safe under a concurrent
// second [DB.Close]:
//
//  1. Optionally take a FINAL checkpoint (best-effort) while the checkpoint
//     loop is still alive, so a clean shutdown leaves the smallest possible
//     WAL tail to replay on the next open. Enabled with [WithFinalCheckpoint];
//     off by default. It must run BEFORE step 2 because once the loop is
//     stopped a checkpoint can no longer be requested
//     ([checkpoint.ErrCheckpointerStopped]).
//  2. Stop the checkpoint goroutine ([checkpoint.Checkpointer.Stop]). After
//     this returns the loop is gone, so no later WAL call can race the close.
//  3. Close the WAL ([wal.Writer.Close]), flushing and fsyncing any buffered
//     tail first.
//
// Stopping the checkpointer before closing the WAL is the invariant: it
// guarantees the checkpoint loop can never touch a closed WAL, so
// [wal.ErrWriterClosed] is never produced on the shutdown path and the
// goroutine never outlives the process's intent.
//
// # Quiescing writers
//
// A [txn.Store] transaction is a registered writer from Begin until
// Commit/Rollback, and a [cypher.Engine] write registers for the statement.
// Registration does not exclude other writers — since rmp #2306 concurrency
// control is MVCC alone — but it is exactly what a quiesce drains. [DB.Close] called concurrently with an in-flight commit would
// otherwise race [wal.Writer.Close] (flush + fsync + refuse appends) against
// the commit's append/sync, risking a transaction whose frames were flushed
// durable by Close while its Commit returned an error — in-memory/durable
// divergence at shutdown. Wire [WithQuiesce] with
// [txn.Store.RunUnderCommitLock] so step 3 (the WAL close) runs while holding
// the store's commit lock: the in-flight commit finishes first, and any commit
// that starts afterwards gets a clean [wal.ErrWriterClosed].
//
// Without [WithQuiesce], [DB.Close] does NOT drain in-flight transactions and
// the embedder is responsible for stopping new writes and letting the active
// one finish before calling Close (a Bolt server does this by draining its
// connections in [bolt/server.Server.Shutdown] before tearing down the DB).
// See docs/persistence.md ("Composed shutdown").
//
// # The paged engine
//
// A store in the paged format (storage format v1, sprint 382) is opened by
// [OpenPagedCtx], or by [OpenCtx], whose format gate selects the engine; the
// current engine keeps opening every other directory until it is retired
// (D16a). A paged [DB] owns the paged engine, whose Close runs the shutdown
// order of storage format §15.8 (see [DB.CloseCtx]).
package store

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// DB satisfies io.Closer so it drops straight into any generic owner that
// closes an io.Closer on shutdown (e.g. bolt/server.Options.Closer).
var _ io.Closer = (*DB)(nil)

// Checkpointer is the behavioural view of a background checkpointer that a
// [DB] needs to tear it down: stop its goroutine and (for the optional final
// checkpoint) trigger one last fold. A *[checkpoint.Checkpointer] satisfies it,
// so [DB] need not be generic over the checkpointer's key/weight type
// parameters merely to own it. The interface is exported so [WithCheckpointer]
// has a named, documented parameter type rather than an opaque one.
type Checkpointer interface {
	// Stop signals the checkpoint goroutine to exit and blocks until it has.
	// It must be idempotent.
	Stop()
	// TriggerCtx requests one checkpoint and blocks until it completes,
	// honouring ctx. It returns a non-nil error once the loop has stopped
	// (e.g. [checkpoint.ErrCheckpointerStopped]); [DB] treats that as benign.
	TriggerCtx(ctx context.Context) error
}

// DB is a composed owner of a WAL-backed store's durability pieces — the WAL
// writer and an optional background checkpointer — that closes them in the one
// crash-safe order (see the package documentation). It does not own the
// in-memory graph or the [txn.Store]/[cypher.Engine] driving it: those carry
// no goroutine or file handle of their own and need no teardown.
//
// To reopen an existing directory, use [Open] / [OpenCtx]: the returned
// [Opened] embeds a DB with the store's commit lock already wired as the
// quiesce. To assemble the pieces by hand (for example over a fresh graph),
// construct a DB with [New] after wiring the WAL, store, engine, and (if used)
// the checkpointer; hand the DB to whatever owns the shutdown
// sequence (e.g. a [bolt/server.Server] via [bolt/server.Options.Closer]) and
// call [DB.Close] exactly where you would otherwise have hand-written
// "stop the checkpointer, then close the WAL".
//
// Concurrency: [DB.Close] is safe to call from any number of goroutines and
// any number of times; the underlying work runs once and every caller observes
// the same result.
//
// Memory during growth: while nodes are being added to the in-memory
// [lpg.Graph] behind a store, resident memory can peak at up to about 1.35× the level it settles to once the load ends and
// the garbage collector has run (measured 1.19–1.33 for 250,000 to 6,000,000
// nodes on darwin/arm64 with go1.27 and default GOGC; other platforms and Go
// releases were not measured). A memory-capped deployment (for example a
// container) should set GOMEMLIMIT with at least 1.2× headroom over the
// expected live heap; at that headroom the measured peak fell by 13–17%. See
// docs/benchmarks/node-growth-peak-2026-11-23.md.
type DB struct {
	cp       Checkpointer // nil when the DB owns no checkpointer
	closeErr error
	// closeFn, set for a paged store, runs the paged engine's whole
	// shutdown (storage format §15.8) in place of steps 1 to 3.
	closeFn        func(context.Context) error
	wal            *wal.Writer
	quiesce        func(func() error) error // nil when the embedder quiesces writers itself
	closeOnce      sync.Once
	closeErrSetter sync.Mutex // guards closeErr publication for the racing-caller path
	finalCheckpt   bool
}

// Option customises a [DB] at construction. Options are applied in order by
// [New].
type Option func(*DB)

// WithCheckpointer makes the DB own the background checkpointer cp and stop it
// (before the WAL is closed) on [DB.Close]. Pass the same *[checkpoint.Checkpointer]
// that was [checkpoint.Checkpointer.Start]ed for this store. When omitted the
// DB owns no checkpointer and [DB.Close] closes only the WAL.
//
// A nil checkpointer is ignored (the DB keeps owning no checkpointer), so a
// caller can pass a possibly-nil checkpointer without a guard.
func WithCheckpointer(cp Checkpointer) Option {
	return func(d *DB) {
		if cp != nil {
			d.cp = cp
		}
	}
}

// WithQuiesce supplies a callback that [DB.Close] uses to drain in-flight
// writers before closing the WAL: step 3 of the teardown runs the WAL close
// inside fn, so an in-flight [txn.Tx.Commit]/[txn.Tx.CommitWALOnly] finishes
// (or a pending one starts and finishes) before the writer is flushed and
// closed, and no commit can interleave between the flush and the close. Pass
// [txn.Store.RunUnderCommitLock] — the store's single-writer commit lock is
// exactly the mutual exclusion required. Any commit that begins after the
// close releases the lock receives [wal.ErrWriterClosed], the correct error
// for post-close calls.
//
// Holding the lock across the WAL close is safe: [wal.Writer.Close] is a
// short flush+fsync+close sequence, and fn must not begin a transaction on
// the same store (see [txn.Store.RunUnderCommitLock]; the DB only ever passes
// the WAL close as fn, which opens no transaction).
//
// Without this option [DB.Close] does not quiesce writers — safe only when
// the embedder guarantees no concurrent commits at shutdown. A nil fn is
// ignored (the DB keeps not quiescing), so a caller can pass a possibly-nil
// callback without a guard.
func WithQuiesce(fn func(func() error) error) Option {
	return func(d *DB) {
		if fn != nil {
			d.quiesce = fn
		}
	}
}

// WithFinalCheckpoint makes [DB.Close] take one best-effort checkpoint, while
// the checkpoint loop is still alive, before stopping it — so a clean shutdown
// folds the WAL tail into the snapshot and the next open replays the minimum.
// It has no effect unless the DB also owns a checkpointer ([WithCheckpointer]).
//
// The final checkpoint is best-effort: its error (including a benign
// [checkpoint.ErrCheckpointerStopped] if the loop has already exited) does NOT
// fail [DB.Close]; only the WAL-close error is returned, because durability of
// already-committed transactions does not depend on the final checkpoint
// running. Off by default to keep Close cheap and side-effect-free for callers
// that do not need a compacted shutdown.
func WithFinalCheckpoint() Option {
	return func(d *DB) { d.finalCheckpt = true }
}

// New returns a composed [DB] that owns wal and, when [WithCheckpointer] is
// supplied, the background checkpointer, and closes them in the crash-safe
// order on [DB.Close]. wal must not be nil.
//
// Typical wiring (string-keyed, WAL + engine + checkpointer):
//
//	wlog, _ := wal.Open(walPath)
//	st := txn.NewStoreWithOptions[string, float64](g, wlog, txn.Options[string, float64]{
//		Codec:       txn.NewStringCodec(),
//		WeightCodec: txn.NewFloat64WeightCodec(),
//	})
//	eng := cypher.NewEngineWithStore(st)
//	cp := checkpoint.New(cfg, g, wlog, &unusedMu,
//		checkpoint.WithCommitSerialiser[string, float64](st.RunUnderCommitLock),
//		checkpoint.WithMapperCodec[string, float64](st.Codec()),
//		checkpoint.WithWeightCodec[string, float64](st.WeightCodec()),
//		checkpoint.WithConstraintSpecs[string, float64](eng.ConstraintSpecsForSnapshot),
//		checkpoint.WithIndexSpecs[string, float64](eng.IndexSpecsForSnapshot))
//	cp.Start(ctx)
//	db := store.New(wlog,
//		store.WithCheckpointer(cp),
//		store.WithFinalCheckpoint(),
//		store.WithQuiesce(st.RunUnderCommitLock))
//	defer db.Close() // or db.CloseCtx(ctx) to bound the final checkpoint
//
// The WeightCodec is NOT optional in this wiring, and this recipe used to omit
// it by calling [txn.NewStoreWithCodec] (rmp #2747). A store without one makes
// [txn.Tx.AddEdgeWithHandle] refuse EVERY edge, whatever its weight, and that
// is the call the Cypher engine's relationship path uses — so every CREATE of a
// relationship was durably lost while the commit was acknowledged.
// [checkpoint.WithWeightCodec] would also have been handed a nil codec here.
func New(w *wal.Writer, opts ...Option) *DB {
	d := &DB{wal: w}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// Close tears the store's durability pieces down (see [DB.CloseCtx]) using a
// background context, so the optional final checkpoint runs unbounded. It is
// the [io.Closer] implementation, which is why its signature carries no
// context: this is the method a generic owner such as
// [bolt/server.Options.Closer] (an [io.Closer]) calls. Callers that want to
// bound the final checkpoint with a deadline call [DB.CloseCtx] directly.
func (d *DB) Close() error {
	return d.CloseCtx(context.Background())
}

// CloseCtx tears the store's durability pieces down in the single crash-safe
// order and returns the first error that matters for durability — the WAL
// close error.
//
// The order (see the package documentation):
//
//  1. If [WithFinalCheckpoint] is set and a checkpointer is owned, take one
//     best-effort final checkpoint, honouring ctx, while the loop is alive.
//     Its error is intentionally discarded.
//  2. Stop the checkpoint goroutine, if any, so it can no longer touch the WAL.
//  3. Close the WAL.
//
// CloseCtx is idempotent and safe under concurrent callers: the teardown runs
// exactly once (guarded by a [sync.Once]); a second or racing call (including a
// later [DB.Close]) returns the same error the first run produced, never a
// spurious [wal.ErrWriterClosed] from a double WAL close.
//
// ctx bounds only the optional final checkpoint (step 1); steps 2 and 3 run to
// completion regardless of ctx so the goroutine is always joined and the WAL
// always closed — abandoning them on ctx cancellation would reintroduce the
// goroutine/file-handle leak this type exists to prevent.
//
// # A paged store
//
// On a paged store ([Opened.IsPaged]) a checkpointer supplied with
// [WithCheckpointer] is stopped first, then the paged engine's shutdown runs
// in the order of storage format §15.8: new transactions are refused; Close
// waits, bounded by ctx, until no reader or writer remains registered; the
// metrics publisher, the prefetcher, purge and the rollback pool stop
// (pending rollbacks stay ABORTING for the next open); the id allocators
// return their unused extents; the page reclaimer stops; the final checkpoint
// writes back every dirty page, fsyncs the data files and records the redo
// position; then the evictor stops and the pager, the page cache, the data
// files and the WAL are closed. ctx bounds the wait and the final checkpoint;
// the goroutines are always stopped and the files always closed. When ctx
// expires before the transactions left, the error reports it and the final
// checkpoint is skipped by ctx, so the next open recovers from the WAL.
func (d *DB) CloseCtx(ctx context.Context) error {
	defer metrics.Time("store.DB.Close").Stop()
	d.closeOnce.Do(func() {
		err := d.closeOnce0(ctx)
		d.closeErrSetter.Lock()
		d.closeErr = err
		d.closeErrSetter.Unlock()
		if err != nil {
			metrics.IncCounter("store.DB.Close.errors", 1)
		}
	})
	d.closeErrSetter.Lock()
	defer d.closeErrSetter.Unlock()
	return d.closeErr
}

// closeOnce0 runs the teardown body exactly once under the sync.Once.
func (d *DB) closeOnce0(ctx context.Context) error {
	// Step 1: optional best-effort final checkpoint, BEFORE the loop is
	// stopped (a stopped loop rejects the request with ErrCheckpointerStopped).
	// Its error never fails Close: already-committed transactions are durable
	// in the WAL regardless of whether this compaction runs.
	if d.finalCheckpt && d.cp != nil {
		if cpErr := d.cp.TriggerCtx(ctx); cpErr != nil &&
			!errors.Is(cpErr, context.Canceled) &&
			!errors.Is(cpErr, context.DeadlineExceeded) {
			// A non-context error (or ErrCheckpointerStopped) is surfaced only
			// as a metric, not returned, so a flaky final checkpoint can never
			// block or fail a shutdown that has already secured durability.
			metrics.IncCounter("store.DB.Close.finalCheckpointErrors", 1)
		}
	}
	// Step 2: stop the checkpoint goroutine so it can no longer Sync/Truncate
	// the WAL. This MUST precede the WAL close — the whole reason the type
	// exists. Stop blocks until the goroutine has exited, so once it returns
	// no WAL call can race the close below.
	if d.cp != nil {
		d.cp.Stop()
	}
	if d.closeFn != nil {
		// A paged store: its engine owns the WAL and the whole shutdown order.
		return d.closeFn(ctx)
	}
	// Step 3: close the WAL. Now that the loop is gone the only remaining
	// writers are in-flight transactions; when a quiesce callback is wired
	// ([WithQuiesce] with [txn.Store.RunUnderCommitLock]) hold the store's
	// commit lock around the close so any in-flight CommitWALOnly/appendAndSync
	// finishes before we flush+close the fd, and no new commit can start
	// between the flush and the close. A commit that starts after we release
	// (having closed the WAL) gets wal.ErrWriterClosed — the correct error for
	// post-close calls. Without the callback this is the last access to the
	// writer only when the embedder guarantees no concurrent commits, so
	// ErrWriterClosed can only arise from a genuine double-close by the
	// embedder (which the sync.Once already prevents for DB.Close itself).
	if d.wal == nil {
		// A read-only [Opened] owns no WAL ([Options.AllowUnclean]); there is
		// nothing to flush or close. [New] never builds a DB without one.
		return nil
	}
	if d.quiesce != nil {
		return d.quiesce(func() error {
			return d.wal.Close()
		})
	}
	return d.wal.Close()
}
