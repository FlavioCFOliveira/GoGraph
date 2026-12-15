package store

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// walFileName is the WAL's file name inside a store directory. It is the name
// [recovery.Open] replays, so [Open] appends to exactly the file it recovered.
const walFileName = "wal"

// ErrUncleanRecovery is returned by [Open] and [OpenCtx], wrapped in an
// [*UncleanRecoveryError], when recovery of the directory did not complete
// cleanly ([recovery.Result.IsClean] reported false). Test for it with
// errors.Is.
var ErrUncleanRecovery = errors.New("store: recovery did not complete cleanly; refusing to append to the WAL")

// ErrReadOnlyStore is returned by every commit that would write through a
// store opened read-only ([Options.AllowUnclean] on a recovery that was not
// clean): the [txn.Tx] commit methods, and therefore every write through a
// Cypher engine built over it. It is the same value as [txn.ErrReadOnlyStore],
// so errors.Is matches either.
var ErrReadOnlyStore = txn.ErrReadOnlyStore

// UncleanRecoveryError reports that [Open] refused a directory whose recovery
// did not complete cleanly. It wraps both [ErrUncleanRecovery] and the
// recovery's [recovery.Result.TailErr], so errors.Is matches the refusal and
// the specific corruption sentinel (for example [wal.ErrCRCMismatch] or
// [recovery.ErrCommittedTxnCorruptOp]).
//
// Result is the recovery that was refused. Its graph holds the committed
// prefix and is provided for diagnostics only; no WAL writer was opened, so
// nothing was appended and the directory is byte-for-byte as recovery left it.
//
// Concurrency: an UncleanRecoveryError is read-only once returned and safe for
// concurrent reads; Result.Graph follows the [lpg.Graph] contract.
type UncleanRecoveryError[N comparable, W any] struct {
	// Dir is the directory that was refused.
	Dir string
	// TailErr is the recovery's [recovery.Result.TailErr].
	TailErr error
	// Result is the refused recovery, for diagnostics.
	Result recovery.Result[N, W]
}

// Error implements error.
func (e *UncleanRecoveryError[N, W]) Error() string {
	return fmt.Sprintf("store: open %q: %v: %v", e.Dir, ErrUncleanRecovery, e.TailErr)
}

// Unwrap returns [ErrUncleanRecovery] and the recovery's TailErr, so errors.Is
// matches either.
func (e *UncleanRecoveryError[N, W]) Unwrap() []error {
	return []error{ErrUncleanRecovery, e.TailErr}
}

