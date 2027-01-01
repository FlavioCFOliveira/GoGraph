# ADR-024: Exact counts at a snapshot

## Status

Accepted (D24, 2026-12-11; mechanism refined by task 3394 DECISION 4297 and task 3442). Implemented.

## Context

Cypher `count(*)` and label counts are answered from counters and must be exact at the reader's snapshot or not used. Counters must be durable without versioning every counter. Raised by task 3442.

## Options considered

* a) Each counter keeps its last-change timestamp; a reader whose snapshot is older falls back to the exact path.
* b) Versioned counters (a version chain per counter). Rejected.
* c) Approximate counts. Rejected: break Cypher `count(*)` results.

## Decision

a), refined because under continuous writes the first wording would send every read to the exact path (sprint FINDING 537):

* On disk the `COUNTS` tree stores `(count, lastChangeTS)` per counter; commit records carry count deltas; the checkpointer folds deltas into the tree with one redo-only `SYS COUNT_FOLD` record per counter; recovery replays a delta iff its commit timestamp is above the counter's `lastChangeTS`.
* In RAM each counter keeps a commit-timestamp-ordered delta log back to the horizon (8 stripes by writer stream), charged to the memory budget. The value at snapshot s is the base plus the deltas with timestamp ≤ s. A counter declines to the exact path only for a snapshot older than its trimmed floor.
* rmp #4247 (2026-12-31): the counters by label pair, D(label, type, direction) and T(label, type, label), are retired. Nobody needed them exact at the commit, and to keep them so a label change read every relationship of the node. With them went D593, the check at commit of the labels and adjacency that a delta was computed from: no delta depends on a record that the transaction only read. The planner estimates D from a sample of the type that it takes when a plan needs it (`cypher/rel_sample.go`), or from the statistics of `Engine.RefreshStatistics` (`cypher/rel_stats.go`) while they are fresh.

## Consequences

* `count(*)` is exact or declines; it never returns an approximate value.
* A negative folded count is corruption (fail-stop).

## References

* `graph/index/count/durable.go`, `durable_fold.go`, `durable_tx.go`, `durable_key.go`.
* `docs/storage-format-v1.md` §12.7, §15.9.
* Task 3394 DECISIONs 4296, 4297, 4298; task 3442 DECISIONs 4513, 4521, 4522, 4523; sprint 382 DECISION comments 523 (D24), 537, 603 (D593).
