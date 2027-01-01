// Package matching is the matching and assignment battery of GoGraph's test
// framework (rmp #3687): it judges search.HopcroftKarp, with its Ctx and Store
// variants, and search.Hungarian, with its Ctx variant, by the oracles of
// internal/testfw/oracle.
//
// # Responsibility and boundaries
//
//   - R: Kuhn's augmenting paths for the size of a maximum matching, and the
//     exhaustive minimum over every injection for an assignment;
//   - C: Kőnig's vertex cover for a matching, the absence of an improving
//     exchange for an assignment;
//   - M: added arcs, disjoint unions, permutations; row and column shifts,
//     transposition and scaling;
//   - D: plain against Ctx, Store against CSR;
//   - G: the networkx and scipy goldens of families matching and assignment;
//   - errors: bounds and shapes, non-finite costs, cancellation, budget and
//     revoked snapshots.
//
// The two sides of a matching are separate copies of the ids, as the godoc of
// search.HopcroftKarp states, so an arc between two left ids is accepted. The
// package holds test files only (and this documentation).
//
// # Concurrency contract
//
// Every test is serial, and the package holds no mutable package-level state.
package matching
