// Package sssp is the shortest-path battery of GoGraph's algorithm tests
// (rmp #3679): Dijkstra, Bellman–Ford, A*, bidirectional Dijkstra,
// Floyd–Warshall, Johnson and all-pairs Dijkstra, each entry point against the
// independent references of internal/testfw/oracle.
//
// # Responsibility and boundaries
//
//   - Reference and certificate: distances equal the textbook Bellman–Ford's,
//     exactly, on exact weights of several numeric types; predecessors and paths
//     pass the shortest-path certificate; negative cycles are reported exactly
//     when the reference finds one.
//   - Metamorphic: scaling, potentials, subdivision, heavier parallel arcs,
//     reversal, an unreachable negative cycle.
//   - Duels: the Ctx, Into, On, Parallel, Source and Store variants and the
//     reusable SSSP engine against the CSR entry point.
//   - Goldens: the networkx families sssp, bellmanford and apsp, and the LDBC
//     Graphalytics SSSP reference when the datasets are on disk.
//   - Errors: refused weights and heuristics, short buffers, cancellation and
//     its granularity, memory budgets and revoked snapshots. With the build tag
//     gograph_debug, the documented panic on an integer distance overflow.
//
// Integer inputs keep every path sum inside the weight type, the documented
// precondition; only the gograph_debug test leaves it. The package holds test
// files only: no exported API.
//
// # Concurrency contract
//
// Every test is serial and the package holds no mutable package-level state.
package sssp
