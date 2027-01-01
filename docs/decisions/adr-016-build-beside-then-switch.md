# ADR-016: Build the paged engine beside the current one, then switch and retire

## Status

Accepted (D16a, 2026-12-11). Implemented. The persistence switch is done (tasks 3466/3497, D632, D637): `store.OpenCtx` opens and creates only paged stores, and refuses a legacy store with `ErrLegacyFormat` naming `cmd/gograph-migrate`. The in-memory switch is done: `lpg.New` builds the paged engine and the old engine was deleted in `821f116a` (task 3532, D638, D642). `graph/adjlist` is no longer storage (task 3469) and no exported `lpg` identifier names an `adjlist` type (task 3470).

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

* The TCK runs on the paged engine only; the legacy engine selection (`GOGRAPH_TCK_ENGINE=legacy`, D566) went with the old engine.
* The crash battery was rewritten for the paged engine (task 3480, completed).
* `store.OpenCtx` opens and creates paged stores only, as `store.OpenPagedCtx` does; a legacy store (WAL control version 1 or 2, or a WAL without a control file) is refused with `*LegacyFormatError` wrapping `ErrLegacyFormat` (`store/open.go`, `store/paged_open.go`; storage format §3.3).
* `lpg.New` builds the paged engine (ADR-003, ADR-030); one engine ships.

## References

* `store/open.go`; `store/paged_open.go`; `graph/lpg/graph.go`; `graph/lpg/backend_data.go`.
* Task 3434 DECISION 4857; sprint 382 DECISION comments 513 (D16), 547, 567 (D566), 587 (D579), 588 (D580), 655 (D638), 659 (D642).
