# ADR-020: A dedicated retirement phase for the old engine

## Status

Accepted (D20, 2026-12-11). In progress: the persistence retirement is done (3466/3497 under D637: paged-only `store.OpenCtx`, snapshot checkpointer wiring and cypher index hydration removed); the in-memory engine retirement is task 3532 (D638), and migration normalisation is dropped (D641).

## Context

ADR-016 switches to the paged engine only after the TCK and the crash battery are green. The implementation pass was verified by compilation only, and examples and benchmarks still imported old code.

## Options considered

* a) Order the sprint as spikes → implementation (compile-only) → tests → retirement → documentation; retirement waits for the TCK gate, the crash battery, the examples port and the benchmarks.
* b) Delete old code inside the implementation pass. Rejected: contradicts ADR-016 and forces example and benchmark ports into the code pass.

## Decision

a). Retirement tasks: 3466 (retire the snapshot runtime path), 3497 (retire the old in-memory engine: Go-map stores, delta chains, vacuum), 3469 (retire `adjlist` as storage), 3470 (remove internals from the public API). They depend on the TCK gate (3483), the crash battery (3480), the examples port (3488) and the benchmarks (3484). Tests of legacy-only code are deleted with the code they test, not before.

Refinement D580: retirement starts after every in-progress task on the paged engine closes.

## Consequences

* Until retirement the old engine, its tests and its snapshot/checkpoint path ship and are maintained.
* 3483, 3480, 3484 and 3488 are completed. 3466 and 3497 deliver the persistence retirement (D637); 3532, 3469 and 3470 are open.

## References

* rmp sprint 382 tasks 3466, 3497, 3469, 3470, 3480, 3483, 3484, 3488.
* Sprint 382 DECISION comments 519 (D20), 568, 587 (D579), 588 (D580).
