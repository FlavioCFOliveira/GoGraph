# ADR-012: Sparse inline adjacency and dense adjacency sub-trees

## Status

Accepted (D12a, 2026-12-11). Implemented. The threshold value was measured by task 3386.

## Context

Most nodes have few relationships per type; hubs have millions. Inline adjacency is the fastest to read but, under block versioning (ADR-008), costs undo proportional to its size on every change. Catalogue needs N3, N38, N39.

## Options considered

* a) Per-type threshold (Neo4j uses 255); dense nodes as sub-trees of one multi-root B+tree.
* b) A separate B+tree per dense node. Rejected: many small files or roots.
* c) Paged CSR segments per dense node (Kùzu-like). Rejected: poor fit for concurrent updates.

## Decision

a).

* Threshold `T(t) = floor((InlineAdjBudgetBytes − GroupHeaderBytes) / entryBytes(t))` with `InlineAdjBudgetBytes = 4096` and an 8-byte group header: **255** for 16-byte entries, **170** for 24-byte entries carrying the weight copy (ADR-018). The entry width is a store-wide choice, so every type of one store has the same T; T and the entry width are stored in the relationship-type token at creation (`docs/storage-format-v1.md` §8.6).
* A (node, type) group moves to the dense store when its entry count (OUT + LOOP + IN, a loop once) would exceed T, inside the writing transaction. When a node body would exceed `MaxRecordImageBytes` (16 128 B), its largest inline group moves first.
* `dense.bin` holds one root-layer tree (node id → sub-tree root) and one sub-tree per dense node with 48-byte entries keyed `(type<<2 | dir, nbr, relID)` plus a record header (56 B with the weight copy). Purge drops an empty sub-tree.

## Consequences

Measured by task 3386 (FINDING 4230, DECISION 4232; single goroutine, in-RAM pages, Apple M4):

* Cold expand, inline vs dense, ns per edge: 10.62 / 11.67 at degree 32, 3.94 / 5.87 at 128, 2.50 / 4.92 at 255, 1.83 / 4.06 at 512.
* One adjacency change, inline vs dense: 357 ns and 4 088 B of undo vs 40 ns and 48 B at degree 255; 693 ns and 8 200 B vs 48 ns at 512.
* Total bytes per (node + edge) at 16 KiB pages, T 32 / 255 / 512: Portal BASE 191.9 / 181.3 / 178.1; RMAT 284.9 / 188.2 / 150.7.

## Open points

* 255 versus 512 is a judgement over measured costs, not a measured optimum; no end-to-end write workload settled it (task 3386 DECISION 4232).
* Hysteresis (dense → inline on shrink) is not implemented.

## References

* `store/record/adjacency.go` (`Threshold`, `EntryBytesFor`); `store/record/dense.go`, `store/record/denseadj.go`, `store/record/densepurge.go`; `store/record/tokens.go`.
* `docs/storage-format-v1.md` §8.5, §8.6, §12.10.
* Task 3386 FINDINGs 4219, 4230, DECISION 4232; task 3391 DECISION 4246; task 3394 DECISION 4337; sprint 382 DECISION comment 509 (D12).
