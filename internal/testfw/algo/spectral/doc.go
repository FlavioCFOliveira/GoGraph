// Package spectral is the spectral-centrality battery of GoGraph's test
// framework (rmp #3683). It judges PageRank (search/centrality: PageRank,
// PageRankCtx, PageRankStore, PageRanker.Run and RunFrom, PageRankBudget),
// semi-external PageRank (search/extern: PageRank, PageRankCtx), personalised
// push PageRank (PersonalisedPushPageRank with its Ctx and Source forms),
// eigenvector centrality and Katz centrality (with their Ctx and Store forms).
//
// # Responsibility and boundaries
//
// The package holds tests only; the references, certificates, duels and
// harnesses are those of internal/testfw/oracle, the networkx values those of
// internal/testfw/golden and the Graphalytics outputs those of
// internal/testfw/datasets.
//
// # Tolerances
//
// Every algorithm here stops an iteration on a step size, so an answer is
// compared within the distance that step implies, never within a chosen
// epsilon:
//
//   - PageRank: d/(1−d)·Tolerance in L1 (oracle.PageRankStepBound), plus 1e-12
//     for rounding.
//   - Katz: the last step is below Order·Tolerance in L1, so x − αAᵀx misses the
//     constant β by at most α·maxIn·Order·Tolerance, and oracle.KatzBound turns
//     that residual into a distance. Scaling two vectors of norm at least β·√L
//     to unit norm at most doubles their distance over β.
//   - Eigenvector: with B = I + Aᵀ and ν the norm of the last product,
//     ‖Bx − νx‖₂ = ‖B(x − x′)‖₂ ≤ ‖B‖₂·Order·Tolerance, and ‖B‖₂ is at most
//     1 + √(maxIn·maxOut). For a symmetric connected graph oracle.DavisKahanBound
//     turns the measured residual into an angle to the Perron vector.
//   - Two runs of the same non-negative iteration agree component by component
//     within the rounding of their steps.
//
// # Concurrency contract
//
// The package exports nothing.
package spectral
