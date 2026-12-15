# ADR-017: One memory budget

## Status

Accepted (D17a, 2026-12-11). Implemented.

## Context

R1 bounds the process's memory: the page cache, query memory and RAM-resident metadata (page table, commit-status table, caches) must fit one configured limit. Catalogue need N23.

## Options considered

* a) One budget; the page cache size is fixed at open; the remainder is shared by query memory and RAM metadata.
* b) Query memory borrows cache frames (DuckDB). Deferred: more complex.
* c) Independent per-consumer limits. Rejected: no single bound; contradicts R1.

## Decision

a). `memtrack.NewBudget(total, pageCacheBytes)` (`internal/memtrack/budget.go:86`) reserves the page-cache arena once and exposes the remainder as one pool. Statements draw from it through `Pool.Begin`; metadata consumers draw through named accounts (`Budget.Account`, at most 64). A refusal wraps `memtrack.ErrPoolExhausted`. There is no fixed split between query memory and metadata; both draw by demand (task 3457 DECISION 4395). The public knobs are `PageCacheBytes` and `MemoryBudgetBytes` (`lpg.Config`, `paged.Options`, `store.Options`).

Refinements: write transactions are admitted before their working buffers are allocated, with an admission limit `min(undo streams, max(1, a share of the budget ÷ a per-writer estimate))`, and explicit transactions take a slot at their first write (D613, D617, D618).

## Consequences

* Measured by the larger-than-RAM acceptance (task 3486): store 19× the cache, peak footprint 135 MiB against a 144 MiB bound.
* A consumer that needs more than the remainder receives a typed error (ADR-011, ADR-014).

## References

* `internal/memtrack/budget.go`; `internal/memlimit`; `graph/lpg/paged/admission.go`; `graph/lpg/config.go`.
* Task 3406 DECISION 4352; task 3457 DECISIONs 4394, 4395; sprint 382 DECISION comments 514 (D17), 627 (D613), 631 (D617), 632 (D618), 635.