// Options configures [Open] and [OpenCtx]. It is a plain configuration value:
// populate it before the call and do not mutate it while the call is in
// flight.
type Options[N comparable, W any] struct {
	// Codec serialises node identifiers. It must not be nil, and it must be the
	// codec the directory was written with: it is used both to replay the WAL
	// and to encode every later append, so recovery and the store cannot
	// disagree.
	Codec txn.Codec[N]
	// WeightCodec serialises edge weights. It must mirror the producer that
	// wrote the directory: non-nil for a weight-codec store, nil for a
	// codec-only store. It is used for both replay and appends.
	WeightCodec txn.WeightCodec[W]
	// ReplayMaxTxnOps bounds the ops recovery buffers for one transaction
	// ([recovery.Options.MaxTxnOps]): 0 selects [txn.DefaultMaxTxnOps],
	// [txn.MaxTxnOpsUnlimited] disables the bound, any other positive value is
	// the bound verbatim.
	ReplayMaxTxnOps int
	// MaxTxnOps is the producer's per-transaction op cap, in the same
	// convention. It is clamped down to the replay bound by
	// [recovery.Result.NewStoreCapped], so the reopened store can never commit
	// a transaction its own next recovery would refuse.
	MaxTxnOps int
	// ResumeTxnSeq is an optional caller floor for the transaction sequence.
	// It is ratcheted with the recovered [recovery.Result.MaxTxnSeq] and never
	// lowers it; leave it 0 unless a floor is required for another reason.
	ResumeTxnSeq uint64
	// CloseOptions are applied to the returned [DB] after the options [Open]
	// always applies ([WithQuiesce] bound to the store's commit lock).
	CloseOptions []Option
	// AllowUnclean opens a directory whose recovery was not clean
	// ([recovery.Result.IsClean] false) in READ-ONLY mode instead of refusing
	// it: the recovered graph (the committed prefix), [Opened.Recovery] and
	// reads are available, no WAL writer is opened (no lock is taken and no
	// byte is written), and every commit that would write fails with
	// [ErrReadOnlyStore]. It covers both not-clean outcomes, the fail-stop
	// corruption recovery returns as its error and the nil-error
	// [recovery.ErrCommittedTxnCorruptOp]. A recovery error that is not a
	// corruption (an I/O error, a cancelled ctx) is returned whatever this
	// says, and a clean recovery opens for writing whatever this says.
	//
	// A paged store has no read-only open: one whose WAL does not end cleanly
	// is refused with an [*UncleanPagedError] whatever this says.
	AllowUnclean bool
	// SyncLatency, when non-nil, delays every WAL data fsync and directory fsync
	// of the opened store by a seeded random duration ([wal.SyncLatency]). It is
	// a TESTING instrument that restores a real device's fsync window on a RAM
	// drive (rmp #3022); leave it nil in production, where it costs one
	// nil-pointer test per fsync.
	SyncLatency *wal.SyncLatency

	// The fields below configure the paged engine (task 3449). They are read
	// only when the store is opened by the paged engine ([OpenPagedCtx], or
	// [OpenCtx] on a paged directory); the current engine ignores them. Zero
	// selects the documented default; an out-of-range value fails the open
	// with an error wrapping paged.ErrInvalidOptions before any file is
	// created or opened. Each maps to the paged.Options field of the same
	// name, which documents the component that reads it.

	// IOMode is the data files' I/O mode (pagefile.Buffered, NoCache or
	// DirectIO). Nil selects pagefile.DefaultIOMode (task 3384: NoCache on
	// Darwin, Buffered elsewhere); an undefined mode is refused.
	IOMode *pagefile.IOMode
	// PageSize is the data-file page size in bytes: 0 or pagefile.PageSize
	// (16 KiB, fixed by the storage format, D15b); any other value is refused.
	PageSize int
	// PageCacheBytes is the page-cache arena in bytes, fixed at open and
	// rounded down to whole pages: 0 selects paged.DefaultPageCacheBytes
	// (64 MiB); at least paged.MinPageCacheBytes (64 pages).
	PageCacheBytes int64
	// MemoryBudgetBytes is the one memory budget in bytes (D17a): 0 tracks
	// without refusing; otherwise it must exceed PageCacheBytes by at least
	// WALBufferBytes. The remainder serves query memory and RAM metadata.
	MemoryBudgetBytes int64
	// EvictionReserve is the number of free page frames the background
	// evictor keeps: 0 selects pagecache.DefaultEvictionReserve (5 % of the
	// frames, bounded); at most max(1, frames/2).
	EvictionReserve int
	// WriteBackWorkers is the number of background write-back goroutines: 0
	// selects pagecache.DefaultWriteBackWorkers; at most
	// pagecache.MaxWriteBackWorkers.
	WriteBackWorkers int
	// PrefetchWorkers is the number of prefetch goroutines: 0 selects
	// pagecache.DefaultPrefetchWorkers; at most pagecache.MaxPrefetchWorkers.
	PrefetchWorkers int
	// PrefetchQueueLen is the prefetch request queue capacity in requests: 0
	// selects pagecache.DefaultPrefetchQueue; at most
	// pagecache.MaxPrefetchQueue.
	PrefetchQueueLen int
	// MaxTxUndoBytes bounds one transaction's undo in bytes: 0 selects
	// undo.DefaultMaxTxUndoBytes (2 GiB) or a quarter of a smaller
	// UndoSpaceLimit; at most UndoSpaceLimit.
	MaxTxUndoBytes int64
	// UndoSpaceLimit bounds the live undo space in bytes: 0 selects
	// undo.DefaultUndoSpaceLimit (8 GiB); at least one page.
	UndoSpaceLimit int64
	// UndoRetentionBytes is the live undo in bytes above which the oldest
	// revocable reader is revoked (mvcc.ErrSnapshotTooOld): positive sets it,
	// 0 selects UndoSpaceLimit, negative disables revocation.
	UndoRetentionBytes int64
	// PurgeMaxTxs bounds the transactions one purge pass purges: 0 selects
	// undo.DefaultPurgeMaxTxs (256); not negative.
	PurgeMaxTxs int
	// PurgeMaxRecords bounds the undo records one purge pass visits: 0
	// selects undo.DefaultPurgeMaxRecords (16 384); not negative.
	PurgeMaxRecords int
	// CheckpointWALBytes is the WAL growth in bytes that triggers a
	// checkpoint: 0 selects paged.DefaultCheckpointWALBytes (256 MiB); not
	// negative.
	CheckpointWALBytes int64
	// CheckpointInterval is the age that triggers a checkpoint once the WAL
	// has grown: 0 selects paged.DefaultCheckpointInterval (5 min); not
	// negative.
	CheckpointInterval time.Duration
	// CheckpointRateBytesPerSec caps the page write-back rate of background
	// checkpoints in bytes per second (D27): 0 selects
	// paged.DefaultCheckpointRateBytesPerSec (32 MiB/s); a negative value
	// leaves them unbounded. Only background checkpoints (the WAL-size and age
	// triggers) are paced; Close's final checkpoint and the WAL's truncation
	// checkpoints are not. A background checkpoint behind its WAL schedule
	// (the WAL has grown a larger fraction of CheckpointWALBytes than its
	// write-back has progressed) stops sleeping (D619).
	CheckpointRateBytesPerSec int64
	// WALBufferBytes is the in-memory WAL buffer in bytes, charged to the
	// memory budget: 0 selects wal.DefaultBufferBytes (16 MiB); otherwise in
	// [wal.MinBufferBytes, wal.MaxBufferBytes] (4 MiB to 1 GiB).
	WALBufferBytes int64
	// WeightCopy selects whether edge weights are copied into adjacency
	// entries (D18): the zero value record.WeightCopyDefault copies a
	// fixed-width weight of at most 8 bytes (sprint DECISION 543),
	// record.WeightCopyOn requires the copy, record.WeightCopyOff disables
	// it. It fixes the weight encoding at creation; reopening a store with
	// another choice is refused.
	WeightCopy record.WeightCopy
}

