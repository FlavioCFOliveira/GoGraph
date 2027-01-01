# ADR-023: User-key index entries carry version stamps

## Status

Accepted (D23, 2026-12-11). Implemented.

## Context

The user-key store maps a caller's key of type `N` to a dense node id (ADR-005) and back. Two transactions interning the same key must receive one id, and a key created by an uncommitted transaction must be "unborn" to others, as in the old engine. Raised by task 3424.

## Options considered

* a) Versioned entries in the key → id tree.
* b) Unversioned entries with recheck, as in ADR-009. Rejected: the index decides the id assignment, so a recheck cannot repair a wrong assignment.

## Decision

a). Two system trees in `index.bin`: `ID_BY_KEY` (tree 5) with versioned entries carrying the record header, and `KEY_BY_ID` (tree 4) unversioned. Writers of one key serialise on a context-aware key stripe. User decisions of 2026-12-11 (D544): keys start with a short/long marker byte so the two key forms never collide; no new key-size limit, and purge frees long key chains with a resumable cursor; re-interning a key whose node was deleted revives the same id while it is unpurged, and purge does not release an id whose key was re-interned.

## Consequences

* Key interning participates in snapshot isolation and in rollback.
* Each interned key costs a versioned entry plus a reverse entry. The nodes that Cypher creates have none since rmp #4246: their key is derived from the node record (`docs/design-derived-node-keys.md`).

## References

* `store/record/userkeys.go`, `store/record/userkeychain.go`, `store/record/userkeypurge.go`.
* `docs/storage-format-v1.md` §12.4.
* Task 3394 DECISION 4285; task 3424 DECISIONs 4632, 4633, 4634, 4663, 4664, 4665; sprint 382 DECISION comments 522 (D23), 544.
