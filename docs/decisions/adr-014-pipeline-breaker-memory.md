# ADR-014: Pipeline-breaker memory: typed error, no spilling

## Status

Accepted (D14a, 2026-12-11). Implemented. Spilling is deferred beyond sprint 382.

## Context

Sort, distinct, eager aggregation and hash join buffer rows. CLAUDE.md requires saturation to end in backpressure or a typed error. Catalogue need N74.

## Options considered

* a) Typed error under the shared budget now; spilling deferred.
* b) Spill sort, aggregation, join and distinct in sprint 382. Rejected: widens the sprint.
* c) Spill every breaker including `collect` and shortest-path state. Rejected: widens the sprint.

## Decision

a). Statement memory draws from the shared budget's pool (ADR-017): `cypher/stmt_memory.go` binds the engine to the graph's budget, the statement cap defaults to half of a finite shared remainder, and an overrun returns `memtrack.ErrStatementExceeded` or `memtrack.ErrPoolExhausted` wrapped with `%w`. Each breaker also stops at its byte budget (`cypher/exec/byte_budget.go`). No operator spills to disk.

## Consequences

* A query whose breaker state exceeds the budget fails instead of completing slowly.
* One statement cannot take the memory RAM metadata needs (task 3457 DECISION 4395).

## References

* `cypher/stmt_memory.go` (`sharedBudgetSource`, `defaultSharedStmtShare`); `cypher/exec/byte_budget.go`; `internal/memtrack/memtrack.go:69`.
* Task 3457 DECISIONs 4394, 4395; task 3389 FINDING 4258; sprint 382 DECISION comment 511 (D14).
