// Package oracle is the graph-algorithm oracle of GoGraph's test framework:
// seeded input domains, independent reference implementations, certificates,
// variant duels and error-contract harnesses for the algorithms of package
// search and its subpackages, and for the Cypher path operators.
//
// # Responsibility and boundaries
//
// An algorithm battery draws a [Graph] from a [Domain], runs the production
// entry point on the [csr.CSR] built from it, and judges the answer here. The
// package does not list which entry points to test, does not read golden files
// (internal/testfw/golden does) and does not load datasets
// (internal/testfw/datasets does).
//
// Five kinds of judgement, named in the batteries by one letter:
//
//   - R, a reference: a different algorithm or a brute force written from the
//     definition ([BFS], [BellmanFord], [Betweenness], …). It reads only the
//     generated arc list — never a CSR — and calls no production algorithm;
//   - C, a certificate: checks an answer without trusting how it was computed
//     ([CheckSSSP], [CheckMatching], [CheckFlow], …) and returns an error naming
//     the first violation;
//   - M, a metamorphic relation: the transformations of [Graph]
//     ([Graph.Relabel], [Graph.Append], [Graph.Duplicate], …);
//   - D, a duel between variants of one algorithm ([Duel], [DuelParallel],
//     [DuelBuffers], [DuelSources], [DuelStore]);
//   - G, a golden, from internal/testfw/golden.
//
// # Conventions of GoGraph encoded here
//
// Three vertex counts differ: [Graph.N] is CSR.MaxNodeID, [Graph.Order] is
// CSR.Order (declared nodes: isolated ones included, ghost slots excluded) and
// [Graph.LiveCount] counts the nodes with an incident arc.
//
// Directed references read an arc as directed. Undirected references
// ([Coreness], [Triangles], [Blocks], [MinimumForest], [Modularity], …) read
// the same arc list as an undirected edge list, one arc being one edge — the
// "edge view" — while the production algorithm runs on [Graph.Symmetric], the
// projection CSR.BuildSymmetric builds: a non-loop arc becomes two arcs, a
// self-loop stays one, nothing is merged. Never pass g.Symmetric() to an
// undirected reference: it would count every edge twice.
//
// Values at ids without an incident arc ([GhostLabel], [GhostScore]) are -1 for
// the labels of WCC, Leiden and label propagation and 0 for coreness and every
// centrality; TopologicalSort and Tarjan omit such ids; all-pairs results and
// the transitive closure relate such an id to itself only.
//
// # Exactness
//
// Weights are dyadic rationals k/2^j bounded so that every sum an algorithm
// forms is exact ([WeightKind]); references compute in the weight type itself
// and compare with ==. The tolerances for the other comparisons are derived,
// not chosen; each helper cites its derivation.
//
// # Determinism
//
// Every generator is a pure function of its *rand.Rand and arguments, so a
// failure reproduces from the seed testfw prints. Maps are never iterated into
// a result.
//
// # Preconditions
//
// A call that violates a documented precondition (a vertex id out of range, an
// unsupported domain) panics with a message naming the argument, as package
// randgen does: it is a defect of the calling test.
//
// # Concurrency contract
//
// Every function is safe for concurrent use with distinct *rand.Rand values. A
// [Graph] and every returned value are plain data, safe for concurrent reads;
// no transformation modifies its receiver. The duel and error harnesses must be
// called on the test goroutine.
package oracle
