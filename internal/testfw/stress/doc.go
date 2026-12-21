// Package stress is the concurrency stress harness of GoGraph's test
// framework, modelled on the Apache Lucene test framework's
// ThreadedIndexingAndSearchingTestCase (writer and reader threads sharing a
// failure flag, end state verified afterwards), TestStressIndexing2 (concurrent
// result compared with a serial one) and BaseTokenStreamTestCase.checkRandomData
// (the same seeded work re-run on several threads).
//
// # Responsibility and boundaries
//
// stress owns the mechanics of driving many goroutines against a component
// under test:
//
//   - [Run] spawns, for each concurrency level, that many goroutines running the
//     configured [Worker] functions round-robin, each with its own generator
//     derived from [testfw.Env.Fork] on the test goroutine before spawning. The
//     first worker error, panic or runtime.Goexit sets a shared stop flag,
//     cancels the workers' context and fails the test on the test goroutine.
//     A level that does not finish within its stall bound is reported as a
//     stall (the workers returned only after cancellation) or a deadlock (they
//     did not return at all), with every goroutine's stack.
//   - [SameAsSerial] runs the same seeded parts serially and then on one
//     goroutine each, and requires equal results part by part.
//   - [Levels] returns the published concurrency levels of the active test
//     layer.
//
// It owns no oracle: whether the end state is correct (no lost write, no
// phantom) is decided by the caller, which compares the component with its own
// serial model after Run returns. Goroutine leaks are detected by the
// per-test and per-package checks of testfw ([testfw.Begin], [testfw.Main]);
// Run itself leaves no goroutine behind except on a reported deadlock.
//
// # Concurrency levels and the host cap
//
// The mandate publishes readiness at 1, 8, 64, 256 and 1024 goroutines.
// [Levels] returns {1, 8} in the short layer, {1, 8, 64} in the soak layer and
// all five in the nightly layer. Run refuses, by failing the test, any level
// above [MaxShortLevel] in the short layer, so the default `go test` never
// starts more than eight goroutines per level; higher levels run only under
// the soak or nightly build tag (or SOAK_FULL=1 / GOGRAPH_NIGHTLY=1).
//
// # Concurrency contract
//
// Run, SameAsSerial and Levels must be called on the test goroutine, like the
// testfw.Env they receive. The values they return are owned by the caller.
// A [Goroutine] belongs to the goroutine it is handed to, except
// [Goroutine.Stopped], which is safe for concurrent use. [Config] and [Result]
// are plain values, safe for concurrent reads.
package stress