// Opened is a durable store directory opened for reading and writing by [Open]
// or [OpenCtx]: the recovered graph, the transactional store bound to the WAL,
// and the recovery result, assembled in one step so no recovered piece can be
// dropped by omission.
//
// It embeds the composed teardown owner [*DB], so [DB.Close] and [DB.CloseCtx]
// close it in the crash-safe order, and the store's commit lock is already
// wired as the quiesce ([WithQuiesce]), so a Close concurrent with an
// in-flight commit lets that commit finish first.
//
// Concurrency: Opened is safe for concurrent use. Its accessors return values
// fixed at open and may be called from any goroutine at any time. The returned
// [txn.Store] and [lpg.Graph] carry their own contracts (both are safe for
// concurrent use as documented on those types). Close is safe from any number
// of goroutines, as documented on [DB].
type Opened[N comparable, W any] struct {
	*DB
	store    *txn.Store[N, W]
	wlog     *wal.Writer // nil when readOnly
	result   recovery.Result[N, W]
	readOnly bool
	// pg is the store-backed graph of a paged store, nil for the current
	// engine; pagedRec its recovery outcome.
	pg       *paged.Graph[N, W]
	pagedRec *recovery.PagedOutcome
}

// ReadOnly reports whether the directory was opened read-only: its recovery
// was not clean and [Options.AllowUnclean] was set. A read-only Opened has no
// WAL writer, and every commit that would write returns [ErrReadOnlyStore].
func (o *Opened[N, W]) ReadOnly() bool { return o.readOnly }

