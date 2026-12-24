// Package memory is the memory budget battery of GoGraph's test framework:
// randomised, model-checked tests that saturation of the engine's memory
// bounds is answered with a typed error or backpressure, never a crash or a
// leak, modelled on the Apache Lucene test framework (RamUsageTester-style
// accounting assertions, MockDirectoryWrapper's tiny-RAM directories,
// @Monster-class large tests in their own layer).
//
// # Responsibility and boundaries
//
//   - internal/memtrack (TestBudgetModel, TestAccountShared, TestStatementGrants):
//     random reserve and release sequences on a budget's accounts equal a
//     model — a reservation succeeds exactly when it fits the shared remainder,
//     a refusal wraps ErrPoolExhausted and changes no balance, an over-release
//     is clamped — and no balance is ever negative; eight goroutines sharing
//     one account never exceed the remainder and return it whole; statement
//     grants respect the per-statement and pool limits and are returned at
//     Finish.
//   - internal/memlimit (TestAvailableLimit, TestHostMemory): the Go soft memory
//     limit, its one externally injectable input, is what Available reports
//     when it is resolved under the test; Remaining is Available minus the
//     reservation, clamped at zero; Host lies in (0, physical memory], the
//     physical memory read independently (sysctl hw.memsize on darwin,
//     sysinfo on linux).
//   - Cypher (TestStatementMemoryLimits): statements above
//     EngineOptions.MaxStatementMemory fail with ErrStatementMemoryExceeded and
//     above EngineOptions.MemoryBudget with ErrMemoryPoolExhausted, a failed
//     write leaves nothing, and the engine keeps answering and writing.
//   - Larger than the page cache (TestTinyCacheStore): a model-checked store
//     sixteen times a 64-page cache, written and read through it, equals the
//     model, evicts, and never returns ErrCacheExhausted.
//   - Nightly (nightly_test.go, TestLargerThanRAMNightly): the larger-than-RAM
//     scenario of internal/largerthanram — a store sixteen times its cache,
//     seed-regenerated data verified after every version and reopen, an index
//     built and sought through the cache, concurrent readers — on
//     engcfg-drawn options.
//
// It holds test files only (and this documentation): no exported API.
//
// # Lucene mapping
//
//   - RamUsageTester / accounting asserts → the memtrack model.
//   - MockDirectoryWrapper with a small RAM limit → the 64-page cache store.
//   - @Monster / nightly-only large tests → the nightly file.
//
// Deviations, each for a GoGraph reason: internal/memlimit reads the cgroup
// files and the physical memory through unexported functions and caches its
// answer once per process, so only the Go soft limit can be injected, and
// only before the first resolution (recorded on rmp #3666); the
// internal/largerthanram suite is a test-only package with fixed options and
// goroutine levels up to 1024, so the nightly file runs the same scenario
// under drawn options and the host cap of eight workers instead of invoking
// it.
//
// # Concurrency contract
//
// Tests run sequentially; TestAccountShared drives one account from the
// stress harness's goroutines. TestAvailableLimit sets the process memory
// limit through testfw.Env.SetMemoryLimit, which restores it. The package
// holds no mutable package-level state.
package memory
