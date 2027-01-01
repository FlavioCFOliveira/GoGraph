// Package structure is the local-structure battery of GoGraph's test framework
// (rmp #3684). It judges k-core decomposition (search.KCore), triangle counting
// (search.CountTriangles and CountTrianglesParallel) and biconnected components
// with bridges and articulation points (search.HopcroftTarjanBCC), each with its
// Ctx and Store forms.
//
// # Responsibility and boundaries
//
// The package holds tests only; the references, certificates, duels and
// harnesses are those of internal/testfw/oracle, the networkx values those of
// internal/testfw/golden and the Graphalytics outputs those of
// internal/testfw/datasets.
//
// The algorithms are undirected: they run on csr.CSR.BuildSymmetric of the drawn
// graph, and the oracle reads the drawn graph itself, one arc being one edge.
// Triangle counting is judged on graphs without parallel edges only, the input
// its documentation requires; on multigraphs its variants are compared with each
// other.
//
// # Concurrency contract
//
// The package exports nothing.
package structure
