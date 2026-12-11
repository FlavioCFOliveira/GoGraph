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
//     admission limiter that bounds concurrent data-file reads and writes.
//
// pagecache does not own the page format (package store/pagefile), the WAL,
// or the decision of which page a caller reads. The Pager reaches the WAL only
// through [WALGate] and obtains free frames only through [FrameSource]; CLOCK
// eviction, the WAL-before-data gate and full-page images are later sprint
// 382 tasks (3402, 3411, 3412) that implement or extend those boundaries.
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
// Arena memory is unmapped only by [Arena.Close]. The store calls it last in its
// Close sequence (§15.8), after it has refused new work and drained every
// registered snapshot and transaction through mvcc.Horizon; that drain is what
// guarantees that no optimistic section, cursor or latch holder still touches a
// frame (3390 C12). The page cache adds no per-access counter for this purpose.
package pagecache
