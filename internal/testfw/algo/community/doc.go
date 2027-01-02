// Package community is the community-detection battery of GoGraph's test
// framework (rmp #3689). It judges Leiden (search/community: Leiden, LeidenCtx,
// LeidenStore), its weighted form (WeightedLeiden, WeightedLeidenCtx) and label
// propagation in its asynchronous and synchronous modes (LabelPropagation,
// LabelPropagationCtx, LabelPropagationStore, LabelPropagationLabelsCtx).
//
// # Responsibility and boundaries
//
// The package holds tests only; the references, certificates, duels and
// harnesses are those of internal/testfw/oracle, the networkx values those of
// internal/testfw/golden and the Graphalytics outputs those of
// internal/testfw/datasets.
//
// The algorithms run on csr.CSR.BuildSymmetric of the drawn graph, and the
// oracle reads the drawn graph itself, one arc being one edge.
//
// Maximising modularity is NP-hard and Leiden is a heuristic, so its partition is
// not compared with an expected one: it must be valid and connected, its
// modularity must lie between that of the singletons it starts from and the
// exact optimum, and planted cliques must be recovered. networkx 3.2.1 has no
// Leiden; the modularity of its Louvain partition is logged next to Leiden's,
// and compared with nothing. WeightedLeiden on integer weights must return the
// partition of Leiden on the multigraph that repeats each arc as often as its
// weight says, and is judged by that multigraph. Synchronous label propagation
// has one right answer and is compared exactly.
//
// # Concurrency contract
//
// The package exports nothing.
package community
