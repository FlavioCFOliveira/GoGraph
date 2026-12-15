# ADR-027: Checkpoint rate option

## Status

Accepted (D27, 2026-12-11; refined by D553 and D619). Implemented.

## Context

Fuzzy checkpoints flush dirty pages while writers run (task 3446). Unpaced, a flush competes with foreground I/O; paced only by bytes, the WAL can outgrow its size trigger under heavy write load.

## Options considered

* a) A new option `CheckpointRateBytesPerSec` that rate-limits checkpoint page writes.
* b) A hard-coded rate. Rejected: not tunable per device.
* c) No rate limit. Rejected: latency spikes during checkpoints.

## Decision

a). `paged.Options.CheckpointRateBytesPerSec` and `store.Options.CheckpointRateBytesPerSec`: 0 selects `paged.DefaultCheckpointRateBytesPerSec` (32 MiB/s); a negative value leaves background checkpoints unpaced.

* D553: the rate applies only to background checkpoints (WAL-size or age trigger); the final checkpoint of `Close`, WAL-truncation checkpoints and explicit trigger requests run unpaced.
* D619: the checkpointer sleeps only while it is ahead of schedule on both the byte rate and the WAL growth since the checkpoint began (PostgreSQL `IsCheckpointOnSchedule`). Measured on example 26 under autocommit load: peak WAL 1.2 GiB instead of 2.7 GiB, build rate unchanged.

## Consequences

* The default flushes the default 64 MiB arena in about 2 s and an 8 GiB arena in about 256 s, inside the 5-minute default interval (task 3449 DECISION 5005).
* Under heavy writes the checkpointer speeds up to keep the WAL near its trigger.

## References

* `graph/lpg/paged/options.go:35-44`, `:139-146`; `store/open.go:183-191`; `store/paged_options.go:43`; `store/checkpoint/paged.go:74-77`, `:742`.
* Task 3449 DECISIONs 4990, 5005; sprint 382 DECISION comments 526 (D27), 553, 634 (D619).
