// Package largerthanram holds the larger-than-RAM acceptance suite of the paged
// engine (sprint 382 task 3486, catalogue need N102;
// docs/research/sprint-382/phase2-gap-analysis.md §11; decisions D20, D28, D29).
//
// # Responsibility
//
// The package proves the sprint goal — graph size bounded by disk, not RAM —
// on a store at least sixteen times its page cache: every read, write and
// search answers what a correctness oracle computes, the process's memory
// stays within the store's budget plus a fixed overhead, the page cache faults
// and evicts, no operation fails with pagecache.ErrCacheExhausted, and opening
// the store reads fewer than 1 % of its pages. Its tests are soak-layer
// (testlayers.RequireSoak) and must run with their data on a real disk, the
// documented real-disk exception of docs/test-layers.md.
//
// The non-test code of the package is the process-memory probe the tests
// assert on ([Footprint]); it is not part of any production path. The
// crashchild subdirectory is the child program the kill -9 test runs.
//
// # Boundaries
//
// The package owns no engine code: it drives the paged store only through its
// public surfaces (store.OpenPagedCtx, store/txn, cypher, search,
// graph/csr/storecsr, store/csrfile) and reads the engine's own counters
// (store/pagecache, store/checkpoint) to prove what happened.
package largerthanram
