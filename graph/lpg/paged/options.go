package paged

import (
	"fmt"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Defaults of [Options]. Task 3449 (paged-engine options) surfaces these
// values on store.Options and lpg.Config and may retune them; they are the
// values the assembly uses when a field is zero.
const (
	// DefaultPageCacheBytes is the page-cache arena of a store opened without
	// a size: 64 MiB.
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
)

// Options configures [Assemble]. The zero value of every field selects its
// documented default. Options is a plain value; Assemble does not retain it.
type Options struct {
	// FS is the data-file filesystem; nil selects the operating-system
	// filesystem (or its no-sync form when NoSync is set).
	FS pagefile.FS
	// NoSync elides every fsync of the data files and the WAL. It is the
	// in-memory mode (D3a) and is valid only for a store whose directory is
	// deleted at Close: a crash loses everything in it.
	NoSync bool
	// IOMode is the data files' I/O mode; zero selects pagefile.DefaultIOMode.
	IOMode pagefile.IOMode
	// PageCacheBytes is the page-cache arena size in bytes, fixed at open and
	// rounded down to whole frames; zero selects [DefaultPageCacheBytes]; at
	// least [MinPageCacheBytes].
	PageCacheBytes int64
	// MemoryBudgetBytes is the one memory budget (D17a): the arena plus the
	// remainder shared by query memory and RAM metadata. Zero tracks memory
	// without refusing; otherwise it must exceed PageCacheBytes.
	MemoryBudgetBytes int64
	// Streams is the number of undo streams, 1..mvcc.MaxUndoStreams; zero
	// selects [DefaultStreams].
	Streams int
	// EvictionReserve is the number of free frames the background evictor
	// keeps; zero selects the page cache's default.
	EvictionReserve int
	// UndoRetentionBytes is the live undo above which the oldest revocable
	// reader is revoked (mvcc.ErrSnapshotTooOld): positive sets it, zero
	// selects the undo space limit, negative disables revocation.
	UndoRetentionBytes int64
	// CheckpointWALBytes is the WAL growth that triggers a checkpoint; zero
	// selects [DefaultCheckpointWALBytes].
	CheckpointWALBytes int64
	// CheckpointInterval is the age that triggers a checkpoint; zero selects
	// [DefaultCheckpointInterval].
	CheckpointInterval time.Duration
	// CheckpointRateBytesPerSec caps the checkpoint's page write-back rate
	// (D27); zero leaves it unbounded.
	CheckpointRateBytesPerSec int64
	// Weight is the weight encoding the caller opens the store with; a store
	// created with another one is refused. Nil accepts the store's.
	Weight *pagefile.WeightEncoding
	// Label names the store in goroutine labels; empty selects "paged".
	Label string
}

// withDefaults returns a copy of o (the zero Options for nil) with every
// zero field replaced by its default, or an error wrapping
// [ErrInvalidOptions] for a value out of range.
func (p *Options) withDefaults() (Options, error) {
	var o Options
	if p != nil {
		o = *p
	}
	if o.PageCacheBytes == 0 {
		o.PageCacheBytes = DefaultPageCacheBytes
	}
	if o.Streams == 0 {
		o.Streams = DefaultStreams
	}
	if o.IOMode == 0 {
		o.IOMode = pagefile.DefaultIOMode
	}
	if o.CheckpointWALBytes == 0 {
		o.CheckpointWALBytes = DefaultCheckpointWALBytes
	}
	if o.CheckpointInterval == 0 {
		o.CheckpointInterval = DefaultCheckpointInterval
	}
	if o.Label == "" {
		o.Label = "paged"
	}
	switch {
	case o.PageCacheBytes < MinPageCacheBytes:
		return o, fmt.Errorf("%w: page cache %d bytes, at least %d", ErrInvalidOptions, o.PageCacheBytes, MinPageCacheBytes)
	case o.MemoryBudgetBytes < 0, o.MemoryBudgetBytes != 0 && o.MemoryBudgetBytes <= o.PageCacheBytes:
		return o, fmt.Errorf("%w: memory budget %d bytes must be 0 or exceed the page cache (%d bytes)", ErrInvalidOptions, o.MemoryBudgetBytes, o.PageCacheBytes)
	case o.Streams < 1 || o.Streams > mvcc.MaxUndoStreams:
		return o, fmt.Errorf("%w: %d undo streams, want 1..%d", ErrInvalidOptions, o.Streams, mvcc.MaxUndoStreams)
	case o.EvictionReserve < 0, o.CheckpointWALBytes < 0, o.CheckpointInterval < 0, o.CheckpointRateBytesPerSec < 0:
		return o, fmt.Errorf("%w: negative eviction reserve or checkpoint trigger", ErrInvalidOptions)
	}
	return o, nil
}
