# ADR-008: Version stamp and undo pointer per record

## Status

Accepted (D8b, 2026-12-11). Implemented.

## Context

Snapshot isolation with record-granular first-updater-wins (ADR-001) needs version information per record. Adjacency entries are numerous, so per-entry version metadata multiplies their size. Statement-level stability of cursors over a transaction's own writes (Halloween protection) needs a per-transaction write sequence (gap analysis §13.7). Catalogue needs N37–N39, N42.

## Options considered

* a) Stamp and undo pointer per adjacency slot. Rejected: about 16 B per slot.
* b) Stamp and undo pointer per record; inline adjacency versioned as one block whose before-image goes to undo; dense-tree entries are records with their own stamps; the header carries a cid.
* c) Page-level version information only. Rejected: insufficient for record-granular first-updater-wins.

## Decision

b). Every versioned record (node, relationship, dense entry, schema entry, versioned user-key entry) starts with a 24-byte header of three little-endian words (`docs/storage-format-v1.md` §7.1):

* word 0 `stamp`: commit timestamp, `FrozenTS` (0), or the writer's txid with bit 63 set;
* word 1 `undoPtr`: location of the previous version's undo record, 0 = none;
* word 2: `cid` (bits 0–31), flags (32–39), id epoch (40–63).

24 B is the smallest word-aligned header that holds a 64-bit stamp, a 64-bit undo pointer and a 32-bit cid (task 3386 DECISION 4231, amended by 3394 DECISION 4282: the auxiliary byte became the epoch). A node's inline adjacency of all directions and types is versioned by the node header; one change copies the node body to undo. An own version is visible to a cursor iff its cid is below the cid the cursor captured at `Init`.

## Consequences

* Measured cost of the header (task 3386 FINDING 4219): each further 8 B of header adds 5–12 % of total footprint; total bytes per (node + edge) at H24: Portal BASE 181.3, RMAT 188.2.
* Block versioning costs about 1.35 ns and 16 B of undo per inline entry per change (FINDING 4230); the inline budget of ADR-012 caps it.
* Creating edge A→B claims both endpoint records (ADR-019).
* The live-topology journal and the CSR pair cache of the old engine are not needed by the paged engine.

## References

* `store/record/header.go`; `store/record/visibility.go` (cid rule, lines 15-50); `store/record/adjacency.go:23`; `store/record/dense.go:16-21`.
* `docs/storage-format-v1.md` §7, §8.5, §12.10.
* Task 3386 FINDINGs 4219, 4230, DECISION 4231; task 3394 DECISION 4282; sprint 382 DECISION comment 505 (D8).
