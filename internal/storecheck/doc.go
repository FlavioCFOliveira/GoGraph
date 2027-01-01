// Package storecheck is the offline consistency checker of a store, behind
// check.Verify and the test framework: the counterpart of Apache Lucene's CheckIndex
// (lucene/core/src/java/org/apache/lucene/index/CheckIndex.java), which the
// Lucene test framework runs on every index directory a test closes
// (tests/store/BaseDirectoryWrapper.close) and whose coverage
// BaseIndexFileFormatTestCase.testCheckIntegrityReadsAllBytes proves.
//
// # Responsibility
//
// storecheck reads a closed paged store — the six data files under pages/
// and the write-ahead log — through the two filesystem seams of the engine
// (pagefile.FS and the WAL seam, [WALFS]), verifies it against
// docs/storage-format-v1.md, and returns a [Report] whose every [Finding]
// names its level, file, page, byte offset and kind. It never writes: data
// files are opened with os.O_RDONLY and WAL files are opened read-only through
// the log reader.
//
// It does not open, recover or repair a store, run purge, or decide when a
// test runs it; the store factory and the crash batteries of the framework do.
//
// # Levels
//
// Each level includes the levels below it.
//
//   - [LevelChecksum] (Lucene level 1, checksums): page 0 of every data file
//     (§5.1) and its store id against the WAL control file (§3); the CRC32C of
//     every page with the all-zero rule (§1.8, §4.3); the common page header
//     and its type for the file and position (§4.1–§4.2); the WAL control file
//     version (§3.1) and every retained frame through the WAL read path, each
//     payload decoded as a v5 record (§14.1–§14.2). A torn final frame is
//     reported as [KindTornTail], which is benign; every other log failure is
//     corruption.
//   - [LevelStructure] (Lucene level 2, integrity): meta pages (§5.2) and id
//     high-waters (§5.4); space maps (§6) against the pages they describe;
//     every B+tree of index.bin and dense.bin (§11, §12.1, §12.10): node
//     headers, key order within a node and within the parent's separators,
//     sibling chains, uniform height, FIXED and SLOTTED bounds, no page
//     reached twice or from two trees, every allocated tree page reachable;
//     the pages each index.bin bulk-load anchor slot names (§5.2), walked
//     level by level and claimed as that pending load's; the undo directory and every stream's pages (§13.1–§13.2); dynamic
//     pages and runs (§10.1); node and relationship slots and bodies (§7.1,
//     §8, §9).
//   - [LevelCrossRef] (Lucene level 3, slow cross-checks): relationship
//     endpoints against node records; inline and dense adjacency against the
//     relationships (§8.5, §12.10) with dense degree counters; property
//     blocks, values and chains (§8.4, §10); tokens, schema and user keys
//     (§12.2–§12.4); token and property indexes in both directions
//     (§12.5–§12.6); UNIQUE, NOT NULL and PROPERTY TYPE constraints; the count
//     store against a recount (§12.7); statistics bundles (§12.8); free ids
//     (§12.9); undo transactions, version stamps and page LSNs against the
//     last checkpoint and the end of the log (§7, §13.3, §14.6); every
//     dynamic run and ALLOCATED overflow-chain page of props.bin against the
//     versions, before-images and system chains that reference it, so storage
//     purge can no longer free is reported (§10, §15.6; outofline.go).
//
// # Precondition and the WAL tail
//
// Level 1 holds for every store that no process has open. For the levels above it
// the store must have been closed cleanly; a store that crashed must have
// been opened (recovery) and closed again before it is checked, which
// check.Verify does in memory ([Input.OnlyClosed]). Even then
// the data files are not the whole state: Close's final checkpoint folds the
// count deltas after its redo position (§15.3 step 3), so the folded pages
// live only in the WAL. Level 1 therefore redoes every retained record at or
// after the control file's checkpoint redo position into an in-memory page
// overlay (§14.3, §14.4, §15.7 step 4) — full-page images, WILL_INIT
// rebuilds, and op blocks applied iff the page LSN is below the record's, by the
// code recovery applies them with (internal/pageredo) —
// and every level reads that overlay before the files. A page the tail
// rebuilds from an image or an init may be torn on disk (§15.7); its CRC
// is not verified.
//
// Purge need not have run: a level-3 candidate entry (token-index bit,
// property-index entry) is legal while a version reachable through the live
// undo history justifies it or a no-flip record there still orders purge to check
// it again (§13.3, recheck.go states the limit), and a record whose head stamp belongs to a loser
// of the end of the log is read at its committed predecessor. An undo
// pointer is followed only to an UPDATE of the same target written by the
// transaction that wrote the version, as purge frees undo pages and the
// allocator reuses them; the out-of-line accounting follows the same rule
// (outofline.go). The checker must not run while a store has the directory
// open: no transaction may be in flight, as a chain an in-flight transaction
// allocated is referenced only by its CHAINALLOC undo record.
//
// # Lucene mapping
//
//   - CheckIndex.Level (MIN_LEVEL_FOR_INTEGRITY_CHECKS = 2,
//     MIN_LEVEL_FOR_SLOW_CHECKS = 3) → [Level].
//   - CheckIndex.Status with one SegmentInfoStatus per segment → [Report] with
//     one [Finding] per defect, located by file, page and byte offset instead
//     of by segment and field.
//   - CheckIndex.checkIndex failing loudly with the exact failing structure →
//     [Check] keeps going after a finding, so one run reports every corrupt
//     structure, and [Report.OK] is the verdict.
//   - testCheckIntegrityReadsAllBytes → this package's own test, which wraps
//     both seams with faultfs and proves a level-2 check reads every byte of
//     every data file and WAL file.
//
// Deviations: Lucene's CheckIndex can repair (exorciseIndex); storecheck never
// writes. TestUtil.checkIndex runs CheckIndex with 2–5 threads; [Check] runs
// on the calling goroutine (one store, levels that depend on each other).
//
// # Bounds
//
// Every loop is bounded by a file's page count or a format constant; a page
// number read from a page is checked against the file's page count before it
// is read. At most [MaxFindings] findings are kept ([Report.Truncated]), and at most 100 benign ones. The
// level-3 indexes of a store (tree entries, live records) are held in memory:
// storecheck is a test tool sized for test stores.
//
// # Concurrency contract
//
// [Check] is safe for concurrent use with distinct inputs or with inputs that
// only read the same directory; it starts no goroutine. A [Report] is a plain
// value owned by the caller.
package storecheck
