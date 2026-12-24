// Package euler is the Euler trail battery of GoGraph's test framework (rmp
// #3686): it judges search.Hierholzer and search.HierholzerUndirected, with
// their Ctx and Store variants, by the oracles of internal/testfw/oracle.
//
// # Responsibility and boundaries
//
//   - R: Euler's degree and connectivity conditions on the generated arc list
//     decide whether a trail exists, and whether it is closed;
//   - C: every returned trail uses each arc exactly once;
//   - M: reversal, relabelling, padding, duplicated edges, circuit rotation;
//   - D: plain against Ctx, Store against CSR;
//   - G: the networkx goldens of family euler;
//   - errors: cancellation and its granularity, budget and revoked snapshots,
//     asymmetric input of the undirected form.
//
// Random graphs are rarely Eulerian, so most inputs are built from a random
// walk with self-loops and parallel arcs, and near misses from those. The
// package holds test files only (and this documentation).
//
// # Concurrency contract
//
// Every test is serial, and the package holds no mutable package-level state.
package euler
