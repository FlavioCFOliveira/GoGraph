// Package concurrency is the concurrency battery of GoGraph's test framework:
// test-only applications of internal/testfw/stress to the components whose
// godoc promises safety under concurrent use. It has no production surface;
// everything lives in its test files.
//
// # Responsibility
//
// Each application drives one component from many goroutines at the levels
// of stress.Levels and checks the end state against a serial model or a
// serial re-run:
//
//   - graph/adjlist.AdjList: concurrent AddEdge and RemoveEdge, each goroutine
//     owning its source nodes, compared edge by edge with per-goroutine serial
//     models (a missing edge is a lost write, an extra one a phantom); with a
//     small Config.MaxShardCapacity, ErrShardFull must publish nothing and be
//     stable per source.
//   - graph/csr.CSR: lock-free readers of one snapshot, equal to a serial run
//     (stress.SameAsSerial).
//   - cypher.Engine: concurrent Run of read-only queries with a plan cache of
//     two entries (constant eviction), equal to a serial run.
//   - graph/generation.Publisher: concurrent Acquire/Release, Publish and
//     Close; a held generation is one that was published, its refcount is
//     positive while held and never negative, every refcount returns to zero,
//     and after Close Acquire returns nil and Publish ErrClosed.
//   - metrics.SetBackend: backend swaps during concurrent emission; every
//     emitted counter delta lands in exactly one backend.
//
// Each detector is shown to fire by a deliberately broken variant run in the
// same tests (a store that drops or duplicates writes, a backend that drops
// deltas).
//
// # Concurrency contract
//
// The tests are not parallel: the metrics application swaps the
// process-global backend, and each application owns its goroutines for the
// duration of its test.
package concurrency
