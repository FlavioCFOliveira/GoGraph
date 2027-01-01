// Package crash is the crash and recovery battery of GoGraph's test framework:
// randomised, model-checked crash loops over a paged store, crashes during
// recovery, and real SIGKILLs of a writing child process, modelled on the
// Apache Lucene test framework (TestCrash, MockDirectoryWrapper.crash() in
// every test, TestIndexWriterOnJRECrash).
//
// # Responsibility and boundaries
//
// The battery verifies the Durability and Atomicity of CLAUDE.md mandate 2
// across the commit, checkpoint, recovery and undo paths:
//
//   - the in-process loop (TestCrashRecoveryLoop): a store from
//     internal/testfw/storetest with a small checkpoint trigger runs a
//     randgen workload mirrored into the reference model
//     (internal/testfw/model); every filesystem operation after a drawn
//     operation count fails, as after a kill -9, or, under the
//     gograph_testpoint build tag, every operation after a drawn named test
//     point of store/wal, store/checkpoint or store/undo; the store is then
//     crashed (process kill, power loss, power loss with torn pages). On the
//     simulated disk a third of the crashes begin with a failed fsync of a file
//     or a directory, which loses what it should have written: the process dies
//     in it, a little later, or not at all, and the next one may read the lost
//     pages from the cache or find them gone. In half of the crashes the store is
//     crashed again a drawn number of operations into
//     the recovery that follows. After the final recovery and the rollback of
//     its losers the store must equal the last acknowledged model version, or
//     that version plus the one transaction in flight (never a part of it);
//     the workload then continues, up to three crashes per store, and the
//     storetest epilogue checks the closed store with storecheck at level 3;
//   - the detector (TestDurabilityDetector): the same loop over a WAL whose
//     fsyncs lie must fail, proving the loop can see a lost commit;
//   - real kills (TestKillLoop): a child process started through
//     internal/subproc writes to a store on the operating system and prints
//     the id of every acknowledged commit; the parent sends SIGKILL after a
//     drawn delay, reopens the store, requires every acknowledged commit and
//     no partial transaction, and checks the store with storecheck at
//     level 3;
//   - kills beside schema changes (TestKillBesideSchemaChanges): the child also
//     builds and drops indexes and a UNIQUE constraint, rolls back, and moves
//     the relationships of nodes to the dense tree; the parent kills it again
//     and again on one store and compares reads by an index with scans.
//
// It holds test files only (and this documentation): no exported API.
// The named-crashpoint battery of internal/crashinject (make
// test-crashinject) is a separate battery and is not changed by this one.
//
// # Lucene mapping
//
//   - TestCrash (crash, reopen, CheckIndex, repeat) → the in-process loop
//     with up to three crashes per store and the storetest epilogue.
//   - MockDirectoryWrapper.crash() (unsynced files lost or corrupted) →
//     storetest.Store.Crash on internal/testfw/simdisk: process kill, power
//     loss, power loss with torn pages.
//   - TestIndexWriterOnJRECrash (a JVM killed while indexing) → TestKillLoop.
//
// Deviations, each for a GoGraph reason: the recovered store is compared with
// a reference model, version by version (ACID Durability and Atomicity, which
// Lucene's commit-point model does not need); a crash is injected at a drawn
// filesystem operation or named test point instead of at a random time, so a
// failure reproduces from its seed; a second crash lands inside recovery
// (recovery must be idempotent, which Lucene's read-only commit loading does
// not exercise).
//
// # Concurrency contract
//
// The cycles of TestCrashRecoveryLoop run in parallel (at most eight at once)
// except under the gograph_testpoint tag, where the process-wide test-point
// hook forces them to run one at a time. TestKillLoop runs its kills one at a
// time. The package holds no mutable package-level state beyond the
// subproc registration made in an init function.
package crash
