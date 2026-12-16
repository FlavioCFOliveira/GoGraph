# ADR-026: Migration code in internal/migrate

## Status

Accepted (D26, 2026-12-11). Implemented.

## Context

Stores of the old engine (published snapshot plus a logical WAL of frame versions 2–4) must be converted to the paged format. The conversion is offline and one-off. Raised by tasks 3464 and 3465.

## Options considered

* a) A new package `internal/migrate`, internal so it adds no public API.
* b) Place it in `store/recovery` or `store/txn`. Rejected: mixes one-off migration with the live recovery path.
* c) A public package. Rejected: adds API surface.

## Decision

a). `internal/migrate` owns the migration orchestration: the gate, external sorts bounded by a fixed chunk, the identity map from old node ids to new dense ids, the legacy undirected fold, the split of multi-typed relationships into one relationship per type (D551), the WAL tail step, the normalisation of tails only the old engine can replay (D549), and crash-safe publication. `cmd/gograph-migrate` is its only user. The paged store is built by `store/bulk` and written by the paged commit path. Node and relationship ids are not preserved (D549).

## Consequences

* The package retires with the old engine (ADR-016).
* Migrated stores get new ids; every reference is translated.

## References

* `internal/migrate/doc.go`, `migrate.go`, `extsort.go`, `tail.go`; `cmd/gograph-migrate`.
* Task 3465 DECISIONs 4956, 4957, 4958, 4985, 4986, 5007; sprint 382 DECISION comments 525 (D26), 543, 549, 551.
