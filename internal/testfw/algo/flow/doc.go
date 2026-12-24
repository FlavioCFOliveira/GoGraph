// Package flow is the flow and cut battery of GoGraph's test framework (rmp
// #3688): it judges the maximum flows of search/flow (Dinic, Edmonds–Karp,
// push–relabel), its minimum-cost maximum flow and its global minimum cut by the
// oracles of internal/testfw/oracle.
//
// # Responsibility and boundaries
//
//   - R: the exhaustive minimum cut, an Edmonds–Karp over an explicit edge list,
//     successive shortest paths by Bellman–Ford, every bipartition of a small
//     graph;
//   - C: the witness of a global cut. The certificates of a flow read residual
//     capacities, which search/flow does not export: they are in
//     search/flow/certificate_test.go;
//   - M: scaled capacities and costs, reversal, useless arcs, merged parallel
//     arcs, node potentials, relabelling, a pendant vertex;
//   - D: the algorithms against each other, plain against Ctx;
//   - G: the networkx and scipy goldens of families maxflow, mincostflow and
//     mincut;
//   - errors: endpoints, capacity and cost overflow, malformed matrices,
//     negative cycles, cancellation with its partial results and granularity.
//
// Every algorithm changes the network it runs on, so each run builds its own.
// The package holds test files only (and this documentation).
//
// # Concurrency contract
//
// Every test is serial, and the package holds no mutable package-level state.
package flow
