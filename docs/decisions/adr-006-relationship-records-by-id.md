# ADR-006: Id-addressed relationship records

## Status

Accepted (D6b, 2026-12-11). Implemented.

## Context

Relationships need a stable identity for `id(r)`, properties and weights, and expansion must not read a relationship record when no relationship property is needed. Catalogue needs N40, N69.

## Options considered

* a) Global handles plus a handle → location B+tree. Rejected: one extra lookup per access.
* b) Relationship records addressed by id (src, dst, type, properties, version); adjacency entries carry the neighbour and the relationship id under a type.
* c) Node-scoped ids (Neo4j block format). Rejected: needs a special encoding for `id(r)`.

## Decision

b). A relationship record is a 64-byte slot in `rels.bin` holding the record header, `src`, `dst`, `type`, flags and a 16-byte tail for a fixed weight and the inline property block (`docs/storage-format-v1.md` §9.1); longer bodies go to a dynamic run, and a property block above `PropBlockMaxBytes` to an overflow chain (`PROPS_CHAIN`, D542). Inline adjacency entries are `(nbr, relID)` under a group header that carries the type; dense entries are keyed `(type, dir, nbr, relID)` (ADR-012). A relationship id is reused only after the purge of its delete has passed the horizon (§9.3).

## Consequences

* Expansion without relationship properties reads no relationship record.
* A weighted traversal reads the weight from the adjacency entry when the D18 copy is on (ADR-018), otherwise from the relationship record.
* The catalogue's "ids = old handles after migration" (N40) is superseded: migration assigns new ids (D549).
* D565/D567: changing an existing relationship's type returns `ErrRelTypeImmutable`; caller-chosen handles and per-pair ordinals return `ErrBackendUnsupported` on paged graphs.

## References

* `store/record/rel.go`, `store/record/relstore.go`, `store/record/relwriter.go`; `store/record/adjacency.go`.
* `docs/storage-format-v1.md` §9.
* Sprint 382 DECISION comments 503 (D6), 542 (D542), 549, 566 (D565), 570 (D567).
