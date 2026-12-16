# ADR-005: Dense node and relationship ids with deferred reuse

## Status

Accepted (D5b, 2026-12-11). Implemented. The unused id-preservation phase (`IDAllocator.Preserve`, `FinishPreserve`, `ErrIDOrder`, `ErrIDPreserve`) was deleted by task 3470.

## Context

Record addressing by id must be arithmetic (id → page, slot) and must not leave holes. Ids freed by deletes must be reusable without letting an old snapshot see a reused id as the deleted entity. Catalogue needs N33, N41.

## Options considered

* a) Keep `idx<<8 | shard` (`graph/mapper.go`). Rejected: holes when shards are unbalanced.
* b) Dense ids from an allocator, reused only past the oldest-snapshot horizon; the user-key index separate.
* c) Dense ids without reuse. Rejected: files grow without bound under churn.

## Decision

b), implemented in `store/pagefile/ids.go`:

* Two id spaces, node and relationship; property, overflow and undo space is page-addressed (task 3416 DECISION 4553).
* Id 0 is never allocated; the first id is `FirstID = 1` (D550).
* Fresh ids come from a per-undo-stream extent of one record page; the durable high-water is raised by a WAL-logged `META_SET` with max semantics.
* Freed ids enter the persistent free-id trees (`FREE_NODE_IDS`, `FREE_REL_IDS`) only through purge, after the deleting transaction has passed the horizon; an id epoch in the record header (`docs/storage-format-v1.md` §7.5) guards reuse; D558 bumps the epoch on the purge of a rolled-back insert so a restart cannot free the id twice.
* Ids of deleted entities are reused (D586); durable identity across reuse comes from hidden keys (D585, D599).
* The user-key → id map is the separate user-key store (ADR-023).

## Consequences

* Migration does not preserve old ids (D549); every reference is translated.
* The allocator has no id-preservation phase: migration translates ids instead (D549).

## References

* `store/pagefile/ids.go`; `store/record/freeids.go`, `store/record/epoch.go`.
* `docs/storage-format-v1.md` §5.4, §7.5, §12.9, §15.6.
* Task 3416 DECISION 4553; sprint 382 DECISION comments 502 (D5), 549, 550, 558, 595 (D585), 596 (D586), 609 (D599).
