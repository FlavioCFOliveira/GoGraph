# ADR-019: Node-level conflict granularity for inline adjacency

## Status

Accepted (D19, conditional rule decided 2026-12-11; outcome measured by task 3388; confirmed by the user 2026-12-11). Implemented.

## Context

Under ADR-008 a node's inline adjacency, labels, properties and existence share one record stamp. Creating edge A→B therefore claims both endpoint records and conflicts with a concurrent label or property write on A or B, which the old engine, with separate conflict units per store, did not. The rule (gap analysis §18): accept if the conflict rate rises by at most 1 percentage point; otherwise give inline adjacency per-slot stamps.

## Options considered

* a) Accept node-level (two-record) conflicts.
* b) Per-slot insert/delete stamps for inline adjacency (about 16 B per slot).
* c) Route edge insertion into a claimed inline block to the dense tree. Not adopted.

## Decision

a). Inline adjacency is versioned as one block by the node header; there are no per-slot stamps. Edge creation with both groups inline claims both endpoint records.

Measured (task 3388; overlay-instrumented engine, conflicted transactions per transaction outcome):

| Workload | Before | With record-level claims | Delta |
|---|---|---|---|
| `examples/27_concurrent_txn` | 25.675 % | 25.675 % | 0.000 pp |
| `examples/37_mvcc_write_contention` (explicit) | 41.608 % | 41.666 % | **0.058 pp** |
| `bench/contention` (explicit, all 29 sub-workloads) | 0.0364 % | 0.0502 % | 0.014 pp |

The largest delta, 0.058 pp, is within the 1 pp rule. Implicit (direct-write) transactions showed no extra conflict in any workload.

## Consequences

* The sub-workload `bench/contention/dst-mvcc-sessions` alone rises from 8.763 % to 12.071 % (+3.308 pp). The user applied the rule to the three named workloads and rejected per-slot stamps (sprint 382 DECISION comment 539).
* The measurement is first-order: retries caused by an extra abort were not replayed.
* Edge creation acquires two record claims; implicit writes retry on a committed-version conflict (D557).

## References

* `store/record/claims.go:10-24`; `store/record/adjacency.go:23`.
* `docs/storage-format-v1.md` §2.1 (D19 outcome), §8.5.
* Task 3388 FINDINGs 4236, 4248, 4249, DECISION 4250; task 3394 DECISION 4305; sprint 382 DECISION comments 516 (D19), 538, 539, 557.
