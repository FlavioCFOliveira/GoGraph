# ADR-021: Oversized index keys: prefix plus hash, with recheck

## Status

Accepted (D21, 2026-12-11). Implemented.

## Context

A B+tree entry has a maximum size (`BTreeMaxEntryBytes` = 4 072 B at 16 KiB pages), while property values and token names can be longer. The old engine indexes values of any length. Raised by task 3438.

## Options considered

* a) Store a fixed-size prefix and a hash of the full value; readers recheck candidates against the record.
* b) Store full keys out of line. Rejected: extra page reads per comparison.
* c) Refuse such writes with a typed error. Rejected: changes observable behaviour for long values.

## Decision

a). When an encoded value exceeds `MaxIndexValueBytes` (`BTreeMaxEntryBytes − 16` = 4 056 B), the key is `enc[0:256] ‖ SHA-256(enc)[0:16] ‖ id` and the entry carries `btree.FlagOversize`. Equality stays exact through the hash and the recheck; a range seek includes every entry whose prefix overlaps the bounds and rechecks it (same candidate-and-recheck family as ADR-009). The token store and the user-key store use the same form for long names and keys, each with a leading marker byte that keeps short and long key forms disjoint (D543, D544).

## Consequences

* Every value stays indexable; no extra overflow read per comparison.
* Range seeks over long values return more candidates to recheck.

## References

* `store/index/keys.go:102-137`; `store/pagefile/fileheader.go:40-42` (`IndexPrefixBytes`, `IndexHashBytes`); `store/record/tokens.go`; `store/record/userkeys.go`.
* `docs/storage-format-v1.md` §2.1, §2.2, §12.6.
* Task 3394 DECISION 4295; sprint 382 DECISION comments 520 (D21), 543, 544.
