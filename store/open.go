package store

import (
	"context"
	"errors"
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

// walFileName is the WAL's file name inside a store directory.
const walFileName = "wal"

// ErrUncleanRecovery is wrapped by [*UncleanPagedError]: the WAL of the
// store did not end cleanly, so [Open] refused it. Test for it with
// errors.Is.
var ErrUncleanRecovery = errors.New("store: recovery did not complete cleanly; refusing to append to the WAL")

// ErrReadOnlyStore is [txn.ErrReadOnlyStore], so errors.Is matches either.
var ErrReadOnlyStore = txn.ErrReadOnlyStore //nolint:staticcheck // SA1019: published alias, kept as long as the sentinel it names

// Options configures [Open] and [OpenCtx]. It is a plain configuration value:
// populate it before the call and do not mutate it while the call is in
// flight.
type Options[N comparable, W any] struct {
	// Codec serialises node identifiers (the user-key store). It must not be
	// nil, and it must be the codec the store was created with.
	Codec txn.Codec[N]
	// WeightCodec serialises edge weights: non-nil for a weighted store, nil
	// for a weightless one. It must match the store's weight encoding, which
	// is fixed at creation.
	WeightCodec txn.WeightCodec[W]
	// MaxTxnOps is the producer's per-transaction op cap: 0 selects
	// [txn.DefaultMaxTxnOps], [txn.MaxTxnOpsUnlimited] disables the bound, any
	// other positive value is the bound verbatim.
	MaxTxnOps int
	// SyncLatency, when non-nil, delays every WAL data fsync and directory fsync
	// of the opened store by a seeded random duration ([wal.SyncLatency]). It is
	// a TESTING instrument that restores a real device's fsync window on a RAM
	// drive (rmp #3022); leave it nil in production, where it costs one
	// nil-pointer test per fsync.
	SyncLatency *wal.SyncLatency

	// The fields below configure the paged engine (task 3449). Zero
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
	// rounded down to whole pages; at least paged.MinPageCacheBytes (64
	// pages). A non-zero value is used as given. 0 sizes the arena to the
	// store at open (task 3602): 1.2 × the total size of the data files
	// (pages/*.bin), at least paged.DefaultPageCacheBytes (64 MiB), at most
	// a ceiling — (MemoryBudgetBytes − WALBufferBytes) / 2 when a budget is
	// set, otherwise half of the smaller of physical RAM and the cgroup
	// memory limit, or 64 MiB when neither can be read. A ceiling below
	// 64 MiB wins over that floor. The arena is an anonymous mapping whose
	// frames become resident only as pages are read into them, and it is
	// not resized while the store is open: a store that grows keeps its
	// size until it is reopened.
	PageCacheBytes int64
	// MemoryBudgetBytes is the one memory budget in bytes (D17a): 0 tracks
	// without refusing; otherwise it must exceed PageCacheBytes by at least
	// WALBufferBytes. The remainder serves query memory and RAM metadata.
	// With PageCacheBytes 0 it caps the store-sized arena (see
	// PageCacheBytes).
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
	// AssertNotCopied states that nobody has copied or restored the directory of the store
	// since the store last ran. The first open of a copy reads every page before it uses
	// one, because the files may have been copied while the store was open. On a file
	// system that gives no stable inode or birth time, every open looks like that one
	// (docs/persistence.md); this option skips the reading. A false statement can give
	// wrong answers without an error.
	AssertNotCopied bool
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
// or [OpenCtx] (or [OpenPagedCtx]): the store-backed graph, its transactional
// store and the recovery outcome, assembled in one step.
//
// It embeds the composed teardown owner [*DB], so [DB.Close] and [DB.CloseCtx]
// run the paged engine's shutdown (storage format §15.8).
//
// Concurrency: Opened is safe for concurrent use. Its accessors return values
// fixed at open and may be called from any goroutine at any time. The returned
// [txn.Store] and [lpg.Graph] carry their own contracts (both are safe for
// concurrent use as documented on those types). Close is safe from any number
// of goroutines, as documented on [DB].
type Opened[N comparable, W any] struct {
	*DB
	store *txn.Store[N, W]
	wlog  *wal.Writer
	// pg is the store-backed graph; pagedRec its recovery outcome.
	pg       *paged.Graph[N, W]
	pagedRec *recovery.PagedOutcome
}

// Store returns the transactional store of the paged engine
// (store/txn/pagedcommit), carrying the codecs the store was opened with.
func (o *Opened[N, W]) Store() *txn.Store[N, W] { return o.store }

// Graph returns the graph over the store-backed paged graph ([Opened.Paged]);
// every read and write through it reaches the paged engine. It is the same
// graph as Store().Graph().
func (o *Opened[N, W]) Graph() *lpg.Graph[N, W] { return o.store.Graph() }

// WAL returns the WAL writer of the paged engine. Do not close it directly:
// the embedded [DB] owns it through the engine's shutdown.
func (o *Opened[N, W]) WAL() *wal.Writer { return o.wlog }

// Health reports the state of the store and its background services, for a health check
// of the host. It returns nil while all is well; an error that wraps
// [ErrStoreUnavailable] once the store has stopped; one that wraps [ErrDegraded]
// while the store serves but purge, the page reclaimer or the checkpoints keep failing;
// and one that wraps [ErrWritesRefused] while it serves reads and refuses new write
// transactions, because the undo space, the commit-status rings or the slots of the
// write admission are used up.
// It costs a few atomic loads and does no I/O. Safe for concurrent use, also after
// Close, when it returns the error of a closed store.
func (o *Opened[N, W]) Health() error { return o.pg.Health() }

// Open is [OpenCtx] with a background context.
func Open[N comparable, W any](dir string, opts Options[N, W]) (*Opened[N, W], error) {
	return OpenCtx(context.Background(), dir, opts)
}

// OpenCtx opens the paged store in dir, creating it when dir is absent or
// empty, exactly as [OpenPagedCtx] with nil paged options does; [CheckFormat]
// says before whether there is a store. The format
// gate (storage format §3.3) runs first and writes nothing; a store in the
// legacy snapshot + WAL format is refused with a [*LegacyFormatError]
// wrapping [ErrLegacyFormat], whose message names cmd/gograph-migrate, the
// tool that converts it. See [OpenPagedCtx] for the other gate outcomes, the
// open sequence and the concurrency contract.
func OpenCtx[N comparable, W any](ctx context.Context, dir string, opts Options[N, W]) (*Opened[N, W], error) {
	defer metrics.Time("store.Open").Stop()
	o, err := openPaged(ctx, dir, opts, nil)
	if err != nil {
		metrics.IncCounter("store.Open.errors", 1)
	}
	return o, err
}
