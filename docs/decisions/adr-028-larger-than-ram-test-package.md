# ADR-028: The larger-than-RAM acceptance test in internal/largerthanram

## Status

Accepted (D28, 2026-12-11). Implemented.

## Context

The sprint goal is a store larger than its RAM budget, operated within that budget. The proof is a long test on a real disk, which must not slow the short test layer of a hot package. Raised by task 3486.

## Options considered

* a) A dedicated package `internal/largerthanram`.
* b) Inside the `store` tests. Rejected: mixes a long real-disk test into the short layer of a hot package.
* c) Under `examples/`. Rejected: examples are not tests.

## Decision

a). `internal/largerthanram` holds one soak-layer test (`testlayers.RequireSoak`) that loads a deterministic citation graph, closes, reopens cold, runs the workload subtests, kills a child process with `kill -9` and reopens. The oracle is the generator (no dataset held in RAM). The process footprint is sampled on Darwin through `proc_pid_rusage` (`ri_phys_footprint`), without cgo. Store data lives on a real disk, the documented exception to the RAM-drive rule.

## Consequences

* The test runs only when the soak layer is active.
* Result at `1526d9e9`: store 19× the cache, peak footprint 135 MiB against a 144 MiB bound, open read 0.038 % of the store's pages (sprint DECISION comment 635).

## References

* `internal/largerthanram/doc.go`, `largerthanram_test.go`, `footprint_darwin.go`, `crashchild/`.
* Task 3486 DECISION 5583; sprint 382 DECISION comments 527 (D28), 635.
