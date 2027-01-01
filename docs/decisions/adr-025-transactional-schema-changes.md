# ADR-025: Schema changes commit or roll back with their transaction

## Status

Accepted (D25, 2026-12-11). Implemented.

## Context

Index and constraint definitions must be durable, must not be rebuilt in RAM on open (ADR-029), and must be atomic with the DDL transaction (ACID mandate). Raised by task 3418.

## Options considered

* a) Schema changes are versioned records written by the DDL transaction and undone through undo records, like data changes.
* b) Non-transactional changes applied at commit only. Rejected: a separate apply path and a crash window.
* c) Schema in a RAM structure rebuilt on open. Rejected.

## Decision

a). The `SCHEMA` tree in `index.bin` (key `schemaID` u32 BE) holds versioned schema records. CREATE writes an INSERTED version, DROP a DELETED version, a state change (POPULATING → ONLINE or FAILED) a new version; each writes an UPDATE undo record with target kind SCHEMA, and rollback restores the before-image through a CLR. Schema ids start at 1 and are never reused. D548: the undo record of a CREATE that names a tree carries the definition, and purge of the rolled-back transaction frees that tree when no schema entry names it.

Refinement D590: paged CREATE INDEX and CREATE CONSTRAINT wait for older open transactions, as PostgreSQL CREATE INDEX CONCURRENTLY does; the wait is bounded by their lifetime.

## Consequences

* DDL and data share one undo, rollback and recovery path.
* DDL is serialised per schema store; reads take no lock.

## References

* `store/record/schema.go`, `store/record/schematree.go`, `store/record/schemapurge.go`; `cypher/paged_ddl.go`.
* `docs/storage-format-v1.md` §12.3.
* Task 3394 DECISION 4293; task 3418 DECISIONs 4535, 4611; sprint 382 DECISION comments 524 (D25), 548, 600 (D590).
