package paged

import (
	"fmt"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Defaults of [Options] (task 3449, paged-engine options). They are the values
// the assembly uses when a field is zero; the defaults owned by a component
// (eviction reserve, write-back and prefetch workers, undo limits, purge
// batch, WAL buffer) stay with that component and are named on the field.
const (
	// DefaultPageCacheBytes is the page-cache arena of a store opened without
	// a size: 64 MiB. [OpenInMemory] may take more.
	DefaultPageCacheBytes int64 = 64 << 20
	// MinPageCacheBytes is the smallest arena accepted: 64 frames.
	MinPageCacheBytes int64 = 64 * pagefile.PageSize
	// DefaultStreams is the number of undo streams, which bounds the
	// simultaneously writing transactions.
	DefaultStreams = 256
	// DefaultCheckpointWALBytes is the WAL growth that triggers a checkpoint.
	DefaultCheckpointWALBytes int64 = 256 << 20
	// DefaultCheckpointInterval is the age that triggers a checkpoint once the
	// WAL has grown.
	DefaultCheckpointInterval = 5 * time.Minute
	// DefaultCheckpointRateBytesPerSec is the page write-back rate of a
	// background checkpoint: 32 MiB/s, 2048 pages of 16 KiB per second (task
	// 3449, sprint DECISION 553). It flushes the default 64 MiB arena in 2 s
	// and an 8 GiB arena in about 256 s, inside [DefaultCheckpointInterval],
	// while taking a small share of an SSD's sequential write bandwidth.
	// Neo4j's advisory default of 600 IOs of 8 KiB (about 4.7 MiB/s,
	// db.checkpoint.iops.limit; insight only) would need about 29 minutes
	// for 8 GiB, longer than the checkpoint interval. Close's final
	// checkpoint and the WAL's truncation checkpoints are never paced.
	DefaultCheckpointRateBytesPerSec int64 = 32 << 20
)

// Options configures [Assemble] and [OpenInMemory]. The zero value of every
// field selects its documented default; [Options.Validate] (run by Assemble)
// refuses a value out of range with an error wrapping [ErrInvalidOptions].
//
// Options is a plain value; Assemble does not retain it. It is safe for
// concurrent reads once built.
type Options struct {
	// FS is the data-file filesystem; nil selects the operating-system
	// filesystem (or its no-sync form when NoSync is set). Read when the data
	// files are opened. When it also implements pagefile.DirFS (as
	// pagefile.OSFS does), the external sort of an index build spills its
	// run files through it, and store.OpenPagedCtx creates a new store
	// through it; otherwise both use the operating system.
	FS pagefile.FS
	// WALFS is the filesystem of the write-ahead log (control file and
	// segments); nil selects the operating-system filesystem (or its no-sync
	// form when NoSync is set). When set it is used as given, NoSync or not,
	// and the control-file probe and the recovery scan read through it.
	// Read by [Assemble].
	WALFS WALFS
	// NoSync elides every fsync of the data files and the WAL. It is the
	// in-memory mode (D3a) and is valid only for a store whose directory is
	// deleted at Close: a crash loses everything in it.
	NoSync bool
	// IOMode is the data files' I/O mode (pagefile.Buffered, NoCache or
	// DirectIO), passed to the filesystem when each data file is opened. Nil
	// selects pagefile.DefaultIOMode (task 3384 DECISION 4206: NoCache on
	// Darwin, Buffered elsewhere); a pointer because Buffered is the zero
	// IOMode. A mode the platform has no primitive for is served buffered, as
	// pagefile.OSFS documents; an undefined mode is refused.
	IOMode *pagefile.IOMode
	// PageSize is the data-file page size in bytes. The storage format fixes
	// it at compile time to pagefile.PageSize (16 KiB, D15b, task 3387); zero
	// selects it and any other value is refused.
	PageSize int
	// PageCacheBytes is the page-cache arena size in bytes, fixed at open and
	// rounded down to whole frames; zero selects [DefaultPageCacheBytes], or in
	// [OpenInMemory] a share of the host's memory; at least
	// [MinPageCacheBytes] after rounding. Read by the arena and the memory
	// budget.
	PageCacheBytes int64
	// MemoryBudgetBytes is the one memory budget in bytes (D17a, task 3406):
	// the arena plus the remainder shared by query memory and RAM metadata.
	// Zero tracks memory without refusing; otherwise the remainder above
	// PageCacheBytes must hold at least the WAL buffer (WALBufferBytes), the
	// one fixed reservation made at open.
	MemoryBudgetBytes int64
	// CommitHooks is a test seam (internal/commithold, D591): nil in
	// production. Only this module can build one.
	CommitHooks *commithold.Hooks
	// Streams is the number of undo streams handed to writing transactions,
	// 1..mvcc.MaxUndoStreams; zero selects [DefaultStreams]. Read by the
	// commit-status table, the undo store and the id allocators. It may
	// differ between opens of one store: an open with fewer streams than the
	// store's recovery losers and unpurged undo history occupy also covers
	// those streams in its commit-status table, undo store, rollback pool
	// and purge, until purge has drained them (rmp #3740).
	Streams int
	// EvictionReserve is the number of free frames the background evictor
	// keeps (task 3402); zero selects pagecache.DefaultEvictionReserve of the
	// frame count; at most max(1, frames/2).
	EvictionReserve int
	// WriteBackWorkers is the number of the evictor's background write-back
	// goroutines (task 3402); zero selects pagecache.DefaultWriteBackWorkers;
	// at most pagecache.MaxWriteBackWorkers.
	WriteBackWorkers int
	// PrefetchWorkers is the number of prefetch goroutines (task 3404); zero
	// selects pagecache.DefaultPrefetchWorkers; at most
	// pagecache.MaxPrefetchWorkers.
	PrefetchWorkers int
	// PrefetchQueueLen is the capacity of the prefetch request queue; zero
	// selects pagecache.DefaultPrefetchQueue; at most
	// pagecache.MaxPrefetchQueue.
	PrefetchQueueLen int
	// MaxTxUndoBytes bounds one transaction's undo bytes (undo store); zero
	// selects undo.DefaultMaxTxUndoBytes (2 GiB), or a quarter of a smaller
	// UndoSpaceLimit; at most UndoSpaceLimit.
	MaxTxUndoBytes int64
	// UndoSpaceLimit bounds the live undo space in bytes (undo store); zero
	// selects undo.DefaultUndoSpaceLimit (8 GiB); at least one page and at
	// least MaxTxUndoBytes.
	UndoSpaceLimit int64
	// AssertNotCopied states that nobody has copied or restored the directory of the store
	// since the store last ran. The first open of a copy reads every page before it uses
	// one, because the files may have been copied while the store was open. On a file
	// system that gives no stable inode or birth time, every open looks like that one
	// (docs/persistence.md); this option skips the reading. A false statement can give
	// wrong answers without an error.
	AssertNotCopied bool
	// UndoRetentionBytes is the live undo above which the oldest revocable
	// reader is revoked (mvcc.ErrSnapshotTooOld, task 3429): positive sets
	// it, zero selects the undo space limit, negative disables revocation.
	UndoRetentionBytes int64
	// PurgeMaxTxs bounds the transactions one purge pass purges (task 3428);
	// zero selects undo.DefaultPurgeMaxTxs; not negative.
	PurgeMaxTxs int
	// PurgeMaxRecords bounds the undo records one purge pass visits; zero
	// selects undo.DefaultPurgeMaxRecords; not negative.
	PurgeMaxRecords int
	// CheckpointWALBytes is the WAL growth in bytes that triggers a
	// checkpoint (task 3446); zero selects [DefaultCheckpointWALBytes]; not
	// negative.
	CheckpointWALBytes int64
	// CheckpointInterval is the age that triggers a checkpoint once the WAL
	// has grown (task 3446); zero selects [DefaultCheckpointInterval]; not
	// negative.
	CheckpointInterval time.Duration
	// CheckpointRateBytesPerSec caps the page write-back rate of background
	// checkpoints in bytes per second (D27, task 3446, sprint DECISION 553):
	// the ones the trigger loop starts when the WAL-size or age trigger
	// fires. Close's final checkpoint and the WAL's truncation checkpoints
	// are never paced. The cap holds only while the WAL grows slower than the
	// checkpoint's progress against CheckpointWALBytes; behind that schedule
	// the checkpoint stops sleeping (D619, store/checkpoint). Zero selects
	// [DefaultCheckpointRateBytesPerSec]; negative leaves background
	// checkpoints unbounded.
	CheckpointRateBytesPerSec int64
	// WALBufferBytes is the size of the in-memory WAL buffer, allocated once
	// at open and charged to the memory budget (task 3448); zero selects
	// wal.DefaultBufferBytes (16 MiB); otherwise in
	// [wal.MinBufferBytes, wal.MaxBufferBytes]. A COMMIT record above half of
	// it is written by the committer while the other commits wait. An in-memory graph has no log
	// and allocates no buffer; its budget is charged all the same.
	WALBufferBytes int64
	// SyncLatency, when non-nil, delays every WAL fsync by a seeded random
	// duration (wal.SyncLatency, rmp #3022). It is a TESTING instrument that
	// restores a real device's fsync window on a RAM drive; leave it nil in
	// production. It has no effect with NoSync.
	SyncLatency *wal.SyncLatency
	// WeightCopy selects whether edge weights are copied into adjacency
	// entries (D18). It is read only by the constructors that create a store
	// ([OpenInMemory], store.OpenPagedCtx), which derive the weight encoding
	// from it; the zero value record.WeightCopyDefault copies a fixed-width
	// weight of at most 8 bytes (sprint DECISION 543). Reopening a store with
	// another choice is refused.
	WeightCopy record.WeightCopy
	// Weight is the weight encoding the caller opens the store with; a store
	// created with another one is refused. Nil accepts the store's.
	Weight *pagefile.WeightEncoding
	// Codecs are the names of the codecs the caller opens the store with
	// (codec.Named); a store created with others is refused with a
	// *pagefile.CodecMismatchError. Nil accepts the store's.
	Codecs *pagefile.CodecNames
	// Label names the store in goroutine labels; empty selects "paged".
	Label string
	// inMemory says that Close deletes the directory, whatever happens: nobody will read the log,
	// so none is kept, unless WALFS is set. NoSync does not say so: that directory may be
	// opened again (rmp #4188).
	inMemory bool
}

// Validate reports whether every field of o is in range, with an error
// wrapping [ErrInvalidOptions] naming the first one that is not. A nil o is
// valid (every default). Validate does not modify o.
func (o *Options) Validate() error {
	_, err := o.withDefaults()
	return err
}

// withDefaults returns a copy of o (the zero Options for nil) with every
// zero field the assembly reads replaced by its default, or an error wrapping
// [ErrInvalidOptions] for a value out of range.
func (o *Options) withDefaults() (Options, error) {
	var d Options
	if o != nil {
		d = *o
	}
	if d.PageCacheBytes == 0 {
		d.PageCacheBytes = DefaultPageCacheBytes
	}
	d.PageCacheBytes = d.PageCacheBytes / pagefile.PageSize * pagefile.PageSize
	if d.Streams == 0 {
		d.Streams = DefaultStreams
	}
	mode := pagefile.DefaultIOMode
	if d.IOMode != nil {
		mode = *d.IOMode
	}
	d.IOMode = &mode
	if d.CheckpointWALBytes == 0 {
		d.CheckpointWALBytes = DefaultCheckpointWALBytes
	}
	if d.CheckpointInterval == 0 {
		d.CheckpointInterval = DefaultCheckpointInterval
	}
	switch {
	case d.CheckpointRateBytesPerSec == 0:
		d.CheckpointRateBytesPerSec = DefaultCheckpointRateBytesPerSec
	case d.CheckpointRateBytesPerSec < 0:
		// Unbounded: the checkpointer's 0 (checkpoint.PagedConfig).
		d.CheckpointRateBytesPerSec = 0
	}
	if d.WALBufferBytes == 0 {
		d.WALBufferBytes = wal.DefaultBufferBytes
	}
	if d.UndoSpaceLimit == 0 {
		d.UndoSpaceLimit = undo.DefaultUndoSpaceLimit
	}
	if d.MaxTxUndoBytes == 0 {
		d.MaxTxUndoBytes = min(undo.DefaultMaxTxUndoBytes, d.UndoSpaceLimit/4)
	}
	if d.Label == "" {
		d.Label = "paged"
	}
	err := checkOptions(&d)
	return d, err
}

// checkOptions validates the defaulted options d.
func checkOptions(d *Options) error {
	frames := d.PageCacheBytes / pagefile.PageSize
	switch {
	case !d.IOMode.Valid():
		return fmt.Errorf("%w: I/O mode %v", ErrInvalidOptions, *d.IOMode)
	case d.PageSize != 0 && d.PageSize != pagefile.PageSize:
		return fmt.Errorf("%w: page size %d bytes, the storage format fixes %d", ErrInvalidOptions, d.PageSize, pagefile.PageSize)
	case d.PageCacheBytes < MinPageCacheBytes:
		return fmt.Errorf("%w: page cache %d bytes, at least %d", ErrInvalidOptions, d.PageCacheBytes, MinPageCacheBytes)
	case d.WALBufferBytes < wal.MinBufferBytes || d.WALBufferBytes > wal.MaxBufferBytes:
		return fmt.Errorf("%w: WAL buffer %d bytes, want %d..%d", ErrInvalidOptions, d.WALBufferBytes, wal.MinBufferBytes, wal.MaxBufferBytes)
	case d.MemoryBudgetBytes < 0, d.MemoryBudgetBytes != 0 && d.MemoryBudgetBytes-d.PageCacheBytes < d.WALBufferBytes:
		return fmt.Errorf("%w: memory budget %d bytes must be 0 or exceed the page cache (%d bytes) by at least the WAL buffer (%d bytes)",
			ErrInvalidOptions, d.MemoryBudgetBytes, d.PageCacheBytes, d.WALBufferBytes)
	case d.Streams < 1 || d.Streams > mvcc.MaxUndoStreams:
		return fmt.Errorf("%w: %d undo streams, want 1..%d", ErrInvalidOptions, d.Streams, mvcc.MaxUndoStreams)
	case d.EvictionReserve < 0 || int64(d.EvictionReserve) > max(1, frames/2):
		return fmt.Errorf("%w: eviction reserve %d frames, want 0..%d", ErrInvalidOptions, d.EvictionReserve, max(1, frames/2))
	case d.WriteBackWorkers < 0 || d.WriteBackWorkers > pagecache.MaxWriteBackWorkers:
		return fmt.Errorf("%w: %d write-back workers, want 0..%d", ErrInvalidOptions, d.WriteBackWorkers, pagecache.MaxWriteBackWorkers)
	case d.PrefetchWorkers < 0 || d.PrefetchWorkers > pagecache.MaxPrefetchWorkers:
		return fmt.Errorf("%w: %d prefetch workers, want 0..%d", ErrInvalidOptions, d.PrefetchWorkers, pagecache.MaxPrefetchWorkers)
	case d.PrefetchQueueLen < 0 || d.PrefetchQueueLen > pagecache.MaxPrefetchQueue:
		return fmt.Errorf("%w: prefetch queue %d, want 0..%d", ErrInvalidOptions, d.PrefetchQueueLen, pagecache.MaxPrefetchQueue)
	case d.UndoSpaceLimit < pagefile.PageSize, d.MaxTxUndoBytes < 0, d.MaxTxUndoBytes > d.UndoSpaceLimit:
		return fmt.Errorf("%w: undo space limit %d bytes must be at least one page and at least the transaction undo bound (%d bytes)",
			ErrInvalidOptions, d.UndoSpaceLimit, d.MaxTxUndoBytes)
	case d.PurgeMaxTxs < 0, d.PurgeMaxRecords < 0:
		return fmt.Errorf("%w: negative purge batch (%d transactions, %d records)", ErrInvalidOptions, d.PurgeMaxTxs, d.PurgeMaxRecords)
	case d.CheckpointWALBytes < 0, d.CheckpointInterval < 0:
		return fmt.Errorf("%w: negative checkpoint trigger", ErrInvalidOptions)
	case d.WeightCopy > record.WeightCopyOff:
		return fmt.Errorf("%w: weight-copy mode %d", ErrInvalidOptions, d.WeightCopy)
	}
	return nil
}
