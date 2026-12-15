# ADR-016: Build the paged engine beside the current one, then switch and retire

## Status

Accepted (D16a, 2026-12-11). In progress: the paged engine is built and gated; the switch of the public constructors and the retirement of the old engine are not done (tasks 3466, 3497, 3469, 3470; ADR-020).

## Context

Replacing the storage engine touches `graph/lpg`, `cypher`, `store`, `search` and their tests. The TCK and the crash battery must stay green throughout (CLAUDE.md compliance mandates 1 and 2).

## Options considered

* a) Build the paged engine beside the current one behind the storage API; switch `lpg` and `cypher` when the TCK and the crash battery are green; then retire the old path.
* b) Transform `lpg` in place, structure by structure. Rejected: long periods with a partly migrated engine.
* c) Big-bang replacement. Rejected: no green checkpoint before the switch.

## Decision

a). The paged engine lives in new packages (`store/pagecache`, `store/pagefile`, `store/btree`, `store/record`, `store/undo`, `store/index`, `store/kernel`, `store/txn/pagedcommit`, `graph/lpg/paged`, `graph/index/count` durable files). `*lpg.Graph` reaches it through a backend hook (D547). The existing packages are changed only additively until retirement.

## Consequences

State at the time of writing:

* The TCK runs on the paged engine by default: 3897/3897 scenarios and 16006/16006 steps on both engines at `c9cde928`; `GOGRAPH_TCK_ENGINE=legacy` selects the old engine (D566).
* The crash battery was rewritten for the paged engine (task 3480, completed).
* `store.OpenCtx` opens a paged store (control file version 3) with the paged engine, but opens legacy stores, and creates a new store in an empty directory, with the old engine (`store/open.go:271-285`); `store.OpenPagedCtx` creates paged stores. `lpg.New` builds the old engine (ADR-003, ADR-030).
* Until retirement both engines ship and are maintained.

## References

* `store/open.go:271-285`; `store/paged_open.go`; `graph/lpg/backend.go`; `cypher/tck/world_test.go:28-29`.
* Task 3434 DECISION 4857; sprint 382 DECISION comments 513 (D16), 547, 567 (D566), 587 (D579), 588 (D580).
