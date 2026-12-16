# ADR-013: Full-page images in the WAL against torn pages

## Status

Accepted (D13a, 2026-12-11). Implemented.

## Context

A crash during a page write can leave a torn page that physiological redo cannot repair. Checkpoints must not block writers (ADR-027). Catalogue need N29.

## Options considered

* a) Full-page images (FPI) in the WAL (PostgreSQL).
* b) A double-write buffer file. Rejected: an extra write per page flush.
* c) Shadow paging at checkpoint (Kùzu). Rejected: conflicts with non-blocking fuzzy checkpoints.

## Decision

a). The first modification of a page after the FPI horizon logs the whole page image in the WAL record. The horizon equals the redo position P0 set when a checkpoint begins, and the writer re-checks the decision at reservation time (`wal.Writer.AppendRecordFPI`). Recovery installs the image without reading the page, so a torn page is never read (ADR-004).

## Consequences

* WAL volume after each checkpoint grows by one page image per first-touched page; at 16 KiB pages this is ×1.71–1.83 the 8 KiB volume at 10 k updates per checkpoint (task 3387 DECISION 4267).
* Checkpoint triggers favour longer intervals.

## References

* `store/wal/fpi.go` (`NeedsImage`, `FPIHorizon`, `AppendRecordFPI`); `store/pagecache/fpi.go`.
* `docs/storage-format-v1.md` §14.3, §15.2, §15.3.
* Task 3412 DECISIONs 4422, 4423; sprint 382 DECISION comment 510 (D13).
