# Statement lifecycle: result-lifetime snapshots and batched transactions

> **Current state (sprint 382, 2026-12-16).** Two mechanisms named below were
> deleted with the in-memory engine in `821f116a`: the retention budget setter
> `SetMVCCRetentionBudget` (the paged engine bounds retained undo with its own
> retention budget, `paged.Options.UndoRetentionBytes`, and revokes readers
> opened with `lpg.Graph.BeginReadRevocable`), and `txn.Tx.CommitWALOnly` (a
> statement now commits through its storage transaction).

**rmp #3224 (spike) and #3201 · sprint 376 · 2026-12-03 · status: APPROVED (D1–D10 as recommended); steps 1 and 2 implemented, see Part D**

Audited at HEAD `e18f4ecb`. Every `file:line` below was read at that commit.
No production code is changed by this document.

This document designs two extensions of one lifecycle — the lifecycle of a
statement's read snapshot and transactions — and the single mechanism both use:

* **Part A (#3224).** A read snapshot that lives as long as the `Result`, so that
  #1825 (lazy entity columns) and #1826 (bounded-morsel Bolt streaming) can read
  after `Engine.Run` returns.
* **Part B (#3201).** `CALL { … } IN TRANSACTIONS [OF n ROWS]`, which commits
  several transactions inside one running autocommit statement.
* **Part C.** The shared mechanism, the implementation order, and the open
  decisions for the user.

---

## Part A — A read snapshot that lives as long as the Result (#3224)

### A.1 Purpose, guarantees, constraints

**Purpose.** Let a read statement's `Result` keep reading the graph after
`Engine.Run` has returned, at the statement's single MVCC instant, so that:

* #1825 can keep entity columns as identifiers and box labels and properties
  only when a row is consumed;
* #1826 can keep the operator tree open across Bolt `PULL` round trips and hold
  only a bounded number of rows in memory.

**Guarantees the design must keep.**

1. **Snapshot isolation per statement.** Every value a deferred `Result` hands
   out is the value at the statement's start instant. No row mixes two instants.
2. **No inexact row is ever delivered.** A row read through a revoked snapshot
   is discarded and the iteration ends with `ErrSnapshotTooOld`.
3. **Bounded retention.** No deferred `Result` — closed, open, idle or leaked —
   can retain versions beyond the #3141 retention budget.
4. **Bounded horizon occupancy.** Deferred `Result`s can never push the reader
   count past `mvcc.HorizonCapacity`, because past it reclamation suspends for
   every reader in the process.
5. **No goroutine, slot or memory-charge leak.** Every resource is released
   exactly once, on every path.

**Constraints found in the code.**

| Fact | Evidence |
|---|---|
| `runRead` opens a revocable snapshot and releases it when `Run` returns | `cypher/api.go:2994-2995` |
| The statement is drained before return and validated once | `r.materialize()` `api.go:3015`; `CheckSnapshot` `api.go:3022` |
| A revocable reader must validate after the reads it uses | `graph/lpg/mvcc_retention.go:203-225`, `CheckSnapshot` `:246` |
| A plain reader is never revoked and escapes the budget | `mvcc_retention.go:30-34`; `BeginRead` doc `graph/lpg/snapshot.go:289-304` |
| The horizon had 1024 slots; past them reclamation suspended and nobody could be revoked (since rmp #3959 every reader has a slot) | `graph/mvcc/horizon.go:99,104-108`; `RevokeSuspended` `mvcc_retention.go:194` |
| Bolt accepts 1024 connections by default | `bolt/server/serve.go:30` |
| `Result.Close` is idempotent (CAS) and a finalizer counts leaks | `api.go:7722`, `finalizeResult` `:7851` |
| Parallel operators join every worker on the first `Next`; `Close` cancels and joins | `cypher/exec/parallel_scan_project.go:884,1025-1029` |
| The row cap is enforced in `Next` on the streaming branch; the byte cap only in `materialize` | `api.go:6762-6790`; `materialize` `:6910` |
| `EndRead` wakes the vacuum, which is what lets the watermark advance | `graph/lpg/snapshot.go:367-380` |
| Bolt maps `ErrSnapshotTooOld` to `Neo.TransientError.Transaction.Outdated` | `bolt/server/errors.go:241-255` |
| `MaxTxIdleTime` bounds explicit transactions only | `bolt/server/serve.go:470-487` |
| An explicit read transaction already holds one revocable snapshot across Bolt round trips and validates per statement | `cypher/exectx.go:577-595`; `beginReadFor` `cypher/session.go:178-191` |

The last row matters: the hazard #3224 introduces — a client holding a snapshot
across round trips — already exists for `BEGIN` read transactions and is already
bounded by revocation. Part A extends that solution to autocommit statements; it
does not invent a new one.

### A.2 Mechanism

#### A.2.1 Ownership: the Result owns a statement lifecycle

`runRead` stops releasing the snapshot itself. It creates an unexported
statement lifecycle (`stmtLife`, Part C) that owns:

* the revocable snapshot (`*lpg.Snapshot`) — or, for a statement of an explicit
  read transaction, a *reference* to the transaction's snapshot, which it never
  releases (`pinnedView`, `api.go:2771-2782`);
* the operator tree and its context cancel (parallel workers);
* the engine-wide memory charge (`globalMem`, released today in `closeLocked`,
  `api.go:7740`);
* one unit of the engine-wide deferred-result quota (A.2.4).

The `Result` holds the lifecycle. `release()` runs exactly once, guarded by the
`closed` CAS that already exists, and is called from:

1. `Result.Close`;
2. the first `Next` that returns `false` (exhaustion, an error, or a cap trip) —
   so a fully consumed stream frees its slot at once, as Neo4j commits an
   autocommit statement when the stream is exhausted
   (`AutocommitStateTransition.java`, §A.4);
3. the safety net (A.2.2).

`release()` order: cancel the operator context → `op.Close()` (joins workers) →
`EndRead` (wakes the vacuum) → return the memory charge → return the quota unit.
The snapshot is released **after** the operator tree is closed, so no worker can
read through a released slot.

#### A.2.2 Close is mandatory; the finalizer stays a safety net

`Close` is mandatory for a deferred `Result` (it is already the documented
pattern, `api.go:6481-6492`). The finalizer remains, with one change: it must
not block, because the runtime runs finalizers on one goroutine. Its deferred
path therefore cancels the operator context and calls `EndRead`, which never
blocks (`snapshot.go:367-380`), and does not call `op.Close()`; the workers
observe the cancelled context at their next morsel
(`parallel_scan_project.go` `runWorker`) and exit on their own.

The finalizer is not what bounds the damage of a leak; three things are:

* the snapshot is **revocable**, so a leaked `Result` that becomes the oldest
  reader over budget is revoked and its versions freed (guarantee 3);
* the deferred-result quota (A.2.4) caps how many slots leaks can occupy
  (guarantee 4);
* `cypher.result.leaked` keeps counting every leak.

**Effect on version cleanup.** A deferred statement holds the watermark from
`Run` until exhaustion or `Close` instead of until `Run` returns. Retention is
bounded by the budget in every case. `EndRead` keeps waking the vacuum, so
release is the cleanup trigger exactly as today.

#### A.2.3 Revocation contract

* The snapshot is revocable (`BeginReadRevocable`, as today).
* **Validation granularity: one row.** A deferred `Result` produces row *i* by
  reading at the snapshot (the operator `Next`, and for #1825 the boxing of the
  row's lazy entity cells), then calls `CheckSnapshot` — one atomic load
  (`mvcc_retention.go:246`) — and only then exposes the row. A nil result proves
  every read for row *i* was exact (the one-bit seqlock argument,
  `graph/mvcc/horizon_revoke.go:22-28`).
* On revocation, `Next` returns `false`, `Err()` returns an error matching
  `ErrSnapshotTooOld`, and `release()` runs. Rows delivered before were exact.
* **Error-contract change.** Today `Run` returning `nil` proves every row is
  exact. A deferred `Result` can end with `ErrSnapshotTooOld` after delivering
  rows. Callers that follow the documented `for Next … Err()` pattern handle it;
  this is why deferral is opt-in (decision D1).
* **Random access.** `RowAt(i)` cannot report an error. On a deferred `Result` it
  is defined for the current row only (decision D2). `ValueAt`, which Bolt uses
  (`bolt/server/session.go` `handlePull`), already reads the current row.

**On the wire (Bolt).** A `PULL` that meets a revoked snapshot sends the
`RECORD`s already validated, then `FAILURE`
`Neo.TransientError.Transaction.Outdated` (the existing mapping,
`errors.go:253`), and the session enters `FAILED` (`enterFailed`,
`session.go:2052`). This is the same shape as any runtime error raised during a
lazy Neo4j stream, which drivers already handle (§A.4).

**Idle clients versus the #3141 budget.** A client that pulls once and goes
silent keeps a revocable slot. When the retained bytes exceed the budget and it
is the oldest reader, the vacuum revokes it (`enforceRetentionBudget`,
`mvcc_retention.go:174`); its next `PULL` fails as above. Its slot stays
occupied until the client speaks or disconnects, which the quota bounds. To
reclaim the slot itself, `MaxTxIdleTime` is extended to an open autocommit
stream (decision D4).

#### A.2.4 Engine-wide quota on snapshot-holding results

`EngineOptions.MaxDeferredResults` caps live deferred lifecycles with one atomic
counter. When the cap is reached, `RunStreamed` **degrades to today's path**: it
materialises the statement and releases the snapshot before returning. Saturation
therefore costs memory and latency, never an error and never a horizon overflow.
Default 256 — a quarter of `mvcc.HorizonCapacity`, leaving the rest for
statements in flight, explicit read transactions and checkpoint captures
(decision D3). A negative value disables deferral entirely.

#### A.2.5 Write statements: no deferral (commit-instant snapshot rejected)

A write statement drains inside its bracket with the writer's present-state view
(`execUnderBarrier`, `api.go:22586`; `WriterViewOf`) and commits in
`commitUnderBarrier` (`api.go:7468`). Three options were weighed:

* **(a) Keep write statements eager — recommended.** Their rows are produced
  while the writes apply, before commit, so they are already in memory; deferring
  only their entity boxing saves little and risks Atomicity code. No change.
* **(b) Hand the writer's horizon slot to the Result at commit** and read at
  "start instant plus own commit record". This is the exact SI view of the
  statement. It needs a new `lpg` primitive (a snapshot with one extra visible
  commit record and a slot transfer out of `endWrite`). Deferred to a later task,
  justified only by measurement.
* **(c) A snapshot at the commit instant — rejected.** It shows commits by other
  transactions between the statement's start and its commit for entities the
  statement only read, which breaks per-statement SI; and it must wait for the
  contiguous frontier to reach the commit (`Session.Await`,
  `graph/lpg/session.go:105-124`), adding commit latency.

Statements of an explicit **write** transaction also stay eager: after their
bracket (`ApplyInVersionedTx`, `graph/lpg/lpg.go`) closes, a present-state read
would observe other transactions' commits.

#### A.2.6 Streaming specifics for #1826

* **Operator tree across round trips.** The tree stays open between `PULL`s,
  owned by the lifecycle. Parallel operators join all workers on the first `Next`
  (`parallel_scan_project.go:884`), so no worker outlives the first `PULL`; a
  `DISCARD`, `RESET`, `GOODBYE`, `FAILED` or connection teardown reaches
  `drainResult` → `Close` (`session.go:1922`), which cancels and joins.
* **Caps move to iteration.** The row cap already lives in `Next`. The byte cap
  and the engine-wide memory charge move from `materialize` into `Next`, charged
  per buffered row and returned when rows are released. On the wire a cap trip
  then delivers the rows below the cap and ends with `FAILURE`
  `Neo.ClientError.General.LimitExceeded`; today it delivers no row
  (decision D5).
* **Statement deadline.** Unchanged: `resultCancel` already bounds RUN plus the
  drain (`session.go:72-82`).
* **Explicit read transactions.** A statement's deferred `Result` uses the
  transaction's snapshot and never releases it. `ExplicitTx.Commit`/`Rollback`
  close every deferred `Result` of the transaction before `release()`
  (`exectx.go:1150`) — PostgreSQL closes non-holdable portals at transaction end
  the same way (§A.4). Bolt already closes `tx.results` (`bolt/server/tx.go:60`).

### A.3 ACID argument (Isolation)

Part A changes no write path, so Atomicity, Consistency and Durability are
unchanged. Isolation:

1. **One instant.** The lifecycle registers the snapshot before the build
   (`EnterHolding` then `Publish`, `snapshot.go:306-318`), and every read of the
   build and of every later `Next` resolves at its start timestamp
   (`ReadAt`, `graph/lpg/readview.go:90`).
2. **Nothing it needs is freed while it is valid.** A registered, unrevoked slot
   holds the reclamation watermark at the start instant (`horizon.go`,
   `Oldest`). A revoker marks the slot by CAS before any reclaimer may skip it
   (`horizon_revoke.go:22-28`).
3. **Every delivered row is exact.** Row *i* is exposed only after a
   `CheckSnapshot` that follows all of row *i*'s reads (A.2.3). A nil result
   proves no version those reads used had been freed.
4. **No read after release.** `release()` closes the operator tree before
   `EndRead`; after release `Next` returns `false` without reading, and `RowAt`
   is restricted to the current, already validated row.
5. **No partial transaction is visible.** Unchanged: per-record visibility
   verdicts are pinned per snapshot (`snapshot.go` `visible`, rmp #2378), so a
   transaction committing during a long stream is seen wholly or not at all.

### A.4 Prior art (insight only where the licence forbids copying)

* **PostgreSQL**, commit `dd4b3eb20346bcffb7d44a3a935b6e6e252663b6` (PostgreSQL
  licence).
  * A portal keeps its snapshot across protocol `Execute` calls with a row limit
    and answers `PortalSuspended` (`src/backend/tcop/postgres.c:2396`), but only
    inside its transaction.
  * A `WITH HOLD` cursor survives commit by running the query to completion into
    a tuplestore (`PersistHoldablePortal`,
    `src/backend/commands/portalcmds.c:327`): PostgreSQL never keeps a live
    snapshot past its transaction. GoGraph's degrade-to-materialise path (A.2.4)
    is the same move.
  * `ExportSnapshot` (`src/backend/utils/time/snapmgr.c:1145`) shares a snapshot
    with another backend while the exporting transaction lives; the snapshot's
    life is still the transaction's. Not needed here.
  * `old_snapshot_threshold`, the age-based revocation, was removed in PG17 — the
    reason #3141 revokes per reader with validation (`mvcc_retention.go:46-48`).
* **Neo4j**, commit `2994b43b44f35bf6520bd2667ab181bb76a45585` (GPLv3, insight
  only).
  * `community/bolt/src/main/java/org/neo4j/bolt/tx/statement/StatementImpl.java:126`
    `consume`: each `PULL n` calls `request(n)` on a lazily executing query.
  * `community/bolt/src/main/java/org/neo4j/bolt/protocol/common/fsm/transition/transaction/streaming/AutocommitStateTransition.java`:
    the autocommit transaction stays open while records remain and commits when
    the statement is exhausted. A runtime failure after records is a normal
    `FAILURE`.
* **Memgraph** was not studied for result lifetime; its batching is covered in
  Part B (§B.4).

### A.5 Public API changes

| Identifier | Change |
|---|---|
| `func (e *Engine) RunStreamed(ctx context.Context, query string, params map[string]expr.Value) (*Result, error)` | **New.** A read statement whose `Result` defers reading to iteration (D1). |
| `func (s *Session) RunAnyStreamed(ctx context.Context, query string, params map[string]any) (*Result, error)` | **New.** Bolt's entry point: deferred for reads, today's `RunAny` for writes and DDL. |
| `EngineOptions.MaxDeferredResults int` | **New.** Quota; 0 = default 256, negative = never defer (D3). |
| `Result` godoc | States: `Close` is mandatory for a deferred result; `Err` may report `ErrSnapshotTooOld` after rows; `RowAt` is current-row-only on a deferred result (D2). |
| `Engine.Run`, `Session.Run`, `RunAny` | **Unchanged contract**: materialised, validated before return. |

**Bolt, visible on the wire.**

* `PULL n` on an autocommit read returns at most `n` `RECORD`s per round trip
  produced lazily (#1826), instead of slicing a materialised result.
* New outcome: `RECORD`* then `FAILURE Neo.TransientError.Transaction.Outdated`
  when the snapshot is revoked mid-stream.
* Cap trips deliver the rows below the cap before `FAILURE` (D5).
* With D4, an idle open autocommit stream is terminated after `MaxTxIdleTime`
  with the existing `Neo.ClientError.Transaction.TransactionTimedOut` failure on
  the client's next message (`session.go` `reapTimedOutTx`).

### A.6 Test plan per acceptance criterion

All runs `-race`, graph data on the RAM drive; targeted packages only
(`./cypher/`, `./graph/lpg/`, `./bolt/server/`). `make ci`, the full TCK and the
crash battery run only on user request.

| Criterion | Test |
|---|---|
| Design recorded with rejected alternatives and sources | This document. |
| No leak | `goleak` on `cypher` and `bolt/server` (both already use it); a test closes, exhausts, `DISCARD`s, `RESET`s and disconnects a deferred stream with a parallel plan and asserts zero goroutines, `mvcc.Horizon.Active()` back to its baseline, and `globalMem` back to zero. |
| Leak safety net | A deferred `Result` dropped without `Close`, then `runtime.GC()`: `cypher.result.leaked` increments and the slot is freed; the finalizer path never blocks (no `op.Close`). |
| Revocation | Budget set to 1 byte (`SetMVCCRetentionBudget`), a deferred stream, a writer that churns versions: `Next` stops, `Err` matches `ErrSnapshotTooOld`, every delivered row equals the snapshot's state (compared with a plain-snapshot oracle). |
| Retention bounded with an idle stream | `RetainedVersionBytes` stays at or below the budget plus one sweep while a deferred `Result` idles under write churn. |
| Quota | `MaxDeferredResults = 2`: the third `RunStreamed` materialises (observable by a test hook) and succeeds; the horizon never exceeds 2 + in-flight. |
| Bolt wire | `PULL 1` × k on a read: k round trips; revocation mid-stream: `RECORD`s then `FAILURE Outdated`, state `FAILED`; `DISCARD` releases; cap trip shape (D5); idle reap (D4). Existing `e2e_paginated_pull_test.go`, `e2e_streaming_test.go`, `e2e_result_cap_test.go`, `goleak_sessions_test.go` re-run. |
| Explicit read transaction | A deferred `Result` open at `Commit` is closed; its `Next` returns `false`; no use of the released snapshot (race detector). |

### A.7 What #1825 and #1826 build on

* **#1825** uses `stmtLife` and the per-row validation: entity cells stay ids in
  the drained rows and are boxed in `Next`, validated with `CheckSnapshot`, on
  results from `RunStreamed` (or on every read result if D1 chooses so).
* **#1826** uses the same lifecycle with the operator tree kept open, the byte
  cap moved to `Next`, and `RunAnyStreamed` from `handleRun`
  (`bolt/server/session.go:1235`).

---

## Part B — `CALL { … } IN TRANSACTIONS [OF n ROWS]` (#3201)

### B.1 Purpose, guarantees, constraints

**Purpose.** Let one autocommit statement apply a large write in batches of `n`
outer rows, each committed on its own, so the write is not bounded by one
transaction's memory and undo log, and committed progress survives a later
failure — the semantics Neo4j defines for implicit transactions (sources in
#2046, comment NOTE).

**Semantics adopted** (decisions D6–D9 may change them):

* Allowed only in an autocommit statement: `RunInTx`, `RunAny`,
  `Session.RunInTx`/`RunAny`, Bolt autocommit `RUN`. Refused, before any work,
  by `Run`, `ExplicitTx.Exec` and Bolt statements inside `BEGIN`.
* Not nested in another `CALL { }`, not inside a `UNION` branch, at most one per
  statement (Neo4j rules recorded on #2046).
* **The outer query is read-only.** No updating clause may appear outside the
  `IN TRANSACTIONS` body (Neo4j asserts this at run time,
  `TransactionPipeWrapper.scala:573`; GoGraph checks it statically).
* `OF n ROWS` (`ROW` accepted): `n` is an integer literal or parameter, `n ≥ 1`;
  default 1000. `ON ERROR`, `REPORT STATUS` and `CONCURRENT` stay rejected.
* The outer query reads at **one frozen instant**, the statement's start (D7).
* Batch *k* reads at its own snapshot, which observes batches `1..k-1`.
* **Each batch is atomic; the statement is not.** A failure in batch *k* rolls
  batch *k* back, leaves batches `1..k-1` committed and durable, stops the
  statement and returns a typed error naming *k*.

**Constraints found in the code.**

| Fact | Evidence |
|---|---|
| An autocommit write holds the schema gate weakly for the statement | `cypher/api.go:22344` |
| It registers one store writer and opens one write bracket | `store.BeginCtx` `api.go:22379`; `sess.ApplyVersionedCtx` `api.go:22436` |
| It drains and commits once, inside the bracket | `r.materialize()` `api.go:22748`; `r.commitUnderBarrier()` `api.go:22750` |
| Commit order: conflict check, NOT NULL, WAL fsync, index buffer, count store, publish | `commitUnderBarrier` `api.go:7468-7580` |
| Rollback replays the undo log, abandons the MVCC transaction, rolls back the WAL tx | `rollbackUnderBarrier` `api.go:7605` |
| Store writers are counted, not exclusive; a checkpoint quiesces them | `enterWriter` `store/txn/txn.go:985`; `RunUnderCommitLock` `:1059` |
| WAL ops are appended at commit | `CommitWALOnly` `txn.go:2232` → `appendOnly` |
| Recovery keeps a transaction only when its `OpCommit` arrived | `store/recovery/recovery.go:2349` |
| A session waits for its own last commit before the next transaction | `Session.ApplyVersionedCtx` `graph/lpg/session.go:177-190` |
| The construct is rejected in the parser's error listener | `cypher/parser/parse.go:105-108` |
| Plain `CALL { }` runs in the statement's single transaction | `exec.CallSubquery`, #2046 DECISION |

### B.2 Mechanism

#### B.2.1 Compile time

* **Grammar.** Add `IN TRANSACTIONS [OF expr (ROW|ROWS)]` as an optional suffix of
  the `CALL { }` alternative, with `TRANSACTIONS`, `ROW`, `ROWS` tokens; regenerate
  the parser with the repo's procedure and re-apply `gen-patches.patch` (#2046
  PROGRESS). The error-listener rejection at `parse.go:105-108` is replaced by the
  rules below.
* **Semantic checks** (sema, new kinds of the existing `parser.SemaError`): one
  occurrence; not nested; not in a `UNION` branch; no updating clause outside the
  body; batch size a positive integer literal or parameter.
* **IR.** `ir.CallSubquery` gains `InTransactions bool` and `BatchSize`
  (expression). `planCacheEntry` gains `inTransactions bool`, read by the entry
  points the way `containsWrite` is (`api.go:2901`).
* **Plan shape.** The plan splits at the subquery: an **outer read plan** that
  produces the importing rows, and an **inner write plan** compiled with an
  `Argument` leaf, exactly as plain `CALL { }` compiles its body. Anything after
  the `CALL` is a read projection over buffered rows.

#### B.2.2 Run time: a batched statement driver

`runInTxAttempt` diverts an `inTransactions` entry to a driver,
`runInTransactions`, owned by the statement lifecycle (Part C):

```
outer snapshot S0 := BeginReadRevocable()         -- owned by stmtLife
outer operator tree built at S0
lsess := statement-scoped lpg.Session (or the caller's Session)
for k := 1; ; k++ {
    fill batch buffer with up to n outer rows      -- reads at S0, charged to the byte cap
    CheckSnapshot(S0)                              -- exactness of batch k's inputs
    ctx.Err()                                      -- cancellation between batches
    if buffer empty { break }
    walTx := store.BeginCtx(ctx)                   -- writer registration for batch k only
    lsess.ApplyVersionedCtx(ctx, func(wtx) {       -- waits for batch k-1's commit, new start instant
        run inner plan once per buffered row (Argument = outer row)
        materialise inner rows (returning body) into the statement's output
        commitUnderBarrier()                       -- conflict, NOT NULL, fsync, index, publish
    })
                                                   -- the schema gate is held weakly inside the batch (D8)
    on failure: rollbackUnderBarrier() ran for batch k; return InTransactionsError{Batch:k, Committed:k-1}
    hook: batch k committed (test seam; crash point)
}
EndRead(S0)
```

* **Reuse, not a new commit path.** Each batch is today's autocommit write
  (`execUnderBarrier` with `commit=true`), with its own `walTx`, undo log, index
  buffer, count buffer and constraint transaction. Batch commit is
  `commitUnderBarrier`; batch rollback is `rollbackUnderBarrier`.
* **Nothing store-level is held between batches.** The writer registration
  (`BeginCtx`) and the write bracket span one batch, so a checkpoint's
  `RunUnderCommitLock` can quiesce between batches, and DDL waits only for the
  schema gate (D8).
* **Batch k sees batches 1..k-1.** The statement-scoped `lpg.Session` makes batch
  *k*'s bracket wait for the frontier to reach batch *k-1*'s commit before taking
  its start instant (`session.go:105-110,177-190`). Without it, batch *k* could
  start below batch *k-1*'s commit and fail with a spurious serialization
  conflict on its own write (`session.go:163-166`).
* **Outer rows are values from S0.** Entities are passed by id and re-read in the
  batch at its own instant; scalars computed in the outer query are S0 values and
  are not re-read. A concurrent commit between S0 and batch *k* is therefore
  visible to the body's own reads but not to imported scalars — documented, the
  same contract as client-side batching.
* **Memory.** The batch buffer holds at most `n` outer rows and is charged to
  `maxResultBytes` and the engine memory budget; a trip fails the statement
  before batch *k* opens, with `ErrResultBytesExceeded` inside
  `InTransactionsError`. The output of a returning body is materialised under the
  existing caps; a cap trip inside batch *k* rolls batch *k* back (the #1338 rule,
  `commitUnderBarrier` truncated-write branch) and stops the statement.
* **Counters.** Batch counters are summed into the `Result`'s `QueryCounters`.
* **Concurrency.** Batches run sequentially on the statement's goroutine.
  Concurrent statements are isolated by MVCC first-writer-wins exactly as today;
  a conflict fails batch *k* only.

#### B.2.3 Refusal

* `Run` (`api.go:2901`) and `ExplicitTx.Exec` (`exectx.go:619`) return
  `ErrInTransactionsNotAutocommit` when `entry.inTransactions`, before any
  snapshot or transaction is opened.
* Bolt `RUN` inside `BEGIN` goes through `ExplicitTx`, so it receives the same
  error as `FAILURE` (D9 for the code).

### B.3 ACID argument

**Atomicity — per batch.** Batch *k* is one `txn.Tx` and one MVCC write
transaction. Its writes are stamped with one commit record and published once
(`endWrite`, `graph/lpg/mvcc_write.go:808`); a failure before publication replays
the undo log and abandons the record (`rollbackUnderBarrier`, `api.go:7605`).
**The statement is deliberately not atomic**: that is the feature, and it is the
semantics Neo4j defines. The contract is stated in the godoc and in
`docs/cypher.md`.

**Consistency.** Every batch passes the same commit-time checks as a single
statement: serialization conflict, NOT NULL and property-type checks on touched
nodes, UNIQUE reservations (`conTxn`), index-buffer and count-store commit
(`api.go:7468-7580`). Each committed batch leaves the graph satisfying every
declared invariant; the catalog can change between two batches, and each batch
is built, run and checked against the catalog of its own instant (D8).

**Isolation.** The outer query reads at S0, a revocable snapshot validated after
each batch's inputs are read (B.2.2), so every outer row is exact at S0 (Part A
argument, A.3). Batch *k* is snapshot-isolated at its own start instant, which is
at or after batch *k-1*'s commit. A concurrent reader sees each batch wholly or
not at all; it can see batches `1..k` while batch *k+1* runs — the stated,
intended effect.

**Durability.** Batch *k* is acknowledged as committed only after its WAL fsync
(`CommitWALOnly` before publish, `api.go:7515-7535`). Recovery replays each
batch's transaction independently and drops any transaction without its
`OpCommit` (`recovery.go:2349`). No WAL format or recovery change.

**Crash at every step** (`kill -9`; *k* is the batch in progress):

| # | Crash point | State after recovery |
|---|---|---|
| 1 | Before batch 1 opens (outer pull, parse, plan) | Nothing applied. |
| 2 | Batch *k*: buffer filled, before `store.BeginCtx` | Batches `1..k-1`. |
| 3 | Batch *k*: body applying (eager in memory) | Batches `1..k-1`; *k*'s ops were never appended. |
| 4 | Batch *k*: WAL append in progress, `OpCommit` not durable | Batches `1..k-1`; *k*'s partial frames discarded (`recovery.go:2349`). |
| 5 | Batch *k*: after fsync, before publish (`mvcc.commit.post-fsync-pre-publish`, `api.go:7535`) | Batches `1..k`. *k* is durable but was never acknowledged — the same contract as a single statement. |
| 6 | Between batch *k*'s publish and batch *k+1*'s fill (new point `cypher.intx.batch-committed`) | Batches `1..k`. |
| 7 | After the last batch, before `RunInTx` returns or Bolt answers | All batches. The client saw no acknowledgement. |
| 8 | During a checkpoint taken between batches | Checkpoint contract unchanged; batches `1..k` from snapshot plus WAL. |

The client learns the committed count only from the `InTransactionsError` or the
final `SUCCESS`; after a crash it must inspect the data, as with any
unacknowledged commit.

### B.4 Prior art (insight only)

* **Neo4j**, commit `2994b43b44f35bf6520bd2667ab181bb76a45585` (GPLv3):
  `community/cypher/interpreted-runtime/src/main/scala/org/neo4j/cypher/internal/runtime/interpreted/pipes/AbstractSerialTransactionsPipe.scala`
  groups outer rows eagerly into batches of `n` (`eagerGrouped`) and runs each
  batch through `TransactionPipeWrapper.createInnerResultsInNewTransaction`
  (`TransactionPipeWrapper.scala`), which opens an inner transaction, consumes
  the body's rows **before** commit, commits, and rolls back on failure.
  `assertTransactionStateIsEmpty` (`:573`) forbids outer writes. Adopted: eager
  batches, consume-before-commit, outer read-only, per-batch rollback. Not
  adopted: the outer transaction's read-committed reads.
* **Memgraph**, commit `45c19a7176090bafbcaa33a2ed490a35c9be7604` (BSL 1.1):
  `PeriodicCommit` (`src/storage/v2/inmemory/storage.cpp:1472`) commits and
  restarts the same accessor with a new start timestamp, so the whole query,
  outer pipeline included, moves to a new instant per batch; the operator is
  `PeriodicCommitCursor` (`src/query/plan/operator.cpp:11049`). Not adopted: the
  outer would read at several instants within one statement.
* **PostgreSQL**, commit `dd4b3eb20346bcffb7d44a3a935b6e6e252663b6`:
  `HoldPinnedPortals` (`src/backend/utils/mmgr/portalmem.c:1278`) allows a
  `COMMIT` inside a procedure's cursor loop only when the cursor is read-only
  (`PORTAL_ONE_SELECT`) and persists it so it survives the commit; the next
  statement runs in a new transaction with a new snapshot. Adopted: read-only
  driver, frozen driver instant, fresh snapshot per transaction.

### B.5 Public API changes

| Identifier | Change |
|---|---|
| `var ErrInTransactionsNotAutocommit error` | **New sentinel** in `cypher`: returned by `Run`, `Session.Run`, `ExplicitTx.Exec`. |
| `type InTransactionsError struct { Batch, CommittedBatches int64; Err error }` with `Error() string`, `Unwrap() error` | **New typed error**: a batch failed, was rolled back, and `CommittedBatches` batches remain committed. `errors.Is` reaches the cause. |
| `ir.CallSubquery.InTransactions`, `ir.CallSubquery.BatchSize` | **New fields.** |
| `ast.CallSubquery.InTransactions`, `ast.CallSubquery.BatchSize` | **New fields.** |
| `RunInTx`, `RunAny`, `Session.RunInTx`, `Session.RunAny` godoc | State the non-atomic contract of a batched statement. |
| `docs/cypher.md` | CALL section and Known limitations updated. |

**Bolt, visible on the wire.**

* Autocommit `RUN` of a batched statement executes all batches during `RUN`
  (materialised, as every write today); `PULL` streams the buffered rows.
* `RUN` inside `BEGIN` → `FAILURE` (code: D9).
* A failed batch → `FAILURE` whose message names the batch and the committed
  count; its code must **not** be transient (D9), because a driver or user retry
  would re-apply committed batches.
* Terminal `SUCCESS` `stats` are the sums over all batches.

### B.6 Test plan per acceptance criterion

| Criterion | Test |
|---|---|
| Approved design in `docs/` | This document, after approval. |
| Commits every `n` rows, observed by a second reader mid-statement | `export_test.go` seam `inTxBatchCommittedHook(k)`: the hook blocks after batch 1; a second goroutine runs `Engine.Run("MATCH (x:B) RETURN count(x)")` and asserts exactly `n`; then releases; final count `N`. Run under `-race` with a WAL-backed engine on the RAM drive. |
| Failure in batch *k* leaves `1..k-1` committed, *k* rolled back | Body that fails on a chosen row (division by zero, then a UNIQUE violation, then an injected WAL fsync error): count equals `(k-1)·n`; `InTransactionsError{Batch:k, CommittedBatches:k-1}`; indexes, count store and constraint reservations consistent (existing invariant checkers in `docs/test-battery.md`). |
| Crash/recovery battery green | `internal/crashinject`: a child runs a batched statement and is killed at `mvcc.commit.post-fsync-pre-publish` with `GOGRAPH_CRASH_AFTER=k-1` (crash points 5) and at the new `cypher.intx.batch-applied-pre-commit` and `cypher.intx.batch-committed` points (3, 6); the parent recovers and asserts the table in B.3. The full battery runs only on user request. |
| Refusal in explicit transactions and `Run` | `Run`, `Session.Run`, `ExplicitTx.Exec` and Bolt `BEGIN`+`RUN` return `ErrInTransactionsNotAutocommit` and open nothing (horizon `Active()` unchanged). |
| Compile-time rules | Nested, `UNION`, outer write, two occurrences, bad batch size, `ON ERROR`: each rejected with its stated reason. |
| Revocation of the outer snapshot | Budget 1 byte plus churn: the statement stops between batches with `InTransactionsError` wrapping `ErrSnapshotTooOld`; earlier batches present. |
| Checkpoint not starved | A checkpoint requested mid-statement completes before the statement ends. |
| Leaks | `goleak`; horizon `Active()` and store `inflight` back to baseline after success, failure, cancellation. |
| openCypher TCK 3897/3897 | Run on user request (the parser changes). |
| `go test -race` on changed packages | `./cypher/...` targeted tests, `./cypher/parser/...`, `./internal/cypherdocgate/`, `./bolt/server/` targeted tests. |

---

## Part C — Shared mechanism, order, open decisions

### C.1 The shared mechanism: `stmtLife`

One unexported type in `cypher`, created by every statement entry point and held
by its `Result`:

```go
// stmtLife owns every resource a statement holds beyond a single call frame.
type stmtLife struct {
    g        *lpg.Graph[string, float64]
    snap     *lpg.Snapshot     // the statement's read instant (revocable)
    ownsSnap bool              // false for an explicit read transaction's snapshot
    cancel   context.CancelFunc
    op       exec.Operator     // open tree of a deferred read, or the outer tree of a batched statement
    quota    *atomic.Int64     // deferred-result quota unit, nil when not deferred
    mem      *globalMem; charged int64
    batches  int64             // committed batches (IN TRANSACTIONS)
    released atomic.Bool
}
func (l *stmtLife) check() error   // CheckSnapshot after a unit of reads
func (l *stmtLife) release()       // cancel → op.Close → EndRead → memory → quota, once
func (l *stmtLife) releaseAsync()  // finalizer form: cancel → EndRead → memory → quota; never blocks
```

| Resource | Part A owner today → after | Part B |
|---|---|---|
| Read snapshot | `runRead` defer → `stmtLife` | outer S0 in `stmtLife` |
| Operator tree, workers | `materialize` → `stmtLife` | outer tree in `stmtLife` |
| Memory charge | `Result` → `stmtLife` | batch buffer charged to `stmtLife` |
| Write transaction, WAL tx, undo | unchanged (eager) | **per batch**, opened and finished inside the driver; never owned across batches |
| Schema gate | unchanged | statement-scoped in the driver (D8) |

The hypothesis holds with one refinement: sub-transactions are **not** stored in
the lifecycle across batches. A batch's transaction lives inside one bracket and
is finished before the next batch opens, which is what keeps checkpoints and the
horizon free between batches. The lifecycle owns only what spans batches: the
outer snapshot, the outer tree, the memory charge and the batch count.

### C.2 Implementation order

1. **`stmtLife` with today's behaviour** (refactor, no contract change): `runRead`
   and `runInTxAttempt` route snapshot, tree and memory release through it;
   `Run` still releases before returning. Tests: existing suites of `cypher`.
2. **#3201** on step 1: grammar, sema, IR, driver, errors, refusal, crash points,
   tests B.6. It needs no deferred `Result` and no Bolt protocol change.
3. **#3224 deferral**: `RunStreamed`, quota, per-row validation, finalizer form,
   `ExplicitTx` closing its deferred results, tests A.6 except Bolt.
4. **#1825** on step 3: lazy entity cells boxed in `Next`.
5. **#1826** on step 3: open tree across `PULL`, byte cap in `Next`,
   `RunAnyStreamed` in `handleRun`, Bolt wire tests, D4 and D5.

Steps 2 and 3 are independent after step 1; #3201 comes first because it carries
the ACID review the user required and changes no read contract.

### C.3 Open decisions for the user

Each is numbered for reference; one is to be answered at a time.

* **D1 — Surface of deferral.** a) New opt-in entry points `Engine.RunStreamed`
  and `Session.RunAnyStreamed`; `Run` keeps its materialised contract.
  b) An `EngineOptions` flag that makes every `Run` deferred. c) Always defer.
  **Recommended: a)** — no existing embedded caller sees the error-contract
  change; Bolt opts in.
* **D2 — `RowAt` on a deferred Result.** a) Current row only, documented.
  b) Keep random access by boxing every row before `Run` returns (defeats #1825).
  c) Add `RowAtErr(i) ([]expr.Value, error)`. **Recommended: a).**
