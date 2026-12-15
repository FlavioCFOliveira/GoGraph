# ADR-030: lpg.New kept, with a storage-neutral lpg.Config

## Status

Accepted (D30, 2026-12-11). Not yet implemented in `lpg.New`: `lpg.Config` exists, but `lpg.New` still takes `adjlist.Config` and builds the old engine. The switch is task 3497 (ADR-020).

## Context

`lpg.New(cfg adjlist.Config)` exposes a storage type of the old engine in the public API. After retirement, `adjlist` leaves the public API (task 3470). About 940 test files and 60 other files call `lpg.New`.

## Options considered

* a) Keep `lpg.New`, building the in-memory paged engine (ADR-003), with a storage-neutral configuration type replacing `adjlist.Config`; callers move mechanically.
* b) Keep `adjlist.Config` in the signature. Rejected: leaves an `adjlist` type in the public API.
* c) Delete `lpg.New` and port about 1 000 callers to the storage API constructor. Rejected: the largest port, with no API gain over a neutral configuration.

## Decision

a). `lpg.Config` (`graph/lpg/config.go`) carries `Weightless`, `PageCacheBytes`, `MemoryBudgetBytes`, `PageSize` and `EvictionReserve`; no field names a storage-package type. `paged.OptionsFromConfig` maps it to the paged engine's options and validates at open.

## Consequences

* Current state: `lpg.New(cfg adjlist.Config)` (`graph/lpg/lpg.go:2396`) returns the old engine on `adjlist`; `lpg.Config` is consumed only by `paged.OptionsFromConfig` (`graph/lpg/paged/options.go:177`). The `lpg.Config` godoc names task 3497 as the switch.
* After the switch, every `lpg.New` caller changes its argument type.

## References

* `graph/lpg/config.go`; `graph/lpg/lpg.go:2396`; `graph/lpg/paged/options.go:177`.
* rmp tasks 3497, 3470; sprint 382 DECISION comment 529 (D30).
