// Package core is the core-graph battery of GoGraph's test framework:
// test-only checks of the contracts and substrates every algorithm stands on.
// It has no production surface; everything lives in its test files.
//
// # Responsibility
//
// The conformance suites of internal/testfw/conform/graphconf are not run
// here: each implementation applies them from its own package's
// conform_test.go (graph/adjlist, graph/lpg, graph/lpg/paged,
// internal/lpgtest), as a Lucene implementation's test extends its base test
// case. This package holds:
//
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
// The tests are not parallel. The Mapper test owns its goroutines for the
// duration of the test.
package core
