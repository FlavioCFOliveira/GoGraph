// Package mst is the spanning tree battery of GoGraph's test framework (rmp
// #3685): it judges search.PrimMST and search.KruskalMST, with their Ctx and
// Store variants, by the oracles of internal/testfw/oracle.
//
// # Responsibility and boundaries
//
//   - R: the exhaustive minimum over every spanning forest on small graphs, and
//     Kruskal's greedy rule over the generated edge list on larger ones;
//   - C: the cycle optimality of every returned tree and forest;
//   - M: weight shifts, strictly increasing transforms, relabelling, padding
//     with isolated and ghost ids, duplicated edges, disjoint unions;
//   - D: plain against Ctx, Prim against Kruskal, Store against CSR;
//   - G: the networkx goldens of family mst;
//   - errors: cancellation and its granularity, non-finite weights, budget and
//     revoked snapshots.
//
// The references read the drawn graph, one arc being one edge; production runs
// on its symmetric projection. The package holds test files only (and this
// documentation).
//
// # Concurrency contract
//
// Every test is serial, and the package holds no mutable package-level state.
package mst
