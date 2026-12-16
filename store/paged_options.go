package store

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// pagedOptions returns the paged-engine options of an open: popts (nil for
// none) with every zero field filled from the paged-engine fields of opts.
// A field set to different non-zero values in both is refused with an error
// wrapping paged.ErrInvalidOptions rather than silently preferring one, and
// the result is validated (paged.Options.Validate), so an invalid option
// fails the open before any file is created or opened.
func pagedOptions[N comparable, W any](opts *Options[N, W], popts *paged.Options) (paged.Options, error) {
	var po paged.Options
	if popts != nil {
		po = *popts
	}
	if opts.IOMode != nil {
		switch {
		case po.IOMode == nil:
			po.IOMode = opts.IOMode
		case *po.IOMode != *opts.IOMode:
			return po, fmt.Errorf("%w: IOMode %v in store.Options and %v in paged.Options", paged.ErrInvalidOptions, *opts.IOMode, *po.IOMode)
		}
	}
	errs := [...]error{
		mergeOption("PageSize", &po.PageSize, opts.PageSize),
		mergeOption("PageCacheBytes", &po.PageCacheBytes, opts.PageCacheBytes),
		mergeOption("MemoryBudgetBytes", &po.MemoryBudgetBytes, opts.MemoryBudgetBytes),
		mergeOption("EvictionReserve", &po.EvictionReserve, opts.EvictionReserve),
		mergeOption("WriteBackWorkers", &po.WriteBackWorkers, opts.WriteBackWorkers),
		mergeOption("PrefetchWorkers", &po.PrefetchWorkers, opts.PrefetchWorkers),
		mergeOption("PrefetchQueueLen", &po.PrefetchQueueLen, opts.PrefetchQueueLen),
		mergeOption("MaxTxUndoBytes", &po.MaxTxUndoBytes, opts.MaxTxUndoBytes),
		mergeOption("UndoSpaceLimit", &po.UndoSpaceLimit, opts.UndoSpaceLimit),
		mergeOption("UndoRetentionBytes", &po.UndoRetentionBytes, opts.UndoRetentionBytes),
		mergeOption("PurgeMaxTxs", &po.PurgeMaxTxs, opts.PurgeMaxTxs),
		mergeOption("PurgeMaxRecords", &po.PurgeMaxRecords, opts.PurgeMaxRecords),
		mergeOption("CheckpointWALBytes", &po.CheckpointWALBytes, opts.CheckpointWALBytes),
		mergeOption("CheckpointInterval", &po.CheckpointInterval, opts.CheckpointInterval),
		mergeOption("CheckpointRateBytesPerSec", &po.CheckpointRateBytesPerSec, opts.CheckpointRateBytesPerSec),
		mergeOption("WALBufferBytes", &po.WALBufferBytes, opts.WALBufferBytes),
		mergeOption("WeightCopy", &po.WeightCopy, opts.WeightCopy),
		mergeOption("SyncLatency", &po.SyncLatency, opts.SyncLatency),
	}
	for _, err := range errs {
		if err != nil {
			return po, err
		}
	}
	if err := po.Validate(); err != nil {
		return po, err
	}
	return po, nil
}

// mergeOption sets *dst to v when v is non-zero and *dst is zero; it refuses
// two different non-zero values.
func mergeOption[T comparable](name string, dst *T, v T) error {
	var zero T
	switch {
	case v == zero || *dst == v:
		return nil
	case *dst == zero:
		*dst = v
		return nil
	}
	return fmt.Errorf("%w: %s set to %v in store.Options and %v in paged.Options", paged.ErrInvalidOptions, name, v, *dst)
}