* **D3 — Deferred-result quota.** a) `MaxDeferredResults`, default 256, degrade to
  materialise when full. b) Same cap, but return a typed saturation error.
  c) No cap. **Recommended: a)** — saturation costs memory, never an error, and
  the horizon never overflows.
* **D4 — Idle open autocommit stream.** a) Extend `MaxTxIdleTime` to an open
  autocommit stream. b) A new `MaxStreamIdleTime` option. c) Rely on revocation
  and `ConnTimeout` only. **Recommended: a)** — Neo4j treats the stream as an
  open transaction, and one bound is simpler to operate.
* **D5 — Cap trip on a streamed result.** a) Deliver rows below the cap, then
  `FAILURE LimitExceeded`. b) Pre-check impossible; keep materialising when a cap
  is set (no streaming under caps). **Recommended: a)**, documented as a wire
  change.
* **D6 — Write statements and the commit-instant snapshot.** a) Write statements
  stay eager. b) New `lpg` slot-handoff snapshot (start instant + own commit) for
  deferred write results. c) Snapshot at the commit instant. **Recommended: a)**
  now; b) only if measured; c) rejected (breaks per-statement SI, adds a frontier
  wait).
* **D7 — Outer instant of a batched statement.** a) Frozen at statement start,
  revocable. b) A new snapshot per batch (Memgraph). c) Read committed (Neo4j).
  **Recommended: a)** — one consistent driver, no new primitive, no risk of the
  outer re-reading rows the body created.
