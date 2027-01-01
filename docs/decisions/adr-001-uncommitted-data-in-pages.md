# ADR-001: Uncommitted data in pages (steal)

## Status

Accepted (D1a, 2026-12-11). Implemented in the paged engine.

## Context

The disk-primary engine (sprint 382, target R1) bounds RAM by a fixed page cache, so a transaction's writes cannot be required to stay in RAM until commit. The engine before R1 claims records at write time (first-updater-wins) and lets a transaction read its own writes; both must survive. Catalogue needs N31, N44, N64 (`docs/research/sprint-382/phase2-gap-analysis.md` §15).

## Options considered

* a) Write the newest uncommitted version in place, stamped with the writer's txid; a dirty page may be evicted once the WAL covers it (steal); recovery undoes losers.
* b) In place, no-steal. Rejected: transaction size bounded by the cache; long writers hold back the checkpoint redo point.
* c) Neo4j-style transaction state in RAM, applied after the WAL force. Rejected: first-committer-wins instead of first-updater-wins, a transaction-state overlay on every read, transaction size bounded by RAM.

## Decision

a). Every versioned record carries a stamp that holds the writer's txid with bit 63 set while uncommitted, and an undo pointer to the before-image. A write claims the record by stamping it; a concurrent writer that finds another transaction's in-flight stamp is refused or waits (first-updater-wins). Write-back of a dirty frame first forces the WAL to the page LSN (WAL-before-data), so an evicted page may hold uncommitted versions.

Refinement D570/D581: a record already carrying the writer's version with the same (txid, cid) is rewritten in place with no new undo record; a version from an earlier statement of the same transaction keeps its before-image.

## Consequences

* Transaction size is bounded by disk (undo store), not by RAM or the cache.
* Undo pages, rollback with CLRs and loser undo at recovery are required (ADR-004).
* Readers resolve stamps through the commit-status table and walk the undo chain for older versions (ADR-008).

## References

* `store/record/header.go` (stamp, undo pointer, cid); `store/record/claims.go` (claims, D1a/D8b/D19); `graph/mvcc/claim.go`, `graph/mvcc/txwait.go` (task 3426 DECISION 4613).
* `store/pagecache/pager.go:31-44`, `:614` (`WALGate.EnsureDurable` before write-back).
* `store/undo/rollback.go`, `store/undo/clr.go`.
* Sprint 382 DECISION comments 498 (D1), 574 (D570), 590 (D581).
