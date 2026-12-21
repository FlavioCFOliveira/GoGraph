// Package engcfg draws random, semantically neutral engine configurations
// for GoGraph tests, modelled on the Apache Lucene test framework's
// newIndexWriterConfig, RandomCodec, newMergePolicy and setupCPUCoreCount: an
// ordinary functional test runs, from its seed, across many configurations of
// the paged storage engine and the Cypher planner, so configuration-dependent
// defects (tiny page caches, constant checkpoints, small WAL buffers, single
// workers, disabled planner rewrites) surface without dedicated tests.
//
// # Responsibility and boundaries
//
// engcfg owns the choice of the option fields whose godoc and
// paged.Options.Validate make them neutral: they change resource use, timing
// and plan shape, never the result of a correct engine. It draws:
//
//   - for paged.Options and store.Options: PageCacheBytes, MemoryBudgetBytes,
//     EvictionReserve, WriteBackWorkers, PrefetchWorkers, PrefetchQueueLen,
//     Streams (paged.Options only), CheckpointWALBytes, CheckpointInterval,
//     CheckpointRateBytesPerSec, WALBufferBytes, UndoRetentionBytes,
//     PurgeMaxTxs, PurgeMaxRecords, IOMode and WeightCopy; SyncLatency is
//     set from internal/synclatency for a caller that declared the
//     operating-system backend;
//   - for cypher.EngineOptions: PlanCacheCapacity, ParallelScanThreshold and
//     each planner toggle (Disable* and EnableCyclicIntersect);
//   - GOMAXPROCS in [1, 4], applied through testfw.Env.SetGOMAXPROCS.
//
// Semantic limits (MaxTxnOps, MaxTxUndoBytes, UndoSpaceLimit, PageSize,
// MaxResultRows, MaxResultBytes, MemoryBudget, MaxStatementMemory and the
// other result and memory limits of cypher.EngineOptions) are never drawn.
// Drawn values that could otherwise refuse a correct workload keep a floor:
// at least 64 undo streams and, with a memory budget, a shared remainder that
// admits at least 64 concurrent writers; an undo retention of at least 1 GiB;
// a WAL buffer of at least the default 16 MiB when the test suppresses
// [ChoiceSmallWAL]. Filesystems, the data directory and every other field
// remain the caller's.
//
// # Pins and suppressions
//
// GOGRAPH_TEST_PIN (testfw.Config.Pin) is a comma-separated list of
// key=value pairs that override the drawn value of one field each; an
// unknown key fails the test. Keys, with their fields and value syntax:
//
//	pagecache=<size>          PageCacheBytes
//	membudget=<size>          MemoryBudgetBytes
//	evictreserve=<int>        EvictionReserve
//	wbworkers=<int>           WriteBackWorkers
//	pfworkers=<int>           PrefetchWorkers
//	pfqueue=<int>             PrefetchQueueLen
//	streams=<int>             Streams (paged.Options only)
//	ckptwal=<size>            CheckpointWALBytes
//	ckptinterval=<duration>   CheckpointInterval (time.ParseDuration)
//	ckptrate=<size>           CheckpointRateBytesPerSec (negative: unbounded)
//	walbuf=<size>             WALBufferBytes
//	undoretention=<size>      UndoRetentionBytes (negative: disabled)
//	purgetxs=<int>            PurgeMaxTxs
//	purgerecords=<int>        PurgeMaxRecords
//	iomode=default|buffered|nocache|directio   IOMode
//	weightcopy=default|on|off WeightCopy
//	gomaxprocs=<int>          GOMAXPROCS, at least 1
//	fs=<name>                 the storage backend, read by the store factory ([Drawer.FS])
//	plancache=<int>           PlanCacheCapacity, not negative
//	parallelthreshold=<int>   ParallelScanThreshold, not negative
//	toggle.<Field>=on|off     one planner toggle of cypher.EngineOptions, by field name
//
// A size is a decimal integer of bytes with an optional KiB or MiB suffix.
// Pinned values are applied verbatim; a pinned combination that
// paged.Options.Validate refuses fails the test.
//
// A test that cannot support a choice declares it with [Drawer.Suppress]
// ([ChoiceTinyCache], [ChoiceDirectIO], [ChoiceMultiWorker],
// [ChoiceSmallWAL]): draws then avoid the choice, and a pin that forces it
// skips the test with a message naming the pin, the semantics of Lucene's
// @SuppressCodecs assumption.
//
// # Reproduction
//
// Every value is drawn from testfw.Env.Rand, so the test seed reproduces the
// configuration. Every draw also records its [Choice] with
// testfw.Env.AddNote, which puts every drawn field name and value on the
// NOTE line printed when the test fails.
//
// # Usage
//
//	func TestX(t *testing.T) {
//		env := testfw.Begin(t)
//		d := engcfg.New(t, env).Suppress(engcfg.ChoiceTinyCache)
//		popts, _ := d.Paged()
//		popts.FS = ...
//		eopts, _ := d.Engine()
//		...
//	}
//
// engcfg imports store, graph/lpg/paged and cypher, so it serves external
// test packages (package xxx_test) and the test packages of higher layers;
// an in-package test of those packages, or of their dependencies, cannot
// import it (Go rejects the cycle).
//
// # Concurrency contract
//
// A [Drawer] is NOT safe for concurrent use: like the testfw.Env it draws
// from, it belongs to the test goroutine. [Drawer.GOMAXPROCS] changes a
// process-wide setting and, like testfw.Env.SetGOMAXPROCS, panics in a
// parallel test. A [Choice] is an immutable value, safe for concurrent use.
package engcfg