// Store returns the transactional store bound to the WAL. Its transaction
// sequence resumes from the recovered maximum, its op cap is clamped to the
// replay bound, and it carries the codecs the directory was recovered with.
// On a read-only Opened it is a [txn.NewReadOnlyStore], whose commits that
// would write return [ErrReadOnlyStore].
func (o *Opened[N, W]) Store() *txn.Store[N, W] { return o.store }

// Graph returns the recovered in-memory graph the store writes to. It is the
// same graph as Store().Graph() and Recovery().Graph. Mutating it directly
// bypasses the store and is never durable; on a read-only Opened, read it
// only.
func (o *Opened[N, W]) Graph() *lpg.Graph[N, W] { return o.store.Graph() }

// Recovery returns the current engine's recovery result this store was built
// from; it is the zero Result for a paged store ([Opened.PagedRecovery]). It
// holds: the
// recovered schema ([recovery.Result.Constraints], [recovery.Result.Indexes]),
// the index payloads, the derived counters, and the replay diagnostics. Hand
// it whole to the query layer (for the string/float64 Cypher engine,
// cypher.NewEngineWithOpened) so the schema is re-registered.
func (o *Opened[N, W]) Recovery() recovery.Result[N, W] { return o.result }

// WAL returns the WAL writer the store appends to. It is exposed so a
// background checkpointer can be wired to it (a paged store runs its own).
// Do not close it directly: the embedded [DB] owns it, and closing it out of
// order is the defect [DB.Close] exists to prevent. It is nil on a read-only
// Opened.
func (o *Opened[N, W]) WAL() *wal.Writer { return o.wlog }

// Open is [OpenCtx] with a background context.
func Open[N comparable, W any](dir string, opts Options[N, W]) (*Opened[N, W], error) {
	return OpenCtx(context.Background(), dir, opts)
}

