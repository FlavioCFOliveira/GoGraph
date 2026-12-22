// Package betweenness is the betweenness-centrality battery of GoGraph's test
// framework (rmp #3682). It judges every entry point of the unweighted and the
// weighted Brandes algorithm of search/centrality: Betweenness and
// WeightedBetweenness with their Ctx, Store, Parallel, ParallelCtx and
// ParallelStore forms.
//
// # Responsibility and boundaries
//
// The package holds tests only; the references, certificates, duels and
// harnesses are those of internal/testfw/oracle and the networkx values those of
// internal/testfw/golden.
//
//   - Reference: exact rational betweenness of the arc multigraph, from powers
//     of the multiplicity matrix (unweighted) and from the enumeration of every
//     minimum-weight path (weighted), on every input domain.
//   - Metamorphic: the scores of the reversed, duplicated, relabelled, padded,
//     united and rescaled graph, judged against the reference of the original.
//   - Duels: serial against context, parallel and store forms.
//   - Goldens: networkx 3.2.1 on simple graphs, directed and undirected.
//   - Errors: refused weights, cancellation once per source, budgets,
//     projections and revoked snapshots.
//
// # Concurrency contract
//
// The package exports nothing.
package betweenness
