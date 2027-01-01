# ADR-007: One data file per store kind

## Status

Accepted (D7b, 2026-12-11). Implemented.

## Context

The paged engine needs a file organisation for records, dynamic values, dense adjacency, indexes and undo. Catalogue need N25.

## Options considered

* a) One data file with typed pages. Rejected.
* b) One file per store kind, each with its own page table.
* c) One data file plus a separate undo file. Rejected.

## Decision

b). A paged store directory holds the WAL (`wal.control`, `wal.d/`, `wal.lock`) and six data files under `pages/`: `nodes.bin` (kind 1), `rels.bin` (2), `props.bin` (3, dynamic runs and overflow chains), `dense.bin` (4), `index.bin` (5, every other B+tree) and `undo.bin` (6). Each file has an immutable header page 0 and a WAL-logged meta page 1. Creation commits by the durable rename of `wal.control` version 3.

## Consequences

* Growth and sequential I/O are per store kind; ring buffers and prefetch work per file.
* A control file version 3 without `pages/` is corruption; `pages/` without a control file is an uncommitted creation (D572).

## References

* `store/pagefile/format.go:59-91` (`FileKind`); `store/pagefile/datafiles.go`; `store/paged_open.go`.
* `docs/storage-format-v1.md` §3, §5.
* Task 3394 DECISION 4278; sprint 382 DECISION comments 504 (D7), 577 (D572).
