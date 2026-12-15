# ADR-004: ARIES-lite recovery

## Status

Accepted (D4a, 2026-12-11). Implemented.

## Context

Steal (ADR-001) puts uncommitted versions on disk, so recovery must undo losers as well as redo committed work. Open time must stay bounded by the WAL tail, not by the store (ADR-029). Catalogue needs N27, N29, N64.

## Options considered

* a) ARIES-lite: physiological redo guarded by the page LSN, full-page images against torn pages, logical undo of losers with compensation log records (CLRs).
* b) Redo-only physiological. Rejected: pairs only with no-steal.
* c) Keep the logical WAL with Neo4j-style undo-then-redo. Rejected: derived structures must be recomputed during replay.

## Decision

a), in this shape (`store/recovery/paged.go`):

1. One forward pass from the redo position P0 of the last checkpoint; each page's first record after P0 is a full-page image or an init block (ADR-013), so a torn page is never read before it is replaced. Redo of a record applies only when the page LSN is older. Each op stream is validated whole and applied to a private copy of the frame.
2. The active-transaction table is rebuilt from the checkpoint record and the records after each shard's capture position.
3. The clock floor and the per-stream txid high-waters are restored.
4. Count deltas are replayed after redo (D602: the count tree opens only after redo).
5. Every loser is registered ABORTING in the commit-status table and queued to the rollback pool. **No loser is undone before open returns** (task 3394 DECISION 4303): readers see ABORTING stamps as invisible and read the before-image; writers wait on the txid. The rollback pool undoes losers with CLRs and an END record after open.

A torn final WAL frame is a clean end of log; a CRC, magic, version or size failure is an unclean tail reported in `PagedOutcome.TailErr`; container corruption is fail-stop (task 3447 DECISIONs 4762, 4783).

## Consequences

* Open reads the pages the WAL tail touches, not the pages a large loser touched (ADR-029).
* Rollback of a loser competes with foreground work after open; `Close` during it stops at a CLR boundary and records the loser in the final checkpoint.

## References

* `store/recovery/paged.go` (algorithm comment lines 1-75; `RecoverPaged`, `registerLoser`); `store/recovery/paged_redo.go`; `store/undo/rollback.go`, `store/undo/clr.go`.
* `docs/storage-format-v1.md` §15.7.
* Task 3394 DECISION 4303; task 3447 DECISIONs 4762, 4783; sprint 382 DECISION comments 501 (D4), 612 (D602).
