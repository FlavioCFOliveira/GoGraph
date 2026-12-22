// Package storetest is the persistence test store factory of GoGraph's test
// framework: the single entry point through which a test obtains a paged
// store, the counterpart of the Apache Lucene test framework's newDirectory()
// with MockDirectoryWrapper and its CheckIndex-on-close (Lucene study
// principle 6: every test that touches storage also tests crash consistency).
//
// # Responsibility
//
// Open gives a test a store whose every environmental choice is drawn from the
// test seed and recorded on the NOTE line the framework prints on failure:
//
//   - the backend: the crash-simulating in-memory disk
//     (internal/testfw/simdisk) with probability 3/4, the operating system
//     under testfw.Env.TempDir (the RAM drive when TMPDIR points there) with
//     probability 1/4 (sprint 384 DECISION 733); GOGRAPH_TEST_PIN=fs=sim|os
//     pins it, and WithBackend states a test's requirement;
//   - the engine options, drawn by internal/testfw/engcfg in one of the two
//     forms store.OpenPagedCtx accepts (store.Options or paged.Options);
//   - the fault-injecting, handle-tracking wrappers of internal/testfw/faultfs
//     around both filesystem seams, transparent unless WithFaults configures
//     rates or a quota; page-0 immutability (storage format §5.1) is always
//     checked, and fsync is disabled with probability 1/4 on the operating
//     system, where no host crash is simulated.
//
// Store.Crash simulates a process kill (both backends) or a host crash
// (simdisk only, optionally with torn pages), and Store.Reopen recovers the
// store; with WithModel the recovered state is compared with the reference
// model (internal/testfw/model) at every reopen.
//
// When the test ends, the epilogue registered by Open runs:
//
//  1. a store the test left open fails the test with the stack of the call that
//     opened it, and is closed;
//  2. a failed test is left uncrashed and its simdisk image is written as files
//     under a kept testfw.Env.TempDir directory;
//  3. otherwise a crash kind is drawn (none, process or host, 1/3 each;
//     host with torn pages rarely, simdisk only), the store is crashed and
//     reopened (recovery), checked against the model (Durability: every
//     acknowledged commit is present; Atomicity: no unacknowledged transaction
//     is partly present), closed, and checked offline by
//     internal/testfw/storecheck at level 3 (level 2, rarely, above 10^5
//     entities). A reopen refused with *store.UncleanPagedError fails the test
//     unless the test declared WAL corruption (Store.ExpectUncleanWAL).
//
// It does not generate workloads, decide what a test asserts, or repair a
// store.
//
// # Lucene mapping
//
//   - LuceneTestCase.newDirectory (random Directory implementation) → Open
//     (random backend); newIndexWriterConfig(random) → the engcfg draw.
//   - MockDirectoryWrapper random IOExceptions, disk full and open-file
//     tracking → the faultfs Controller (WithFaults, Store.Faults); open
//     handles and page-0 violations are checked at every successful Close.
//   - MockDirectoryWrapper.crash() → Store.Crash; the crash
//     MockDirectoryWrapper.close() runs before CheckIndex → the epilogue's
//     drawn crash.
//   - checkIndexOnClose / TestUtil.checkIndex → storecheck in the epilogue.
//   - the "Directory not closed" failure with the allocation stack of
//     LuceneTestCase's closeable resources → step 1 of the epilogue.
//
// Deviations, each for a GoGraph reason: a model comparison after recovery
// (ACID Durability and Atomicity, which Lucene's segment model does not need);
// host crashes only on simdisk (an operating-system page cache cannot be made
// to lose unsynced writes); the failing test's simdisk image dumped to disk
// (Lucene's in-memory directories are lost; a GoGraph image is what a storage
// defect is diagnosed from); the faultfs platform traits ShuffleReadDir,
// Extras, WindowsSemantics, VirusChecking and HandleLimit stay off (the
// pagefile.DirFS seam promises sorted listings; the faultfs Extras DECISIONs
// keep extra entries off; the engine does not target Windows semantics; a
// handle limit below the index sort's fan-in refuses correct work).
//
// # Concurrency contract
//
// A Store belongs to the test goroutine, like the testfw.Env it draws from:
// Open, Close, Crash, Reopen, Ack and Driver must be called there and never
// concurrently. The graph, opened store and filesystem controller a Store
// returns are safe for concurrent use as their own packages document, and
// other goroutines may operate on them while the test goroutine crashes the
// store (their operations then fail). The package holds no mutable
// package-level state.
package storetest
