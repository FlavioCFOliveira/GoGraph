// Package cypherpaths is the battery of the Cypher path operators in GoGraph's
// algorithm tests (rmp #3690): shortestPath and allShortestPaths,
// variable-length expansion and the fused cyclic expand, judged against
// exhaustive enumeration of trails (oracle.Trails).
//
// # Responsibility and boundaries
//
//   - Engine: statements over a random store run on a cypher.Engine, and their
//     paths, decoded to relationship sequences, equal the reference: one of the
//     shortest trails for shortestPath, all of them for allShortestPaths, every
//     trail in the length range for a variable-length pattern, every ordered
//     triple of distinct relationships for a triangle.
//   - Operators: the paged operators the planner builds and the in-memory
//     operators of cypher/exec (forward-only, two-sided and single-source tree
//     searches) answer the same input rows and are judged by the same reference;
//     the traversal caps refuse exactly the runs that exceed them.
//   - The leapfrog intersection csr.Intersector, up to csr.MaxIntersectWays
//     ranges, against set intersection.
//
// The planner builds the paged operators only, so an implementation is selected
// by constructing its operator, not by an engine option; pruning and the cyclic
// expand are switched by cypher.EngineOptions.
//
// What openCypher does not settle is not judged by the reference: a shortest path
// from a node to itself without a condition (its operators are only compared with
// each other; one with a condition is judged, rmp #4137). A lower bound above 1 is
// refused by the front end. The package holds test files only: no exported API.
//
// # Concurrency contract
//
// Every test is serial and the package holds no mutable package-level state.
package cypherpaths
