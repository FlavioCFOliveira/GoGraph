//go:build gograph_testpoint

// Package tpoint drives GoGraph's named test points from in-process tests,
// on the model of Lucene's IndexWriter.testPoint with the TestPointInfoStream
// of RandomIndexWriter: a test yields, injects a fault, records, or holds a
// goroutine exactly at a protocol boundary, where generic random yields
// rarely land.
//
// # Responsibility
//
// The test points are the existing [crashpoint.Breakpoint] calls of the
// production code; this package adds no call site. Under the
// gograph_testpoint build tag Breakpoint calls the hook installed by
// [crashpoint.SetHook], and [Install] installs one that runs a list of
// actions for the duration of a test:
//
//   - [Yield] calls runtime.Gosched with a probability, drawn from the
//     test's seeded generator;
//   - [FailAt] calls a function on the n-th hit of one point, for example to
//     arm a fault-injecting file system's next failure;
//   - [Barrier] holds every goroutine that reaches one point until released;
//   - [Record] keeps the ordered list of points hit;
//   - [Last] keeps the most recently hit point.
//
// Every file of the package carries the gograph_testpoint build tag: run its
// users with go test -tags gograph_testpoint. Without the tag Breakpoint is
// the production no-op and no hook can run.
//
// # Concurrency contract
//
// The hook is process-wide: one test at a time may install it, and such a
// test must not call t.Parallel (Install panics when a hook is installed).
// Actions run on the goroutines that reach the points, concurrently, inside
// production code paths whose locks they may hold; every action is safe for
// concurrent use. [Install] must be called on the test goroutine.
//
// # Test points
//
// The production test-point names, by package (a test asserts this list
// equals the names found by scanning the module's non-test files outside
// cmd/, internal/crashinject and internal/crashpoint).
//
// store/wal:
//
//   - wal.appendrun.frame-emitted
//   - wal.control-v2.renamed-pre-dirfsync
//   - wal.control-v2.tmp-pre-rename
//   - wal.control.renamed-pre-dirfsync
//   - wal.control.tmp-written-pre-rename
//   - wal.migrate.control-written-pre-seal
//   - wal.migrate.sealed-pre-first-v2-frame
//   - wal.rollover.old-flushed-pre-fsync
//   - wal.rollover.switched-pre-first-frame
//   - wal.segment.spare-created-pre-dirfsync
//   - wal.sync.pre-datasync
//   - checkpoint.control-renamed-pre-dirfsync
//   - checkpoint.control-tmp-pre-rename
//   - checkpoint.legacy-stub-renamed-pre-dirfsync
//   - checkpoint.unlink-done-pre-dirfsync
//   - checkpoint.unlink-partial
//   - backup.control-renamed-pre-dirfsync
//   - backup.control-tmp-pre-rename
//
// store/checkpoint:
//
//   - checkpoint.paged.flushed
//   - checkpoint.paged.marked
//   - checkpoint.paged.recorded
//   - checkpoint.paged.synced
//
// store/btree:
//
//   - btree.root-layer.meta-opened
//
// store/undo:
//
//   - undo.purge.advance-logged
//   - undo.purge.record-purged
//   - undo.rollback.clr-logged
//
// store/bulk:
//
//   - bulk.build.adjacency
//   - bulk.build.indexes
//   - bulk.build.nodes
//   - bulk.build.published
//   - bulk.build.relationships
//
// store/snapshot:
//
//   - snapshot.publish.archived-pre-rename
//   - snapshot.publish.renamed-pre-dirfsync
//
// internal/migrate:
//
//   - migrate.build
//   - migrate.gate
//   - migrate.identity
//   - migrate.publish
//   - migrate.renamed
//   - migrate.replay
//   - migrate.sort
//   - migrate.stream
//
// cypher:
//
//   - cypher.intx.batch-committed
package tpoint