* **D8 — Schema gate during a batched statement.** a) Hold it weakly for the
  whole statement (DDL waits, bounded by its own context). b) Take it per batch
  and re-validate the plan's catalog version before each batch. a) was built
  first. **Replaced by b) in rmp #4011**, without revalidation: a batch waits for
  a write-admission slot, and a wait that holds the gate closes a cycle with
  `DROP INDEX` and the slot holders. The logical plan is made before the gate is
  taken in every write, and each batch builds its own physical plan under it.
* **D9 — Bolt codes.** Refusal in `BEGIN`: a) `Neo.ClientError.Statement.SemanticError`;
  b) `Neo.ClientError.Transaction.ForbiddenDueToTransactionType`. Batch failure:
  a) the cause's code, except a transient cause becomes
  `Neo.DatabaseError.Statement.ExecutionFailed`; b) always
  `Neo.DatabaseError.Statement.ExecutionFailed`. **Recommended: refusal b), batch
  failure b)** — never transient, because a retry would duplicate committed
  batches. Both codes must be confirmed against Neo4j's `Status.java` at
  implementation; they were not verified in source for this document.
* **D10 — Batch size bound.** a) `n ≥ 1`, buffer charged to `maxResultBytes`.
  b) Also cap `n` by `MaxResultRows`. **Recommended: a)** — memory is what needs
  bounding, and the byte cap already does it.

