// Package isolation is the isolation and visibility battery of GoGraph's test
// framework: randomised concurrent histories of the paged engine checked for
// the anomalies snapshot isolation forbids, monotonic visibility, snapshot
// stability and serial equivalence, plus seeded truth tables of the timestamp,
// visibility and wait primitives. It is modelled on the Apache Lucene test
// framework's TestStressNRT (writers publish committed values to a model,
// readers open a fresh view and must see at least them) and
// TestStressIndexing2 (a concurrent result compared with a serial one).
//
// # Contract under test
//
// Snapshot isolation (CLAUDE.md mandate 2, docs/isolation-design.md): one
// consistent snapshot per transaction, no uncommitted or partial write
// visible, first-updater-wins with mvcc.ErrSerializationConflict, and write
// skew (A5B) permitted. The history oracle is internal/anomaly at level
// anomaly.SnapshotIsolation, which forbids G0, G1a, G1b, G1c, G-single and
// G-nonadjacent and reports write skew as permitted, never as a violation.
//
// # Responsibility and boundaries
//
//   - History checker: workers from internal/testfw/stress run explicit
//     transactions over a store from internal/testfw/storetest; every key
//     carries a monotone version token, every transaction records its reads,
//     writes, start and commit instants and outcome, and each round's history
//     is classified. A failing round dumps its history under testfw.Env.TempDir.
//     The detector row shows the checker reporting a reader that reads the
//     newest committed value instead of its snapshot's.
//   - Hubs (TestHubReads, rmp #4033): overlapping transactions add and delete the
//     relationships of a few nodes around the number at which they leave the record of the
//     node; every read inside a transaction equals a model of its snapshot and its writes.
//     One goroutine runs them all, so the seed alone decides the order.
//   - Serial replay: on workloads where every writer writes every key it reads
//     (so snapshot isolation equals serializability), the committed writers
//     replayed in commit-timestamp order into the reference model
//     (internal/testfw/model) reproduce every recorded read and the final state
//     (model.AssertEqual).
//   - Visibility: a reader that captured a committed value v then opens a new
//     snapshot finds at least v; repeated reads inside one snapshot are equal;
//     group sums and the two adjacency directions of a relationship are always
//     consistent; deleted keys stay deleted and never-created keys never appear.
//   - Scenario catalogue: the 158 deterministic MVCC scenarios of
//     internal/isolationtest/catalogue, each run over every interleaving it
//     declares on a fresh in-memory paged graph and diffed against its golden
//     transcript, plus the blocking contract of the goldens (DML never blocks;
//     DDL waits only for older snapshots).
//   - Truth tables: mvcc.Visible and mvcc.Conflicts against their definition;
//     mvcc.Clock frontier monotonicity and contiguity under concurrent
//     publication; mvcc.Horizon against the minimum active start; mvcc.Gate
//     exclusion and withdrawal; mvcc.WaitTable outcomes per blocker state;
//     engine waits bounded by mvcc.DefaultWaitBudget and free of deadlock on
//     wait-for cycles; internal/waitstate and the internal/clock Fake against
//     their documentation.
//
// It holds test files only (and this documentation): no exported API, no
// production change.
//
// # Concurrency contract
//
// Tests are not parallel, except the catalogue's scenario subtests, which run
// in parallel, at most 8 at a time, each on its own graphs. Each test owns the
// goroutines stress.Run starts for it; the levels are those of stress.Levels
// ({1, 8} in the short layer, 64 in soak, 256 and 1024 in nightly). The
// package holds no mutable package-level state.
package isolation
