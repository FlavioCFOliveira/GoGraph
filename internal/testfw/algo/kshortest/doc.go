// Package kshortest is the k-shortest-path battery of GoGraph's algorithm tests
// (rmp #3680): Yen's algorithm and the best-first loopless enumeration, with
// its deprecated aliases, against exhaustive enumeration
// (oracle.SimplePaths).
//
// # Responsibility and boundaries
//
//   - Reference and certificate: the answer holds the k cheapest paths, or all
//     when fewer exist, in ascending cost, each a distinct path of the graph.
//     The costs are unique; tied paths are not, so the cost vector is what is
//     compared. Yen's algorithm is judged on the graph with parallel arcs
//     collapsed to their minimum (node-simple paths), the enumeration on the
//     multigraph (arc-distinct paths).
//   - Metamorphic: the answer for k is a prefix of that for a larger k; scaling;
//     a heavier parallel arc; both algorithms agree on simple graphs.
//   - Duels: bare, Ctx, WithOpts, alias and Source entry points.
//   - Goldens: the networkx family yen.
//   - Errors: refused weights, cancellation, the pop, queue and memory budgets
//     with their partial answers, and revoked snapshots.
//
// Inputs have few enough simple paths to enumerate. The package holds test files
// only: no exported API.
//
// # Concurrency contract
//
// Every test is serial and the package holds no mutable package-level state.
package kshortest