// OpenCtx opens the durable store in dir for reading and writing. It is the
// composed counterpart of [DB.Close]: the one correct reopen sequence, so an
// embedder no longer hand-writes it and cannot drop recovered state.
//
// # Engine selection
//
// The directory's format selects the engine (storage format §3.3, D16a),
// without writing anything: a paged store (WAL control file version 3) is
// opened by the paged engine exactly as [OpenPagedCtx] opens it; paged data
// files without a control file are refused with an [*UncommittedStoreError];
// a control file version 3 without data files is refused as corruption
// ([ErrCorruption]). Every other directory — a store of the current engine,
// or an empty or absent directory, which becomes a new current-engine store —
// is opened by the current engine as described below. [OpenPagedCtx] creates
// a new paged store.
//
// # The current engine
//
// It runs, in order:
//
//  1. Recovery ([recovery.OpenCtx]) over dir: the snapshot, if any, then the
//     WAL tail at dir/wal. A recovery error is returned wrapped, and nothing is
//     opened for writing.
//  2. The clean gate. When [recovery.Result.IsClean] is false the open is
//     refused with an [*UncleanRecoveryError] wrapping [ErrUncleanRecovery]
//     and the recovery's TailErr, and no WAL writer is opened, unless
//     [Options.AllowUnclean] is set, in which case the directory is opened
//     read-only and steps 3 to 5 are replaced (see below). The check is on
//     IsClean, not on the recovery error alone: one not-clean outcome
//     ([recovery.ErrCommittedTxnCorruptOp]) returns a nil error from recovery.
//  3. The WAL is opened for append ([wal.Open]), which takes the directory's
//     WAL lock and truncates a benign torn tail.
//  4. The transactional store is built from the recovery result
//     ([recovery.Result.NewStoreCapped]), carrying the recovered graph (and
//     with it the graph configuration, the restored MVCC clock, labels,
//     properties, tombstones and edge handles), the transaction-sequence
//     floor ([recovery.Result.MaxTxnSeq], ratcheted with
//     [Options.ResumeTxnSeq]), the producer op cap clamped to the replay
//     bound ([recovery.Result.MaxTxnOps]), and the codecs recovery used.
//  5. The [DB] teardown owner is assembled over the WAL, with the store's
//     commit lock wired as the quiesce, followed by [Options.CloseOptions].
//  6. The recovered adjacency is right-sized
//     ([github.com/FlavioCFOliveira/GoGraph/graph/adjlist.AdjList.Compact]), so the
//     growth slack recovery left is not resident for the store's life.
//     A read-only open runs the same pass.
//
// The recovered schema and index payloads live in [Opened.Recovery]; the query
// layer consumes them from there (cypher.NewEngineWithOpened).
//
// When any step after the WAL open fails, the WAL is closed before OpenCtx
// returns, so a failed open leaks no file handle and no lock.
//
// # Why an unclean directory is refused, or opened read-only
//
// Appending to a WAL that did not replay cleanly does not repair it: every
// later recovery stops at the same damaged frame, so each commit appended
// after it is acknowledged and then discarded at the next open. Refusing the
// open keeps those commits from being acknowledged at all.
//
// With [Options.AllowUnclean] the directory is opened READ-ONLY instead: the
// store is a [txn.NewReadOnlyStore] over the recovered graph, no WAL writer is
// opened (so no lock is taken and the directory is not modified), and the
// embedded [DB] owns no WAL ([DB.Close] then only stops a checkpointer, if
// [Options.CloseOptions] supplied one). Reads, [Opened.Recovery] and
// [Opened.ReadOnly] work; every commit that would write fails with
// [ErrReadOnlyStore], so no write is ever acknowledged. The refused
// [UncleanRecoveryError.Result] carries the same committed prefix for a
// caller that does not want an Opened at all.
//
// # Prior art
//
// The shape follows two reference engines' single open entry point. bbolt
// (go.etcd.io/bbolt, db.go, func Open) takes the file lock, reads or
// initialises the meta pages, maps the file, and on every failure path calls
// db.close() before returning, so a failed open releases what it took. Badger
// (github.com/dgraph-io/badger, db.go, func Open) acquires the directory
// lock, replays the manifest, levels and value log, and seeds its
// transaction-timestamp oracle from the replayed maximum
// (orc.nextTxnTs = db.MaxVersion(), then incrementNextTs) inside Open, rather
// than returning the maximum for the caller to apply. OpenCtx takes the same
// two decisions: the recovered counters are applied inside the open, and a
// failed open unwinds what it opened.
//
// # Concurrency
//
// OpenCtx is a one-shot bootstrap step. It must not run concurrently with
// another OpenCtx, [recovery.Open], or a writer on the same directory: the WAL
// lock is taken at step 3, after recovery has read (and, for an interrupted
// snapshot publish, repaired) the directory. A second process that reaches
// step 3 while the first holds the lock fails with [wal.ErrWALLocked]. Opens
// of distinct directories are independent and may run concurrently.
//
// ctx bounds recovery (step 1); it is checked by recovery at the snapshot
// boundary and periodically during WAL replay. It also stops the compaction
// pass (step 6) between shards, which leaves the graph consistent and does not
// fail the open.
func OpenCtx[N comparable, W any](ctx context.Context, dir string, opts Options[N, W]) (*Opened[N, W], error) {
	defer metrics.Time("store.Open").Stop()
	o, err := openCtx(ctx, dir, opts)
	if err != nil {
		metrics.IncCounter("store.Open.errors", 1)
	}
	return o, err
}

