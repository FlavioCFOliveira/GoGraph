// Package store provides the composed open and teardown of a durable store.
// [Open] / [OpenCtx] open, or create, a store in the paged format (storage
// format v1, sprint 382) and refuse a store in the legacy snapshot + WAL
// format with a [*LegacyFormatError] naming cmd/gograph-migrate. [DB] owns
// what a store must close, and closes it in the single crash-safe order.
//
// # The paged store
//
// A [DB] returned inside an [Opened] owns the paged engine, whose Close runs
// the shutdown order of storage format §15.8 (see [DB.CloseCtx]). The engine
// runs its own fuzzy checkpointer; nothing is wired by the caller.
//
// # A DB over a bare WAL
//
// [New] builds a DB that owns only a [wal.Writer], for a caller that composes
// a WAL with a [txn.Store] by hand. Its Close closes the WAL, inside the
// quiesce callback when one is wired with [WithQuiesce].
//
// # Quiescing writers
//
// A [txn.Store] transaction is a registered writer from Begin until
// Commit/Rollback, and a [cypher.Engine] write registers for the statement.
// [DB.Close] called concurrently with an in-flight commit would otherwise race
// [wal.Writer.Close] (flush + fsync + refuse appends) against the commit's
// append/sync, risking a transaction whose frames were flushed durable by
// Close while its Commit returned an error. Wire [WithQuiesce] with
// [txn.Store.RunUnderCommitLock] so the WAL close runs while holding the
// store's commit lock: the in-flight commit finishes first, and any commit
// that starts afterwards gets a clean [wal.ErrWriterClosed]. Without
// [WithQuiesce], [DB.Close] does NOT drain in-flight transactions and the
// embedder is responsible for stopping new writes first (a Bolt server does
// this by draining its connections in [bolt/server.Server.Shutdown]).
package store

import (
	"context"
	"io"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// DB satisfies io.Closer so it drops straight into any generic owner that
// closes an io.Closer on shutdown (e.g. bolt/server.Options.Closer).
var _ io.Closer = (*DB)(nil)

// DB is the composed owner of a store's durability pieces: the paged engine
// of an [Opened], or the bare [wal.Writer] given to [New]. It closes them in
// the one crash-safe order (see the package documentation). It does not own
// a [txn.Store] or [cypher.Engine] driving it.
//
// Concurrency: [DB.Close] is safe to call from any number of goroutines and
// any number of times; the underlying work runs once and every caller observes
// the same result.
type DB struct {
	closeErr error
	// closeFn, set for a paged store, runs the paged engine's whole
	// shutdown (storage format §15.8) in place of the WAL close.
	closeFn        func(context.Context) error
	wal            *wal.Writer
	quiesce        func(func() error) error // nil when the embedder quiesces writers itself
	closeOnce      sync.Once
	closeErrSetter sync.Mutex // guards closeErr publication for the racing-caller path
}

// Option customises a [DB] at construction. Options are applied in order by
// [New].
type Option func(*DB)

// WithQuiesce supplies a callback that [DB.Close] uses to drain in-flight
// writers before closing the WAL: the teardown runs the WAL close inside fn, so an in-flight [txn.Tx.Commit]/[txn.Tx.CommitWALOnly] finishes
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

// New returns a composed [DB] that owns the WAL writer w and closes it on
// [DB.Close], inside the [WithQuiesce] callback when one is supplied. w must
// not be nil.
//
//	wlog, _ := wal.Open(walPath)
//	st := txn.NewStoreWithOptions[string, float64](g, wlog, txn.Options[string, float64]{
//		Codec:       txn.NewStringCodec(),
//		WeightCodec: txn.NewFloat64WeightCodec(),
//	})
//	db := store.New(wlog, store.WithQuiesce(st.RunUnderCommitLock))
//	defer db.Close()
func New(w *wal.Writer, opts ...Option) *DB {
	d := &DB{wal: w}
	for _, opt := range opts {
		opt(d)
	}
	return d
}

// Close tears the store's durability pieces down (see [DB.CloseCtx]) using a
// background context. It is the [io.Closer] implementation, which is why its
// signature carries no context: this is the method a generic owner such as
// [bolt/server.Options.Closer] (an [io.Closer]) calls. Callers that want to
// bound the paged engine's shutdown call [DB.CloseCtx] directly.
func (d *DB) Close() error {
	return d.CloseCtx(context.Background())
}

// CloseCtx tears the store's durability pieces down in the single crash-safe
// order and returns the error that matters for durability.
//
// CloseCtx is idempotent and safe under concurrent callers: the teardown runs
// exactly once (guarded by a [sync.Once]); a second or racing call (including a
// later [DB.Close]) returns the same error the first run produced, never a
// spurious [wal.ErrWriterClosed] from a double WAL close.
//
// # A DB over a bare WAL
//
// The WAL is closed (flushed and fsynced first), inside the [WithQuiesce]
// callback when one is wired. ctx is not consulted: the WAL is always closed.
//
// # A paged store
//
// On a paged store the paged engine's shutdown runs in the order of storage format §15.8: new transactions are refused; Close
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
	if d.closeFn != nil {
		// A paged store: its engine owns the WAL and the whole shutdown order.
		return d.closeFn(ctx)
	}
	if d.wal == nil {
		return nil
	}
	// Hold the quiesce (the store's commit lock) around the close when one is
	// wired, so an in-flight commit finishes before the flush and close, and a
	// commit that starts afterwards gets wal.ErrWriterClosed.
	if d.quiesce != nil {
		return d.quiesce(func() error {
			return d.wal.Close()
		})
	}
	return d.wal.Close()
}
