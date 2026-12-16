# ADR-002: Fallible reads in the public API

## Status

Accepted (D2b, 2026-12-11). Implemented. `*lpg.Graph` reads through the paged engine only (old engine deleted in `821f116a`, task 3532); its point reads `Order`, `Size` and `HasEdge` take a `context.Context` and return an error. The error-less label and property readers remain beside their `Ctx` forms and are lossy on a storage failure (D564). `graph.Graph` (v1) is unchanged.

## Context

A disk-primary store can fail a read (I/O error, checksum failure, cache exhaustion). The reads of `graph.Graph` and `*lpg.Graph` cannot report an error. CLAUDE.md requires fail-stop error reporting and `context.Context` on every public API that may block. Catalogue needs N49, N50.

## Options considered

* a) `(T, error)` and `ctx` on every read method. Rejected as the primary shape: the largest API break.
* b) Hybrid: point reads return `(T, error)`; iterators keep `iter.Seq*` with an `Err()` sink on the view or cursor; a `graph.Graph` v2 interface.
* c) Keep signatures and poison the store on I/O failure. Rejected: no per-call attribution; weak against fail-stop.

## Decision

b), implemented additively:

* `graph.GraphV2[N, W]` and `graph.View[N, W]` (`graph/graph_v2.go`). Point reads `Order`, `Size`, `HasEdge` return `(T, error)`; iteration (`Neighbours`, `iter.Seq2`) lives on the `View`, whose `Err()` returns the first error that stopped an iterator; `View.Close` releases the pinned instant.
* Every `GraphV2` and `View` read takes a `context.Context` (task 3433 DECISION 4788, applying the context mandate); writes keep the `graph.Graph` signatures.
* `*lpg.Graph` implements `GraphV2` (`graph/lpg/readview_v2.go`).
* D564: on a graph backed by the paged engine, `*lpg.Graph` gains error-returning readers `NodeLabelsCtx`, `NodePropertyCtx`, `NodePropertiesCtx`, `EdgePropertiesCtx`, `EdgePropertyCtx`; the existing error-less readers read the store and return an empty result on a storage failure, documented as lossy.

## Consequences

* `graph.Graph` (v1) and its callers are unchanged.
* A caller of an error-less label or property reader (`NodeLabels`, `GetNodeProperty`, `EdgeProperties`) cannot distinguish "absent" from "read failed"; the `Ctx` forms report the failure.

## References

* `graph/graph_v2.go`; `graph/lpg/readview_v2.go`; `graph/lpg/backend_data.go`.
* Task 3432 DECISION 4759; task 3433 DECISIONs 4773, 4788.
* Sprint 382 DECISION comments 499 (D2), 565 (D564).