---

## Part D — Implementation record: steps 1 and 2 (#3201)

The user approved D1–D10 as recommended. Steps 1 (`stmtLife`) and 2 (#3201) are
implemented; step 3 and #1825/#1826 are not. This part records where the code
differs from Parts A–C and every exported identifier it adds.

### D.1 Deviations from the design

1. **`stmtLife` holds only the snapshot** (`cypher/stmt_life.go`). C.1 also lists
   the operator tree, its cancel, the memory charge and a quota unit; those serve
   deferral (step 3) and are added with it. `runRead` routes its snapshot through
   the type; `runInTxAttempt` holds no read snapshot, so nothing of it moved.
2. **The clauses after the CALL read at an instant after the last batch, not at
   S0.** B.2.1 left their instant implicit. At S0 a node the body created does
   not exist and a property it set has its old value, so `RETURN n.x` after the
   CALL would read the wrong state. The final read takes a snapshot through the
   statement's session, which waits for the last batch's commit.
3. **Three builds.** The outer query is built by the read builder at S0 without
   a result root (`buildInTxOuter`); each batch is built by the write builder as
   the body over the batch's buffered rows (`buildInTxBatch`); the whole plan is
   then built by the read builder with the IN TRANSACTIONS node replaced by the
   batches' rows (`buildInTxRows`). Layout and scope facts pass between builds
   through `inTxBuild`. The entry's build memos are not used by these builds.
4. **The batches' output rows are kept until the statement ends**, because the
   clauses after the CALL run over all of them. Each batch is capped by what the
   earlier batches left of `MaxResultRows` and `MaxResultBytes`, so a cap trip
   rolls the batch that crossed it back. The kept rows are bounded by those
   per-statement caps; they are not charged to the engine-wide memory ceiling,
   which only the final `Result` is.
5. **A build-only batch.** When the outer query produces no row, one batch over
   zero rows is built and rolled back, never committed, to learn the output
   layout. It is not counted as a batch.
6. **`EXPLAIN` and `PROFILE` of the statement are refused** (unexported
   `errInTxPlanPrefix`); `Engine.Explain` still renders its logical plan.
7. **A statement may end with the CALL** (user decision, added in this unit). A
   second inline alternative of `singlePartQ`,
   `readingStatement* CALL LBRACE regularQuery RBRACE (IN ID (OF expression ID)?)?`,
   lets any query, plain or IN TRANSACTIONS, conclude with a CALL subquery. As in
   Neo4j (`Query.checkLastClause`, neo4j/neo4j 2994b43b, insight only) only a unit
   subquery may conclude; one that returns columns is refused with
   `InvalidClauseComposition`. Such a statement returns no row and no column; a
   batched one keeps none of its batches' rows and skips the final read.
8. **Grammar.** `TRANSACTIONS`, `ROW` and `ROWS` are matched as `ID` tokens and
   checked in the visitor, so no token id moved and the words remain usable as
   identifiers. ATN states moved by +9 from `readingStatement` onward and the
   `atom` decision by +2, then by +22 and +4 from `singlePartQ` onward for the
   concluding CALL (item 7); `gen-patches.patch` was shifted accordingly.
9. **Routing.** `QueryHasWritingClause` also returns true for the word
   `TRANSACTIONS`, so `RunAny` and `Session.RunAny` send a read-only body to the
   autocommit write path. A false positive only routes a read to `RunInTx`. The
   explicit read transaction uses an unexported variant without that word.
10. **One hint state per statement**, shared by the three builds and judged once,
    after the final build.
11. **`InTransactionsError.Batch` is 0** for a failure after the last batch (the
    final read). Every runtime failure of the statement, including one in batch
    1, is an `*InTransactionsError`.
12. **The session wait between batches** is pinned by
    `TestInTransactions_BatchWaitsForThePreviousCommit`: a peer transaction
    reserves a commit instant before the statement and publishes it 100 ms after
    batch 1, holding the frontier below batch 1. With the wait removed, batch 2
    misses batch 1 (verified by mutation).

### D.2 Exported identifiers added

| Package | Identifier |
|---|---|
| `cypher` | `var ErrInTransactionsNotAutocommit error` |
| `cypher` | `type InTransactionsError struct { Err error; Batch, CommittedBatches int64 }`, `(*InTransactionsError).Error`, `(*InTransactionsError).Unwrap` |
| `cypher` | `const DefaultInTransactionsBatchSize int64 = 1000` (not in B.5) |
| `cypher/ast` | `CallSubquery.InTransactions bool`, `CallSubquery.BatchSize Expression` |
| `cypher/ir` | `CallSubquery.InTransactions bool`, `CallSubquery.BatchSize int64`, `CallSubquery.BatchSizeExpr ast.Expression` (B.5 named one field; the literal and the parameter are split as in `ir.Limit`) |
| `cypher/ir` | `func FindInTransactions(plan LogicalPlan) *CallSubquery` (not in B.5) |

Bolt codes (D9), verified in `community/common/src/main/java/org/neo4j/kernel/api/exceptions/Status.java`
at neo4j/neo4j commit `2994b43b44f35bf6520bd2667ab181bb76a45585`:
`Statement.ExecutionFailed` (DatabaseError) and
`Transaction.ForbiddenDueToTransactionType` (ClientError). Neo4j's own choice of
code for this refusal was not located in source.

### D.3 Crash points added

* `cypher.intx.batch-applied-pre-commit` — `execUnderBarrier`, after a batch is
  applied and before `commitUnderBarrier` (B.3 row 3).
* `cypher.intx.batch-committed` — `runInTransactions`, after a batch's commit
  and before the next batch fills (B.3 row 6).

### D.4 Step 3 (#3224 deferral) and #1826: deviations

Steps 3 and #1826 are implemented; #1825 is not (D.6).

1. **Explicit-transaction statements stay materialised.** Only the autocommit
   entry points stream (`Engine.RunStreamed`, `Session.RunAnyStreamed`, Bolt
   autocommit `RUN`). `ExplicitTx` therefore never holds a deferred Result, and
   A.2.6's closing of deferred results at `Commit`/`Rollback` is not needed.
2. **A streamed read declines the parallel scan-project tier**
   (`tryBuildParallelScanProject`, `buildOpts.streamed`). That operator buffers
   every worker's output before emitting the first row, which is the whole
   result in memory and contradicts #1826's bounded-memory criterion. The
   parallel aggregation tiers, whose output is small, are unchanged. **This
   costs single-query throughput and needs a decision (D.7).**
3. **The finalizer closes a dropped stream on a goroutine of its own**, which
   joins the operator tree and then ends the snapshot. A.2.2 proposed ending the
   snapshot without joining the tree; joining first keeps the order "no read
   after release" on this path too, and still never blocks the finalizer.
4. **No memory charge in the lifecycle.** A streamed Result retains no rows, so
   it charges nothing to `GlobalMaxResultBytes`; the row and byte caps are
   enforced cumulatively as rows are produced (D5).
5. **Panics during iteration.** A streamed Result runs its operator tree in
   `Next`, outside `RunStreamed`'s recover boundary, so `Next` converts an
   operator panic to an error wrapping `ErrInternalPanic`. Over Bolt such a
   panic now ends the exchange with `RUN SUCCESS` then `PULL FAILURE
   Neo.DatabaseError.General.UnknownError`, where it used to fail the `RUN`. It
   is the one change in Bolt message order outside D5 and the revocation case
   A.2.3 already names. On every path, streamed or not, a recovered panic closes
   the operator tree before the snapshot or the transaction of the statement ends
   (rmp #4016); a second panic, raised by the closing, is dropped.
6. **`RowAt` on a streamed Result panics for any row but the current one**,
   as it already panics for an index out of range (D2).

### D.5 Exported identifiers added in step 3

| Package | Identifier |
|---|---|
| `cypher` | `func (e *Engine) RunStreamed(ctx context.Context, query string, params map[string]expr.Value) (*Result, error)` |
| `cypher` | `func (s *Session) RunAnyStreamed(ctx context.Context, query string, params map[string]any) (*Result, error)` |
| `cypher` | `EngineOptions.MaxDeferredResults int` |
| `cypher` | `const DefaultMaxDeferredResults = 256` (not in A.5) |

`bolt/server` adds no export. `MaxTxIdleTime` now also bounds an open
autocommit result stream (D4); the reaped stream's next message receives
`Neo.ClientError.Transaction.TransactionTimedOut`.

### D.6 #1825 not implemented: its acceptance criterion needs a decision

A.7 says #1825 keeps entity cells as ids and boxes them in `Next`. With
streaming in place, `Next` is where the operator tree runs, so a streamed
Result already boxes each entity when its row is produced, once, with the
snapshot held and validated: moving the boxing inside `Next` changes nothing
measurable. The task's criterion — "entity projections avoid per-row boxing" —
cannot be met by boxing in `Next`; it needs one of: (a) a reused per-column
node buffer whose values are valid until the next `Next`; (b) a Bolt path that
encodes an entity straight from the snapshot, bypassing `expr.NodeValue`, with
the validation placed before the record is sent; (c) closing #1825 as subsumed
by streaming. This is put to the user rather than chosen here.

### D.7 Measured: bounded memory against single-query throughput

A/B against base `79722ef5`, both built outside the repository, interleaved,
`-count=5`, `GOGRAPH_FSYNC_LATENCY=off`, Apple M4 (raw files in
`/Volumes/DataAUX/cache/u29v/`). Both benchmarks drive a Bolt session: RUN,
PULL all, every RECORD encoded.

| Benchmark | sec/op | B/op | allocs/op |
|---|---|---|---|
| `BoltPullEntities` (RETURN n, 2,000 nodes, 8 properties) | 1.919 ms → 1.952 ms (+1.73 %, p=0.032) | 2.555 Mi → 2.524 Mi (−1.21 %) | 73.81 k → 73.81 k |
| `BoltPullScalarsLarge` (2 scalar columns, 100,000 nodes) | 11.67 ms → 27.52 ms (**+135.84 %**, p=0.008) | 11.82 Mi → 5.45 Mi (−53.93 %) | 402.3 k → 401.1 k |

Heap in use halfway through a 200,000-row PULL, after a GC
(`TestBoltPullHeapHalfway`, `STREAM_HEAPPROF_DIR`): base +26.6 MB over the
pre-PULL heap; streamed +2.9 MB; streamed with the parallel tier left on
+20.1 MB. In the halfway heap profile the base's query-side holders are
`ParallelScanProject.runMorsel` (9.19 MB cum) and `Result.materialize`
(6.11 MB); the streamed profile shows none, its residue being the benchmark
sink's 1 MiB encode buffer.

The regression is the parallel tier, not streaming: with the tier left on, the
streamed `BoltPullScalarsLarge` runs at 11.0–11.8 ms, base parity, and holds
+20.1 MB. Options: (a) keep the tier off for streamed reads — bounded memory,
slower single large queries (under concurrency the parallel governor grants
one worker anyway); (b) keep it on — base speed, memory O(result) for every
scan above the parallel threshold, so #1826's criterion fails exactly where it
matters; (c) make the parallel scan-project stream: workers fill bounded morsel
buffers consumed in order, bounding memory at W morsels while keeping the
parallelism. Recommended: (c), with (a) until it lands.

### D.8 #1825 and #3228: implementation record

The user chose D.6 (b) for #1825 and D.7 (c) for #3228 (2026-12-04); both are
implemented.

**#1825 — entities encoded from the snapshot.** When a streamed read's result
root is its RETURN projection (`buildPlanEngine`, `buildOpts.lazyRoot`), that
projection's node and relationship fast paths emit a reusable per-column cell
(`cypher/entity_cell.go`) instead of `expr.NodeValue` / `expr.RelationshipValue`.
By default `Result.Next` boxes the cells before it validates the snapshot, so a
caller sees exactly the old values. The Bolt server switches its result to
direct reads (`Result.ReadEntitiesDirectly`): it reads each cell through
`Result.EntityAt` straight into the PackStream structure (`entityToStruct`), then
calls `Result.CheckRow` — the byte cap over what it read, then the snapshot —
before the row is sent. A row whose root is not the RETURN projection (ORDER BY,
LIMIT, DISTINCT above it) and every row built by a parallel worker keep the eager
values. The byte cap trips at the same row in both modes
(`TestStreamed_DirectEntitiesRevocationAndCap`).

**#3228 — the parallel scan streams.** A streamed read plans
`ParallelScanProject` again, with `WithStreamWindow`
(`cypher/exec/parallel_scan_window.go`). A feeder goroutine walks the node
source and hands its ids over one morsel at a time through a channel of
`window` morsels; workers take a token, then the next morsel, and post its rows
to the slot `k mod window`; the consumer reads the slots in walk order and
returns a token per morsel consumed. At most two morsels per worker are taken
and not consumed, the feeder runs at most a window ahead, rows come out in the
serial scan's order, a consumer that stops pulling stops the workers and the
feeder, and `Close` cancels and joins them all.

**Governor contract (user decision D.9 b, 2026-12-04).** A materialised leaf
asks the governor for its budget after its walk, capped by the morsel count it
then knows, and abandons the walk for the serial plan when peers push the budget
to one during it (rmp #2125). A streamed leaf walks while it emits, so it
decides at Init: it registers, takes the pre-walk serial plan when the budget is
already one (unchanged), and otherwise asks for its budget against the leaves in
flight at that moment, capped by the morsel count its source's size hint
implies; a budget of one with a serial plan runs that plan, and without one runs
the window with one worker. Once decided it keeps its workers, as a materialised
leaf keeps them after its walk. The mid-walk abandonment has nothing to abandon
in this mode: no id is collected up front. The leaf's fleet-wide result budget is not applied in this mode:
consumed in order, a per-worker stop would end the stream short of the cap. The
streamed Result enforces the caps row by row.

Since rmp #4136 every `ParallelScanProject` the engine plans runs in this mode, streamed or
not. The result budget of the other mode ended the leaf at the first rows, which an
operator above it took for all of them. Under a limit of memory the window has an account of
its own (`WithWindowMemory`): a worker waits for the consumer when the window holds half of it,
but never the worker of the morsel the consumer asks for, so one can always go on. When the
account refuses more, the scan ends its workers and runs the remaining morsels, the refused one
first, on the goroutine of the consumer (`WithSerialFallback`).

Fixed on the way: a PULL n (or DISCARD n) whose peek at row n+1 met an error
answered SUCCESS `has_more: false` and lost the error; a streamed result makes
that error reachable, so the peek now ends the stream with FAILURE.

Exported identifiers added:

| Package | Identifier |
|---|---|
| `cypher` | `type Entity struct{…}` with `IsRelationship`, `ID`, `StartID`, `EndID`, `Type`, `Labels`, `Properties` |
| `cypher` | `func (r *Result) ReadEntitiesDirectly() bool`, `func (r *Result) EntityAt(col int) (Entity, bool)`, `func (r *Result) CheckRow() error` |
| `cypher` | `func PropertyToValue(v lpg.PropertyValue) expr.Value` |
| `cypher/exec` | `func (op *ParallelScanProject) WithStreamWindow() *ParallelScanProject` |

### D.9 Measured: #1825 and #3228

A/B against base `b1f69ed2` (streamed, serial) and the materialised arm
`79722ef5`, all built outside the repository, interleaved, `-count=5`,
`GOGRAPH_FSYNC_LATENCY=off`, Apple M4; raw files in
`/Volumes/DataAUX/cache/u29v/` (`ab2-*.txt`).

| Benchmark | vs b1f69ed2 | vs 79722ef5 (materialised) |
|---|---|---|
| `BoltPullEntities` sec/op | 1.940 → 1.382 ms (**−28.75 %**, p=0.008) | 1.921 → 1.382 ms (−28.05 %) |
| `BoltPullEntities` B/op | 2.524 → 1.637 Mi (−35.14 %) | |
| `BoltPullEntities` allocs/op | 73.81 k → 55.81 k (−24.39 %) | |
| `BoltPullScalarsLarge` sec/op | 27.513 → 7.887 ms (**−71.33 %**, p=0.008) | 11.336 → 7.887 ms (−30.42 %) |
| `BoltPullScalarsLarge` B/op | 5.448 → 8.752 Mi (+60.66 %) | |

Heap in use halfway through a streamed PULL, after a GC
(`TestBoltPullHeapHalfway`): at 200,000 rows the windowed parallel scan holds
+7.75 MB over the pre-PULL heap (b1f69ed2 serial +3.04 MB; materialised
+26.6 MB). It grows only slowly with the result: +7.26 MB at 100,000 rows,
+7.75 MB at 200,000, +9.80 MB at 400,000. In the halfway profile the query's
share is `ParallelScanProject.runMorsel` (3.04 MB cum, the window's rows) and
`collectNodeIDs` (1.61 MB at 200,000 rows: the operator collects every candidate
id, 8 bytes each, before it starts, as it always has); the rest of the delta is
the benchmark sink's encode buffer and allocator noise. A window of one morsel
per worker measured +7.0 to +7.2 MB and 8.4 ms, so the window is not what holds
the difference from the serial arm. #3228's criterion "+2.9 MB order" is
therefore not met as written: the bound is constant in the result size except
for the id collection, at about 2.6 times the serial figure.

**Re-measured after streaming the id collection (D.9 option b).** Heap in use
halfway through a streamed PULL, after a GC, two runs each: 100,000 rows +6.45 /
+6.41 MB; 200,000 rows +6.58 / +6.55 MB; 400,000 rows +6.55 / +6.64 MB —
constant in the result size. The halfway profile no longer shows
`collectNodeIDs`; the feeder holds 1.01 MB (`feedMorsels`). `BoltPullScalarsLarge`
vs b1f69ed2 (`-count=5`, interleaved): 27.583 → 7.415 ms (−73.12 %, p=0.008),
B/op 5.448 → 9.493 Mi (+74.25 %), allocs/op +0.33 %.
