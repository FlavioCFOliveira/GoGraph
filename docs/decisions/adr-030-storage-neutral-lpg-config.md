# ADR-030: lpg.New kept, with a storage-neutral lpg.Config

## Status

Accepted (D30, 2026-12-11). Implemented: `lpg.New(cfg lpg.Config, keys codec.Codec[N], weights codec.WeightCodec[W])` (`graph/lpg/graph.go:84`) builds the paged engine (task 3532, D638), and no exported `lpg` identifier names an `adjlist` type (task 3470).

## Context

`lpg.New(cfg adjlist.Config)` exposes a storage type of the old engine in the public API. After retirement, `adjlist` leaves the public API (task 3470). About 940 test files and 60 other files call `lpg.New`.

## Options considered

* a) Keep `lpg.New`, building the in-memory paged engine (ADR-003), with a storage-neutral configuration type replacing `adjlist.Config`; callers move mechanically.
* b) Keep `adjlist.Config` in the signature. Rejected: leaves an `adjlist` type in the public API.
* c) Delete `lpg.New` and port about 1 000 callers to the storage API constructor. Rejected: the largest port, with no API gain over a neutral configuration.

## Decision

a). `lpg.Config` (`graph/lpg/config.go`) carries `Weightless`, `PageCacheBytes`, `MemoryBudgetBytes`, `PageSize` and `EvictionReserve`; no field names a storage-package type. `pagedOptions` (`graph/lpg/graph.go:112`) maps it to the paged engine's options, which `paged.OpenInMemory` validates at open.

## Consequences

* Every `lpg.New` caller passes an `lpg.Config` and the key and weight codecs (D638), and handles the returned error.

## References

* `graph/lpg/config.go`; `graph/lpg/graph.go:84` (`New`), `:112` (`pagedOptions`); `graph/lpg/paged/options.go`.
* rmp tasks 3497, 3532, 3470; sprint 382 DECISION comments 529 (D30), 655 (D638).
