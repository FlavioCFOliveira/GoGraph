// Package metrics is the metrics and efficiency battery of GoGraph's test
// framework: tests of the observability surface (metrics, internal/metrics,
// internal/metrics/prometheus, docs/metrics.md) and of the efficiency facts
// that are part of correctness — every acknowledged commit is covered by a WAL
// fsync, group commit never issues more fsyncs than committers, documented
// zero-allocation paths allocate nothing — modelled on the Apache Lucene test
// framework (SerialIOCountingDirectory and MockDirectoryWrapper's sync
// tracking, RamUsageTester, assertions on IndexWriter's flush and merge
// counters).
//
// # Responsibility and boundaries
//
//   - Exposition (TestBackendSwap, TestExposition, TestMetricsDocumented):
//     Prometheus registries swapped through metrics.SetBackend while eight
//     goroutines emit lose and duplicate nothing; the exposition of a
//     registry populated by a store workload parses as text format 0.0.4
//     (names, labels, escapes, TYPE lines, histogram buckets), counters and
//     histogram counts never decrease between scrapes, and at quiescence the
//     page-cache gauges equal the frame census, the budget gauges equal the
//     budget, and the checkpoint's redo-distance gauge equals the WAL written
//     past the last redo point; every family the storage engine exposes is
//     listed in docs/metrics.md with its label set.
//   - Durability accounting (TestCommitSyncCoverage): with every operation of
//     the store's filesystem seams logged (faultfs), each acknowledged
//     commit's WAL writes are followed, before the acknowledgement, by a
//     successful fsync of the same file; with the WAL's fsyncs answered
//     without reaching the disk (faultfs LieOnSync) the same check reports
//     the commits as uncovered.
//   - Group commit (TestGroupCommitSyncs): N concurrent committers cause at
//     most N WAL fsyncs, 20 rounds per published level; the average for N = 8
//     is logged.
//   - Write amplification (TestWriteAmplification): data-file and WAL bytes
//     per committed logical byte are logged, not gated.
//   - Allocations (TestAllocsZeroSearchInto): search.DijkstraInto,
//     BellmanFordInto and AStarInto with pre-sized buffers allocate nothing,
//     asserted in a build without the race detector or coverage.
//
// It holds test files only (and this documentation): no exported API.
//
// # Lucene mapping
//
//   - MockDirectoryWrapper's unsynced-file tracking and crash → the ordered
//     faultfs log and the LieOnSync detector.
//   - SerialIOCountingDirectory / IO-count asserts → the fsync gate of group
//     commit.
//   - RamUsageTester and allocation asserts → AllocsPerRun on the Into
//     primitives.
//
// Deviations, each for a GoGraph reason: docs/metrics.md declares itself
// partial, so the documentation check covers the storage sections whose names
// it states were verified against the source, and asserts that every family
// the engine exposes there is documented — not that every documented family is
// exposed, since error and panic counters appear only when their path runs;
// no WAL-bytes gauge exists, so the WAL check uses the checkpoint's
// redo-distance gauge, the WAL a recovery would replay.
//
// # Concurrency contract
//
// metrics.SetBackend is process-global: the tests run sequentially and restore
// the no-op backend at their end. The package holds no mutable package-level
// state.
package metrics
