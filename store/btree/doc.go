// Package btree is the paged engine's one ordered B+tree kind (sprint 382
// task 3415, decision D10a): the generic tree behind tokens, schema, user keys,
// the token, property and relationship indexes, counts, statistics, free ids
// and dense adjacency (D12a), stored in the page cache over the data files
// index.bin and dense.bin.
//
// # Responsibility
//
// btree owns, exactly as docs/storage-format-v1.md fixes them:
//
//   - the B+tree page layouts of §11: the 32-byte node header, the FIXED and
//     SLOTTED layouts, the WORDS and BYTES key formats, sibling links;
//   - the byte-level semantics of the page ops the tree logs (INIT, PUT, ZERO,
//     HDR, SLOT_*, FIXED_*), exported as [ApplyOp] so redo reproduces every
//     change, SLOTTED compaction included (§11.3, §14.4);
//   - the root directory of index.bin (§12.1) and the root layer of dense.bin
//     (§12.10): where every tree's root lives, never inside a versioned record
//     (FINDING 4272);
//   - point reads, range cursors, inserts, updates, deletes, unique inserts
//     and bottom-up bulk loads;
//   - structure modifications (split, merge, root grow and shrink, sub-tree
//     create and drop), each one redo-only SMO record (§11.5, §14.5): an ARIES
//     nested top action that a transaction's rollback never undoes
//     (PostgreSQL REL_18_7 BTP_INCOMPLETE_SPLIT, nbtree.h:84, for the
//     problem; GoGraph logs each SMO atomically instead).
//
// # Boundaries
//
// btree does not own index semantics, uniqueness policy, MVCC visibility of
// entries, the WAL record of a leaf change made by a transaction, or the
// reuse of freed pages. A leaf change is handed to the caller's [Logger],
// which logs it with its own blocks (undo tail, other trees, meta slots); a
// page a merge or drop unlinks is handed to the caller's [Reclaimer], which
// frees it once no reader can still hold its number (task 3436, §6, §15.6).
// Page I/O, latches, eviction and full-page images are store/pagecache's;
// the page allocator and the page header are store/pagefile's; record and op
// encodings are store/wal's.
//
// # Concurrency
//
// Readers use optimistic lock coupling (LeanStore/vmcache, MIT; 3390 C1, C4):
// every page is read with sync/atomic 64-bit loads, a child is entered before
// its parent is validated, and nothing is decoded as final until the frame
// version validates (§1.3, 3392 R1, R7). After a bounded number of failed
// attempts a reader parks on the frame's exclusive latch, and after a bounded
// number of park cycles it descends under shared latches. Writers descend
// optimistically and take the exclusive latch of the leaf only, re-checking
// its version; structure modifications latch top-down and left to right, then
// metadata pages in ascending page order (3390 C5, §15.1). There is no
// global lock.
//
// # Security
//
// Every offset, length, count and page number read from a page is checked
// overflow-safely before use; no value read from a page sizes an allocation;
// every loop is bounded by a constant derived from the page size or by the
// file extent (§1.4). A check that fails on a validated read is a typed
// corruption error wrapping pagefile.ErrCorrupt (§17).
package btree
