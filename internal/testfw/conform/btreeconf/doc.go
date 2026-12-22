// Package btreeconf is the conformance suite of GoGraph's B+tree
// (store/btree), the Go form of an Apache Lucene Base*TestCase: the B+tree
// package proves it honours its contract by calling Run from its own
// conform_test.go, with a Factory that builds the Directory and Forest under
// test over the page cache, WAL, page allocators and page reclaimer of a real
// paged store.
//
// # Responsibility and boundaries
//
// btreeconf owns the contract tests of the B+tree as storage format §11–§12.1
// and §12.10 and the store/btree godoc define it. Every row opens a fresh paged
// store on the crash-simulating disk (internal/testfw/simdisk) with engine
// options drawn by internal/testfw/engcfg and a page cache capped at 4 MiB
// (256 pages, so trees outgrow the cache and pages are evicted and re-read),
// builds the trees with the Factory, and checks against a sorted-map model:
//
//   - model/<layout>/<shape>: random inserts, updates, deletes and lookups,
//     each outcome (ErrKeyExists, ErrKeyNotFound, the found flag) as the model
//     predicts and full scans equal to the model, for SLOTTED BYTES user trees
//     of index.bin and FIXED WORDS dense sub-trees of dense.bin, over the key
//     shapes random, ascending, descending, shared prefix and maximum (keys of
//     MaxKeyBytes for BYTES, words near 2^64 for WORDS), which drive the
//     split and merge pathologies uniform keys hide (Lucene's BKD suites vary
//     data shape for the same reason);
//   - boundaries/<layout>: entries at the format's size limits (§11.2–§11.4):
//     SLOTTED entries of exactly MaxEntryBytes accepted and one padded word
//     more refused with ErrEntryTooLarge, keys above MaxKeyBytes refused, FIXED
//     keys and values of the wrong width refused with ErrInvalidKey, and trees
//     filled to exactly a leaf's capacity, one entry over it (split), several
//     leaves, then emptied (merges, root shrink);
//   - cursor/<layout>: Seek(k) lands on the first key ≥ k (present, absent,
//     below the minimum, above the maximum), iteration is strictly increasing,
//     [lo, hi) ranges equal the model's, and the end is reached exactly once
//     (Next keeps returning false with a nil Err);
//   - unique/<layout>: InsertUnique runs its check on every entry of the
//     prefix run (across leaves) and on nothing else, rejects with
//     ErrUniqueViolation and ErrUniqueWait leaving the tree unchanged, and
//     refuses an exact duplicate with ErrKeyExists;
//   - empty-key: a SLOTTED tree stores, finds and scans the 0-byte key and the
//     store passes storecheck; gated by testfw.AwaitsFix while the disagreement
//     it found is open (btree accepts the key, storecheck refuses it; rmp
//     #3651 FINDING 6899), and the other rows draw keys of at least one byte;
//   - reclaim: deleting every entry of a multi-level tree, dropping and
//     releasing a user tree, and dropping an emptied dense sub-tree hand pages
//     to the Reclaimer, which frees them;
//   - reopen: every user tree and dense sub-tree, and the dense root layer,
//     survive a clean close and reopen with their contents;
//   - crash/<kind>: after a host crash (before or after a checkpoint) or a
//     process kill, the recovered trees equal the model after some prefix of
//     the operations that includes every operation the WAL had made durable;
//   - concurrent/<layout>: seven readers run Seek, range and Get against one
//     writer (optimistic lock coupling under splits, merges and eviction) and
//     never observe keys out of order or a torn value; the final tree equals
//     the writer's model.
//
// Every row ends by closing the store and running internal/testfw/storecheck
// at level 2 (LevelStructure), which must report zero findings.
//
// The user trees are index trees the store creates through
// paged.Graph.CreateIndex, so their ids lie below the user-tree high-water of
// index.bin's meta page (§5.4) that storecheck verifies; the suite never
// writes a node carrying their labels, so the index layer never touches them.
// Leaf changes are logged as redo-only SYS records (btree.RecordLogger).
//
// It does not construct the trees: the caller's Factory does, so a test can
// hand it a deliberately broken composition. It owns the store, its crash and
// reopen, the WAL syncs and checkpoints the crash rows need, and the model.
//
// # Lucene mapping
//
//   - BaseIndexFileFormatTestCase / BasePointsFormatTestCase (an abstract suite
//     each format subclass runs) → Run, called from store/btree's
//     conform_test.go with its Factory.
//   - BKD tests' data shapes (all-equal, low cardinality, shared bounds) → the
//     key shapes of the model rows.
//   - CheckIndex after every test that writes → storecheck level 2 after every
//     row.
//   - MockDirectoryWrapper.crash() → the crash rows on simdisk.
//   - ThreadedIndexingAndSearchingTestCase (readers against a writer) → the
//     concurrent rows.
//
// Deviation: no Caps argument, because store/btree has a single
// implementation and no optional capability to declare.
//
// # Concurrency contract
//
// Run must be called on the test goroutine; its rows run serially as subtests
// and call the Factory on the subtest's goroutine. The concurrent rows drive
// one tree from eight goroutines, which store/btree documents as safe. The
// package holds no mutable package-level state.
package btreeconf