// openCtx is the body of [OpenCtx], separated so the metrics wrapper counts
// every error path once.
func openCtx[N comparable, W any](ctx context.Context, dir string, opts Options[N, W]) (*Opened[N, W], error) {
	if dir == "" {
		return nil, errors.New("store: open: empty directory")
	}
	if opts.Codec == nil {
		return nil, fmt.Errorf("store: open %q: nil codec", dir)
	}
	// A probe that fails (an unreadable or damaged control file) leaves the
	// directory to the current engine's recovery, which classifies it.
	if f, _, ferr := inspectFormat(dir); ferr == nil && (f == formatPaged || f == formatUncommitted || f == formatLostData) {
		return openPaged[N, W](ctx, dir, opts, nil, false)
	}
	res, err := recovery.OpenCtx(ctx, dir, recovery.Options[N, W]{
		Codec:       opts.Codec,
		WeightCodec: opts.WeightCodec,
		MaxTxnOps:   opts.ReplayMaxTxnOps,
	})
	if err != nil && res.IsClean() {
		return nil, fmt.Errorf("store: open %q: recover: %w", dir, err)
	}
	if !res.IsClean() {
		tailErr := res.TailErr
		if err != nil {
			tailErr = err
		}
		if !opts.AllowUnclean {
			return nil, &UncleanRecoveryError[N, W]{Dir: dir, TailErr: tailErr, Result: res}
		}
		ro := openReadOnly(res, opts)
		compactAdjacency(ctx, ro.Graph())
		return ro, nil
	}
	wlog, err := wal.OpenWithSyncLatency(filepath.Join(dir, walFileName), opts.SyncLatency)
	if err != nil {
		return nil, fmt.Errorf("store: open %q: wal: %w", dir, err)
	}
	st := res.NewStoreCapped(wlog, txn.Options[N, W]{
		Codec:        opts.Codec,
		WeightCodec:  opts.WeightCodec,
		ResumeTxnSeq: opts.ResumeTxnSeq,
	}, opts.MaxTxnOps)
	closeOpts := make([]Option, 0, 1+len(opts.CloseOptions))
	// The quiesce also closes the store's id reservations (WAL v2 step 4): with
	// writers drained, the exact per-shard id marks are appended just before the
	// WAL's final flush and fsync, so a clean restart wastes no node id.
	closeOpts = append(closeOpts, WithQuiesce(func(fn func() error) error {
		return st.RunUnderCommitLock(func() error {
			idErr := st.Close()
			if err := fn(); err != nil {
				return err
			}
			return idErr
		})
	}))
	closeOpts = append(closeOpts, opts.CloseOptions...)
	compactAdjacency(ctx, st.Graph())
	return &Opened[N, W]{
		DB:     New(wlog, closeOpts...),
		store:  st,
		wlog:   wlog,
		result: res,
	}, nil
}

// compactAdjacency right-sizes the recovered adjacency
// ([github.com/FlavioCFOliveira/GoGraph/graph/adjlist.AdjList.Compact]) before the
// graph is handed to the caller. Recovery rebuilds every entry by appending, so
// the topology columns and the edge-property columns keep the slack of
// geometric growth. It would stay resident for the life of the store, and the
// pointer-bearing part of it is scanned by every GC cycle. Measured on
// the Portal BASE 2012–2014 store: GC-scanned heap 782 -> 721 MiB, GC CPU per
// cycle -13 % (rmp #3353, #3358).
//
// It is safe here, and changes no durable state:
//   - recovery has closed its exclusive-build windows, so no shard builder is
//     open, and the graph is not yet reachable by any caller, so the pass races
//     no reader and no writer (Compact is safe against both regardless);
//   - every trimmed entry carries its predecessor's MVCC version chain and the
//     same live data, so snapshot visibility and conflict detection are
//     unchanged;
//   - it writes nothing to the WAL or the directory: the pass is in-memory and
//     logically a no-op, so checkpoints, snapshots and the next recovery see the
//     same graph.
//
// A cancelled ctx stops the pass between shards; the shards already trimmed are
// published consistently and the open still succeeds, because the pass only
// reclaims memory.
func compactAdjacency[N comparable, W any](ctx context.Context, g *lpg.Graph[N, W]) {
	g.AdjList().Compact(ctx)
}

// openReadOnly assembles a read-only [Opened] over an unclean recovery: a
// [txn.NewReadOnlyStore] over the recovered graph and a [DB] that owns no WAL.
// No file is opened and no lock is taken.
func openReadOnly[N comparable, W any](res recovery.Result[N, W], opts Options[N, W]) *Opened[N, W] {
	metrics.IncCounter("store.Open.readOnly", 1)
	st := txn.NewReadOnlyStore(res.Graph, txn.Options[N, W]{
		Codec:       opts.Codec,
		WeightCodec: opts.WeightCodec,
	})
	d := &DB{}
	for _, opt := range opts.CloseOptions {
		opt(d)
	}
	return &Opened[N, W]{
		DB:       d,
		store:    st,
		result:   res,
		readOnly: true,
	}
}
