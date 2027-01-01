# ADR-029: Opening a store reads fewer than 1 % of its pages

## Status

Accepted (D29, 2026-12-11). Implemented and measured.

## Context

R1 requires that opening a store costs much less than reading the store. "Much less" is not checkable without a number. Raised by task 3486.

## Options considered

* a) Opening a store reads fewer than 1 % of the store's pages.
* b) An absolute time bound. Rejected: depends on the device.
* c) "Much less than" without a number. Rejected: not checkable.

## Decision

a). Open reads only the pages the WAL tail since the last checkpoint touches, the count entries of replayed deltas, the root-directory pages and one space-map page per group of `dense.bin` and `index.bin`. Losers are undone after open (ADR-004, task 3394 DECISION 4303). D614: the undo directory entry records a durable free-from position, so open reads no purged-but-unfreed undo pages; the purge goroutine frees them afterwards.

## Consequences

* Open cost is bounded by the WAL tail, not by the store size or a loser's size.
* Measured by `internal/largerthanram` (task 3486): a cold reopen read 10.7 % of pages when purge lagged before D614, and 0.038 % after it (sprint DECISION comments 628, 635).

## References

* `store/recovery/paged.go` (algorithm comment, final paragraph); `store/undo/purge.go:87-95`; `internal/largerthanram/largerthanram_test.go:157-174`.
* `docs/storage-format-v1.md` §13.2, §15.7.
* Task 3394 DECISION 4303; sprint 382 DECISION comments 528 (D29), 537, 628 (D614), 635.
