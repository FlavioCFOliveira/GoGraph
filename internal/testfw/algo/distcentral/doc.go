// Package distcentral is the distance-centrality and diameter battery of
// GoGraph's algorithm tests (rmp #3681): closeness and harmonic centrality
// (package search/centrality) and the exact diameter of package search, against
// all-pairs breadth-first search.
//
// # Responsibility and boundaries
//
//   - Reference: closeness scores are equal bit for bit, because the reference
//     applies the documented formula to equal integers; harmonic scores within
//     the rounding bound of a sum of n reciprocals; the diameter exactly.
//   - Metamorphic: isolated nodes rescale the scores (Order, not the live
//     count, enters the formula) and ghost slots do not; relabelling; reversal
//     gives the incoming convention; a pendant vertex raises the diameter by the
//     documented amount; components after the first do not count.
//   - Duels: the Ctx variants, the Store variants under every projection, and
//     the batched parallel sweeps of components of 1024 vertices or more against
//     GOMAXPROCS=1.
//   - Goldens: the networkx families closeness, harmonic and diameter.
//   - Errors: cancellation, its granularity and the bounds a cancelled diameter
//     run reports, memory budgets, projections and revoked snapshots.
//
// The diameter runs on symmetric projections only, its documented input. The
// package holds test files only: no exported API.
//
// # Concurrency contract
//
// Every test is serial: one sets GOMAXPROCS for its own duration. The package
// holds no mutable package-level state.
package distcentral
