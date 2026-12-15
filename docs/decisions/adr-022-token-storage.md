# ADR-022: Tokens in an on-disk B+tree; token creation never undone

## Status

Accepted (D22, 2026-12-11). Implemented.

## Context

Labels, relationship types and property keys are interned as integer tokens. Open time must not grow with the number of tokens (ADR-029), and RAM must stay bounded. Raised by task 3417.

## Options considered

* a) Tokens in an on-disk B+tree; creation never undone (an aborted transaction may leave an unused token, as in Neo4j).
* b) A RAM-only token table rebuilt on open. Rejected: O(tokens) open, unbounded RAM.
* c) Undo token creation with the transaction. Rejected: an extra undo path and races between transactions sharing a new token.

## Decision

a). Two system trees in `index.bin`: `TOKENS` (kind, tokenID) → name and `TOKEN_NAMES` (kind, name) → tokenID. A token is created by one redo-only `SYS TOKEN_CREATE` record (txid 0) under a per-kind, context-aware creation semaphore; it is never undone. Token ids start at 1. A RAM cache per kind (copy-on-write behind `atomic.Pointer`, entries charged to a `memtrack.Account`) serves hits lock-free; a refused reservation serves the lookup from the tree uncached. Long names use the oversized-key form of ADR-021 with a leading long-key bit (D543). A relationship-type token records its entry width and dense threshold (ADR-012).

## Consequences

* An aborted transaction can leave unused tokens.
* Token creation is rare and serialised per kind; reads never take the semaphore.

## References

* `store/record/tokens.go` (lines 28-30, 105-130, 343-410); `graph/lpg/paged/tokens.go`.
* `docs/storage-format-v1.md` §12.2.
* Task 3394 DECISION 4292; task 3417 DECISIONs 4501, 4625; sprint 382 DECISION comments 521 (D22), 543.
