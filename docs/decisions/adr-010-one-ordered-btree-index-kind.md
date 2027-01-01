# ADR-010: One ordered B+tree kind for every index

## Status

Accepted (D10a, 2026-12-11). Implemented.

## Context

The old engine has hash, B-tree and BSI (bit-sliced) indexes in RAM, the BSI rebuilt on open. On disk each kind would need its own page format, and RAM rebuilds break the RAM bound and the open-time bound (ADR-029). Catalogue needs N55, N57.

## Options considered

* a) One ordered B+tree kind serves hash and range indexes; BSI served by range scans or redesigned later.
* b) Re-host every kind (hash pages, BSI bit planes). Rejected: more code and formats.
* c) Hash and BSI as RAM caches rebuilt on open. Rejected: violates the RAM bound and O(WAL tail) open.

## Decision

a). One B+tree implementation (`store/btree`) with two node layouts (FIXED, SLOTTED) and two key formats (WORDS, BYTES) serves every tree of the store (task 3394 DECISION 4290). A property index of kind hash, B-tree or BSI is a SLOTTED BYTES tree keyed by the order-preserving encoded value followed by the entity id. The BSI kind keeps its DDL kind and wire format and is served by range scans and integer aggregation over the ordered index (`store/index/bsi.go`); no bit plane is stored and nothing is rebuilt on open (task 3440 DECISION 4711).

## Consequences

* One page format, one concurrency protocol and one WAL record family for all indexes.
* Equality seeks on a hash-kind index cost a B+tree descent instead of a hash probe.
* The old engine's BSI rebuild on open stays until retirement (task 3440 DECISION 4727).

## References

* `store/btree/` (`doc.go`, `format.go`, `tree.go`); `store/index/prop.go`, `store/index/keys.go`, `store/index/bsi.go`.
* `docs/storage-format-v1.md` §11, §12.6.
* Task 3394 DECISIONs 4290, 4294; task 3440 DECISIONs 4711, 4727; sprint 382 DECISION comment 507 (D10).
