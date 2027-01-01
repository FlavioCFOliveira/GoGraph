# ADR-011: O(V) state of whole-graph algorithms charged to the budget

## Status

Accepted (D11a, 2026-12-11). Implemented.

## Context

Whole-graph algorithms (PageRank, components, all-pairs paths, centralities) hold O(V) or larger state. CLAUDE.md forbids unbounded resources and requires a typed error or backpressure on saturation. Catalogue need N84.

## Options considered

* a) Charge the state to the shared memory budget; return a typed error when it does not fit.
* b) Page-cache-backed arrays (Neo4j `NumberArrayFactories`). Deferred.
* c) Unbounded. Rejected: forbidden by the bounded-resources mandate.

## Decision

a).

* Class B/C algorithms run on a budgeted CSR projection of a store snapshot: `storecsr.Build(ctx, src, filter, budget)` (`graph/csr/storecsr/storecsr.go:163`). The `<Algo>Store` entry points (31, e.g. `search.WCCStore`, `centrality.PageRankStore`) reserve the declared peak working set on a `*memtrack.Account` before the run and release it and the projection on every return path (`search/internal/storeproj`).
* Class A algorithms (BFS, Dijkstra and others) run on cursors through `search.AdjacencySource` with their state charged to the budget (`search.BFSSource`, `search.DijkstraSource`).
* A refused reservation returns an error wrapping `memtrack.ErrPoolExhausted`; a nil account returns `search.ErrNoBudget`.

## Consequences

* An algorithm whose projection and state exceed the remaining budget fails with a typed error instead of exhausting process memory.
* Out-of-core execution is recorded, not implemented (task 3467 DECISION 4849).

## References

* `graph/csr/storecsr/storecsr.go`; `search/internal/storeproj/storeproj.go`; `search/source.go:51`; `search/wcc.go:170`; `search/centrality/pagerank.go:1218`; `search/dijkstra.go:758`.
* Task 3460 DECISIONs 4764, 4897; task 3461 DECISION 4765; task 3467 DECISIONs 4848, 4849, 4854; sprint 382 DECISION comment 508 (D11).
