// Package lifecycle is the store lifecycle and migration battery of GoGraph's
// test framework: randomised and table-driven tests of how a paged store is
// opened, closed, created in bulk and migrated from the previous engine,
// modelled on the Apache Lucene test framework (random index states opened
// through MockDirectoryWrapper, TestIndexWriterOnJRECrash-style creation
// crashes, CheckIndex after each, back-compat index fixtures).
//
// # Responsibility and boundaries
//
//   - The format gate (TestFormatGate): one row per directory state of
//     docs/storage-format-v1.md §3.3 — absent, empty, a closed paged store,
//     a legacy control file, a legacy WAL without control file, legacy WAL
//     segments, data files without control file, pages.tmp, the bulk staging
//     directory, control version 3 without pages/, foreign content and an
//     unclean WAL tail — opened through the faultfs wrappers; every refusal
//     carries its documented error and performs no write (no write-class
//     operation, an unchanged directory tree, no handle left open).
//   - Close (TestCloseConcurrent, TestCloseContext, TestOpenCloseCycles):
//     DB.CloseCtx is idempotent and safe from eight goroutines at once;
//     a cancelled or expiring context behaves as its documentation states;
//     100 open/close cycles leave no goroutine or file handle behind.
//   - Bulk creation (TestBulkVersusIncremental, TestBuildCrashAtTestPoints):
//     the same random graph built by store/bulk.Build and by transactions
//     gives stores equal to one reference model, both clean at storecheck
//     level 3, with BuildStats counting the input; the Loader fed the same
//     relationships as a stream builds the same adjacency; under the
//     gograph_testpoint tag a crash at each bulk test point leaves a store
//     the open refuses as uncommitted or opens complete.
//   - Migration (TestMigrateFixtures, TestMigrateFrozenFixtures,
//     TestMigrateBitFlips, TestSnapstreamRoundTrip): the committed legacy
//     fixtures migrate through internal/migrate (or are refused with the
//     documented error), bit-flipped legacy inputs return typed errors or
//     migrate to the unflipped content, never a panic, and the streamed
//     snapshot reader of internal/snapstream returns what the whole-file
//     readers of store/snapshot return.
//
// It holds test files only (and this documentation): no exported API.
//
// # Lucene mapping
//
//   - MockDirectoryWrapper write tracking → faultfs operation counts and a
//     directory digest for the zero-write refusals.
//   - TestBackwardsCompatibility (frozen old indexes opened by the current
//     build) → the legacy fixtures migrated by internal/migrate.
//   - CorruptingIndexOutput / TestIndexWriterExceptions on corrupt inputs →
//     the bit-flip loop.
//
// Deviations, each for a GoGraph reason: legacy stores cannot be generated
// (store/snapshot exports no Capture constructor and
// internal/migrate/legacylog has no writer), so the migration rows use the
// committed fixtures only; the snaprestore sinks have no round trip of their
// own (they are interfaces implemented by internal/migrate), so the round trip
// is the streamed reader against the whole-file readers.
//
// # Concurrency contract
//
// Rows that open stores run in parallel, at most eight at once, except under
// the gograph_testpoint tag, whose process-wide hook runs the crash rows one
// at a time. The package holds no mutable package-level state.
package lifecycle
