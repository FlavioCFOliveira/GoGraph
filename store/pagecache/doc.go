// Package pagecache is the paged engine's bounded, off-heap page cache: the frame
// memory, the per-frame latch and state words, the dirty page table, and the
// page table that maps a data-file page to the frame holding it.
//
// # Responsibility
//
// pagecache owns:
//
//   - the frame memory ([Arena]): one anonymous mapping of exactly the configured
//     cache size, allocated once at open and fixed for the life of the store
//     (sprint 382 D17a), pointer-free, invisible to the Go garbage collector;
//   - the frame metadata ([FrameTable]): one 64-bit state word and one binding
//     word per frame, in Go memory so the race detector sees the protocol, and
//     the latch protocol built on them (optimistic, shared, exclusive, pins);
//   - the dirty page table ([FrameTable.MarkDirty], [FrameTable.MinRecLSN]): the
//     recLSN of every dirty frame;
//   - the page table ([PageTable]): page number to frame index, per data file;
//   - page I/O ([Pager]): faults with de-duplicated, verified reads, zeroed
//     new pages, write-back of dirty frames, data-file fsync, and the
//     admission limiter that bounds concurrent data-file reads and writes;
//   - the WAL-before-data rule of write-back: [Pager.WriteBack] forces the WAL
//     up to the page LSN of its copy through [WALGate] before the page write
//     (storage format §15.1, task 3411); the paged *wal.Writer is the gate;
//   - logging page changes ([PageLogger], fpi.go): dirtying with recLSN,
//     full-page-image decisions against the WAL's FPI horizon, and page-LSN
//     stamping (task 3412);
//   - buffer access strategies ([Ring], ring.go, task 3403): bounded frame
//     rings for bulk reads, bulk writes and purge, so that large sequential
//     operations do not flush the shared CLOCK pool;
//   - sequential prefetch ([Prefetcher], prefetch.go, task 3404): a bounded
//     pool reading ahead of ring scans into their ring frames, with advisory
//     hints dropped and counted when it is saturated;
//   - the page cache's metrics ([MetricsExporter], stats.go, task 3407):
//     atomic and striped counters on the cache paths, published through
//     internal/metrics as store.pagecache.* counters and gauges, and the
//     full-page-image counters store.pagecache.fpi.* ([PageLogger.Publish],
//     fpi.go, task 3472).
//
// pagecache does not own the page format (package store/pagefile), the WAL
// (package store/wal: record encoding, reservation, durability), the decision
// of which page a caller reads (nor which pages a scan hints for prefetch), or
// the interval at which metrics are published (the store runs
// [MetricsExporter.Publish] and [PageLogger.Publish] on a metrics.Publisher). The Pager reaches the WAL only through
// [WALGate] and obtains free frames only through [FrameSource], which CLOCK
// eviction ([Evictor], task 3402) implements: the free list, the usage counter
// ([FrameTable.Touch]), the background evictor and write-back goroutines,
// cooperative eviction of clean frames, and [ErrCacheExhausted].
//
// # Layouts
//
// The state word, binding word, recLSN array, page-table entry and arena
// validation follow docs/storage-format-v1.md §16 exactly (frozen). The
// optimistic read rule is §1.3: an optimistic section copies the words it needs
// with sync/atomic 64-bit loads ([Arena.CopyWords]), validates the frame
// version ([FrameTable.Validate]), and only then decodes from the copy.
//
// # Race-visible build
//
// Under the race build constraint (go test -race) the arena allocates its frames
// from the Go heap as a []uint64 instead of an anonymous mapping, so every access
// to page bytes is visible to the race detector (§16, task 3392 R9). The API is
// identical in both builds.
//
// # Close
//
// The store calls [Arena.Retire] last in its Close sequence (§15.8), after it has
// refused new work and waited for every registered snapshot and transaction
// (3390 C12). That wait is bounded, so a reader or a writer may still run: Retire
// detaches every frame that nobody holds, which makes each optimistic section on it
// fail its validation, and returns its physical memory. The addresses stay mapped,
// and the garbage collector unmaps them once nothing refers to the arena (rmp
// #4010). The page cache adds no per-access counter for this purpose.
package pagecache
