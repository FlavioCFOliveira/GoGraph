// Package core is the core-graph battery of GoGraph's test framework:
// test-only checks of the contracts and substrates every algorithm stands on.
// It has no production surface; everything lives in its test files.
//
// # Responsibility
//
//   - Conformance invocations of internal/testfw/conform/graphconf:
//     RunGraph over graph/adjlist.AdjList (with its bounded shard capacity)
//     and over internal/lpgtest.Projection (through a write-forwarding
//     adapter), RunGraphV2 over graph/lpg.Graph, RunView over the views of
//     graph/lpg/paged.Graph (paged.ReadView, concurrent readers), each paged
//     engine opened with randomised options (engcfg).
//   - graph/csr against a randomised arc-list model: FromArrays and Validate
//     (valid arrays accepted, each malformed shape refused with
//     ErrMalformedCSR), the BuildFromAdjList variants, BuildReverse,
//     BuildSymmetric's rules, LiveMask, Intersector k-way intersection,
//     OrderRuns and FromRunsBudget (a refused budget leaves the arrays
//     untouched and the account balanced).
//   - graph/codec round trips over biased values for every provided Codec and
//     WeightCodec, truncated and garbage input refused with ErrDecode and
//     never a panic, and the fuzz target FuzzCodec.
//   - ds.UnionFind and ds.UnionFindSlice against a naive partition.
//   - graph.Mapper contracts: MapperShardOf deterministic, watermarks
//     monotone and exact, and no id issued twice under eight concurrent
//     interners with an IDReserver installed.
//
// Every check is an error-returning function, and a detector test feeds
// each one a deliberately broken input or implementation to show it fires.
//
// # Concurrency contract
//
// The tests are not parallel. The Mapper test and RunView's
// concurrent-readers test own their goroutines for the duration of the test.
package core
