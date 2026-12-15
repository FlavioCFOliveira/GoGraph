# Architecture Decision Records

This folder records the architecture decisions in force for GoGraph's disk-primary paged engine (sprint 382, target R1: bounded off-heap page cache, paged data files, co-located node records with dense B+trees, a generic B+tree, MVCC with the newest version in place and undo pages, WAL-first ARIES-lite recovery, fuzzy checkpoints).

## Conventions

* One file per decision: `adr-NNN-<slug>.md`. The ADR number equals the sprint 382 decision number: ADR-001 records D1, ADR-030 records D30.
* Sections: Status, Context, Options considered, Decision, Consequences, Open points (only where they exist), References.
* Each ADR states the decision as implemented at the time of writing and cites the later decisions (D31–D624, sprint 382 `DECISION` comments) that refined it. Where the code does not yet implement a decision, Status says so and names the open task.
* Change history is not kept here; the repository history is the record.

## Sources

* Decisions D1–D19: `docs/research/sprint-382/phase2-gap-analysis.md` §14 and §18.
* Decisions D20–D30 and later refinements: `DECISION` comments on rmp sprint 382 (`rmp sprint comment-list 382 -r gograph --type DECISION`).
* Byte-level layouts: `docs/storage-format-v1.md`.

## Index

| ADR | Decision | Status |
|---|---|---|
| [ADR-001](adr-001-uncommitted-data-in-pages.md) | Uncommitted data in pages (steal) | Implemented |
| [ADR-002](adr-002-fallible-read-api.md) | Fallible reads in the public API | Partly implemented |
| [ADR-003](adr-003-one-engine-in-memory-mode.md) | One engine; in-memory mode over a temporary store | Partly implemented |
| [ADR-004](adr-004-aries-lite-recovery.md) | ARIES-lite recovery | Implemented |
| [ADR-005](adr-005-dense-node-ids.md) | Dense node and relationship ids with deferred reuse | Implemented |
| [ADR-006](adr-006-relationship-records-by-id.md) | Id-addressed relationship records | Implemented |
| [ADR-007](adr-007-one-file-per-store-kind.md) | One data file per store kind | Implemented |
| [ADR-008](adr-008-record-version-stamps.md) | Version stamp and undo pointer per record | Implemented |
| [ADR-009](adr-009-index-candidates-with-recheck.md) | Unversioned index entries rechecked at the reader's snapshot | Implemented |
| [ADR-010](adr-010-one-ordered-btree-index-kind.md) | One ordered B+tree kind for every index | Implemented |
| [ADR-011](adr-011-whole-graph-algorithm-memory.md) | O(V) state of whole-graph algorithms charged to the budget | Implemented |
| [ADR-012](adr-012-sparse-dense-adjacency.md) | Sparse inline adjacency and dense adjacency sub-trees | Implemented |
| [ADR-013](adr-013-full-page-images.md) | Full-page images in the WAL against torn pages | Implemented |
| [ADR-014](adr-014-pipeline-breaker-memory.md) | Pipeline-breaker memory: typed error, no spilling | Implemented |
| [ADR-015](adr-015-page-size.md) | Data-file page size of 16 KiB | Implemented |
| [ADR-016](adr-016-build-beside-then-switch.md) | Build the paged engine beside the current one, then switch and retire | In progress |
| [ADR-017](adr-017-one-memory-budget.md) | One memory budget | Implemented |
| [ADR-018](adr-018-weight-copy-in-adjacency.md) | Copy fixed-width edge weights into adjacency entries | Implemented |
| [ADR-019](adr-019-adjacency-conflict-granularity.md) | Node-level conflict granularity for inline adjacency | Implemented |
| [ADR-020](adr-020-retirement-phase.md) | A dedicated retirement phase for the old engine | In progress |
| [ADR-021](adr-021-oversized-index-keys.md) | Oversized index keys: prefix plus hash, with recheck | Implemented |
| [ADR-022](adr-022-token-storage.md) | Tokens in an on-disk B+tree; token creation never undone | Implemented |
| [ADR-023](adr-023-versioned-user-key-entries.md) | User-key index entries carry version stamps | Implemented |
| [ADR-024](adr-024-exact-counts-at-a-snapshot.md) | Exact counts at a snapshot | Implemented |
| [ADR-025](adr-025-transactional-schema-changes.md) | Schema changes commit or roll back with their transaction | Implemented |
| [ADR-026](adr-026-migration-package.md) | Migration code in internal/migrate | Implemented |
| [ADR-027](adr-027-checkpoint-rate-option.md) | Checkpoint rate option | Implemented |
| [ADR-028](adr-028-larger-than-ram-test-package.md) | The larger-than-RAM acceptance test in internal/largerthanram | Implemented |
| [ADR-029](adr-029-open-time-threshold.md) | Opening a store reads fewer than 1 % of its pages | Implemented |
| [ADR-030](adr-030-storage-neutral-lpg-config.md) | lpg.New kept, with a storage-neutral lpg.Config | Not yet implemented in `lpg.New` |
