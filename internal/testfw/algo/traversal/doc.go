// Package traversal is the traversal and reachability battery of GoGraph's
// algorithm tests (rmp #3678): breadth-first search (plain, direction-optimising,
// bidirectional and semi-external), depth-first search, topological sort,
// strongly and weakly connected components and transitive closure, each entry
// point against the independent references of internal/testfw/oracle.
//
// # Responsibility and boundaries
//
//   - Reference and certificate: every answer on graphs of every oracle domain
//     equals the textbook algorithm's and passes the certificate, including
//     sources and endpoints outside the id space.
//   - Metamorphic: relabelling, arc order, parallel arcs, self-loops, disjoint
//     unions, reversal, and interleaved isolated nodes and ghost slots.
//   - Duels: the Ctx, On, Parallel, Source and Store variants against the CSR
//     entry point.
//   - Goldens: the networkx families bfs, topo, scc, wcc and closure, and the
//     LDBC Graphalytics reference outputs when the datasets are on disk.
//   - Errors: cancellation and its granularity, memory budgets, revoked
//     snapshots, cycles, unreachable endpoints and closed readers.
//
// The direction-optimising search runs on symmetric projections only, its
// documented input. The package holds test files only: no exported API.
//
// # Concurrency contract
//
// Every test is serial and the package holds no mutable package-level state.
package traversal
