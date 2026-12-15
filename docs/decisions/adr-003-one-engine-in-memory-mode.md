# ADR-003: One engine; in-memory mode over a temporary store

## Status

Accepted (D3a, 2026-12-11). Partly implemented: the paged in-memory mode exists; the old in-memory engine still exists and `lpg.New` still builds it. Retirement is task 3497 (ADR-020, ADR-030).

## Context

CLAUDE.md applies the ACID mandate to the in-memory engine and to every persistence backend. Two engines double the TCK runs and the maintenance. Catalogue need N51.

## Options considered

* a) One engine: in-memory mode is the paged engine over a temporary store with no fsync (DuckDB `:memory:`, Neo4j impermanent database).
* b) Keep `graph/lpg` beside the paged engine. Rejected: two engines, two TCK runs, double maintenance.
* c) Drop in-memory mode. Rejected: conflicts with the ACID mandate covering the in-memory engine.

## Decision

a). `paged.OpenInMemory` (`graph/lpg/paged/graph.go:199`) creates a private temporary directory, assembles the store with `NoSync` (filesystem seams whose `Sync` and directory sync are no-ops) through the same `paged.Assemble` that `store.OpenPagedCtx` uses (D547), and deletes the directory at `Close`. The storage format applies unchanged (`docs/storage-format-v1.md` §3.3).

## Consequences

* One code path for durable and in-memory graphs once the old engine is retired.
* In-memory graphs are bounded by the same page cache and memory budget as durable ones (ADR-017).
* Current state: `lpg.New(cfg adjlist.Config)` (`graph/lpg/lpg.go:2396`) still returns the old engine on `adjlist`; until task 3497 the module has two engines.

## References

* `graph/lpg/paged/graph.go:199` (`OpenInMemory`); `graph/lpg/paged/assemble.go:223` (`Assemble`); `graph/lpg/paged/nosync.go`.
* Task 3434 DECISION 4860.
* Sprint 382 DECISION comments 500 (D3), 547 (single assembly).
