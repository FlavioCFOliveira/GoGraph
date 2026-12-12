package txn

// paged.go — a Store over the paged storage engine (task 3445, D16a).
//
// A paged store keeps the whole public surface of [Store] and [Tx] — Begin,
// the mutators, Commit, Rollback, RunUnderCommitLock — and its buffering of
// [Op] values. Only the commit differs: instead of applying the buffer to the
// in-memory graph and logging user-key ops (WAL v2–v4), [Tx.CommitCtx] hands the
// buffer to a [PagedBackend], which applies it through one storage
// transaction of the paged engine and commits that transaction (format §15.4:
// page records appended at modification time, commit timestamp allocated
// before the fsync, COMMIT record, SyncGroup, publication). No page is touched
// before Commit, so [Tx.Rollback] only drops the buffer.
//
// The backend is an interface because store/txn cannot import the paged
// engine: graph/lpg/paged imports this package (Codec, WeightCodec) directly
// and through store/record. store/txn/pagedcommit implements it.

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ErrNotSupportedByPagedStore reports an operation a paged-engine store
// refuses: [Tx.CommitWALOnly] (the paged engine has no WAL-only commit), and
// the ops a [PagedBackend] cannot express on the paged record model. Nothing is
// written when it is returned.
var ErrNotSupportedByPagedStore = errors.New("txn: operation not supported by a paged-engine store")

// errNilPagedBackend reports a [NewPagedStore] call without a backend.
var errNilPagedBackend = errors.New("txn: paged store needs a backend")

// errNilCodec reports a [NewPagedStore] call without a node codec.
var errNilCodec = errors.New("txn: paged store needs a node codec")

// localHandleBit marks an edge handle minted by a transaction of a paged
// store ([Tx.AddEdge]). The paged engine identifies a relationship by its
// record id, which a transaction learns only when the relationship is
// created at commit; until then the transaction names it with a local
// handle. Relationship-record ids never reach bit 63, so a local handle never
// equals an existing relationship's id.
const localHandleBit uint64 = 1 << 63

// PagedBackend is the paged storage engine a paged [Store] commits through.
//
// CommitOps applies ops, in order, through one storage transaction and
// commits it: it returns nil only once the transaction's COMMIT record is
// durable and the transaction is visible, and on any error the transaction's
// writes are undone and nothing of it is visible. A first-updater-wins
// conflict is returned as an error wrapping
// [graph/mvcc.ErrSerializationConflict] after the backend's own bounded wait.
// An edge handle in ops is either the record id of an existing relationship
// or the handle of an [OpAddEdgeH] earlier in ops. CommitOps must not retain
// ops after it returns. Ops it cannot express are refused with an error
// wrapping [ErrNotSupportedByPagedStore].
//
// Implementations must be safe for concurrent use: every committing
// transaction of the store calls CommitOps from its own goroutine.
type PagedBackend[N comparable, W any] interface {
	CommitOps(ctx context.Context, ops []Op[N, W]) error
}

// NewPagedStore returns a Store whose transactions commit through backend
// (the paged engine) instead of the in-memory graph and the user-key WAL. g
// is the [lpg.Graph] the store reports through [Store.Graph] — the paged
// graph's lpg skeleton, which carries its backend — and validates property
// values with; it may be nil. opts.Codec is required; opts.WeightCodec may be
// nil (then [Tx.AddEdge] refuses a non-zero weight with [ErrNoWeightCodec]);
// opts.ResumeTxnSeq is ignored, because a paged store mints no transaction
// sequence. maxTxnOps follows the convention of [NewStoreWithOptionsCapped].
//
// A paged store has no WAL writer of its own and no node-id reservation
// annex: ids come from the paged engine's dense allocators, and durability is
// the backend's. [Store.Close] is a no-op on it.
//
// The returned Store is safe for concurrent use as any [Store] is.
func NewPagedStore[N comparable, W any](g *lpg.Graph[N, W], backend PagedBackend[N, W], opts Options[N, W], maxTxnOps int) (*Store[N, W], error) {
	defer metrics.Time("store.txn.NewPagedStore").Stop()
	if backend == nil {
		return nil, errNilPagedBackend
	}
	if opts.Codec == nil {
		return nil, errNilCodec
	}
	s := &Store[N, W]{
		g:         g,
		codec:     opts.Codec,
		wcodec:    opts.WeightCodec,
		maxTxnOps: resolveMaxTxnOps(maxTxnOps),
		paged:     backend,
	}
	s.applyWaiters = make(map[uint64]chan struct{})
	s.inflightCond = sync.NewCond(&s.inflightMu)
	return s, nil
}

// IsPaged reports whether the store commits through a [PagedBackend]
// ([NewPagedStore]). It is fixed at construction and safe from any goroutine.
func (s *Store[N, W]) IsPaged() bool { return s.paged != nil }

// nextEdgeHandle mints the handle [Tx.AddEdge] records: from the graph's
// monotone counter on an in-memory store, a transaction-local handle
// ([localHandleBit]) on a paged store.
func (t *Tx[N, W]) nextEdgeHandle() uint64 {
	if t.store.paged != nil {
		t.localHandles++
		return localHandleBit | t.localHandles
	}
	return t.store.g.NextEdgeHandle()
}

// commitPaged is the commit of a paged store: refuse an over-cap buffer, then
// hand the buffer to the backend, which applies and commits it as one storage
// transaction. The caller has marked nothing; the transaction ends here
// whatever the outcome, and the caller's deferred finishCommit releases the
// writer registration (no sequence is minted, so the apply gate owes
// nothing).
func (t *Tx[N, W]) commitPaged(ctx context.Context) error {
	t.markFinished()
	if len(t.ops) == 0 {
		return nil
	}
	if t.store.maxTxnOps > 0 && len(t.ops) > t.store.maxTxnOps {
		metrics.IncCounter("store.txn.appendOnly.txnTooLarge", 1)
		return fmt.Errorf("%w: %d ops > cap %d", ErrTransactionTooLarge, len(t.ops), t.store.maxTxnOps)
	}
	err := t.store.paged.CommitOps(ctx, t.ops)
	clear(t.ops)
	t.ops = t.ops[:0]
	return err
}
