# ADR-009: Unversioned index entries rechecked at the reader's snapshot

## Status

Accepted (D9a, 2026-12-11). Implemented.

## Context

Indexes on disk must answer at any snapshot without a RAM fallback. The old engine keeps a latest-committed index and falls back to a scan (`DescribesSnapshot`) when the index does not describe the reader's snapshot; on disk that scan becomes O(label) I/O. Catalogue need N55.

## Options considered

* a) Unversioned candidate entries, rechecked against the record at the reader's snapshot; stale entries removed by purge (PostgreSQL).
* b) Versioned index entries. Rejected: larger index, more write I/O.
* c) Latest-committed index plus the `DescribesSnapshot` fallback scan. Rejected: the fallback is an O(label) disk scan.

## Decision

a). Token-index bitsets and property-index entries are candidates. Every candidate is rechecked against the version the reader's snapshot sees: the version must exist, carry the index's label or type, and hold the indexed value in the same key form (oversized entries confirmed on the full encoding, ADR-021). The index purger runs ahead of the record purger and removes only entries no surviving version justifies, one `PURGE REMOVE` record each (task 3438 DECISION 4678).

Refinement D554: a reader uses an index only at snapshots at or after the index's ONLINE commit timestamp.

## Consequences

* Every index hit costs a record read; label-set intersection is not used on the paged engine because the rechecks make it slower than the smallest-label scan (D583).
* Readers never fall back to a full scan because of index lag.
* Exceptions: the user-key index carries version stamps (ADR-023); counts use their own protocol (ADR-024).

## References

* `store/index/doc.go`; `store/index/recheck.go`; `store/index/purge.go`.
* `docs/storage-format-v1.md` §12.5, §12.6, §15.6.
* Task 3438 DECISIONs 4677, 4678; sprint 382 DECISION comments 506 (D9), 554, 592 (D583).
