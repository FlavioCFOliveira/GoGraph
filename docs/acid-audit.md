# ACID Compliance Audit

> **Historical (rmp task 3495, 2026-12-16).** This audit covers the in-memory engine and the snapshot + WAL store, which sprint 382 removed (D642). It is not an assessment of the paged engine. The paged engine's commit, durability and recovery are [`persistence.md`](persistence.md) §5–§7; its isolation is [`isolation-design.md`](isolation-design.md).

Status: **complete** — all five gaps (F1–F5) are fixed, committed, and
verified; the module is ACID compliant across its full extent (the in-memory
engine, the store/txn transactional layer, the Cypher query engine, and the
persistence stack). This document records, with first-hand `file:line`
evidence, every gap found between the module's behaviour and the ACID mandate
stated in `CLAUDE.md` ("100% ACID Compliant"), and its resolution. Verified by
`go test ./...` (61 packages green, openCypher TCK 3897 intact) and a
comprehensive `go test -race` battery (zero data races), with the full
durability suite under crash injection (`internal/crashinject`, `store/wal`,
`store/recovery`).

> **Note (2026-09-08): every figure and `file:line` anchor below is as of the
> 2026-05-29 evidence baseline, and must be read that way.** Two things have
> moved, and neither is corrected in place, deliberately:
>
> 1. **"61 packages green" is the package count of the tree that was audited.**
>    `go list ./...` reports **137** packages today. The number is a property of
>    the run, not a claim about the module, so it is left as recorded.
> 2. **The `file:line` anchors in the F1–F5 "Evidence" sections point at
>    PRE-FIX code, and pointing them at the current tree would be wrong.** Each
>    section cites the defect as it stood before its own fix; the code those
>    lines described has since been replaced by the fix the same section
>    records. `store/txn/txn.go:436-456` and `:457-463`, for instance, cited the
>    one-frame-per-op `Tx.Commit` loop and now land inside the `txn.Options`
>    struct's field comments — an unrelated place, not a moved version of the
>    same code. The same holds for `store/wal/format.go:53-84`,
>    `store/recovery/recovery.go:662-683`, `store/wal/writer.go:54-65` and
>    `:124-152`, `store/snapshot/writer.go:177-184`,
>    `store/checkpoint/checkpoint.go:234-244` and `store/snapshot/full.go:41-66`.
>    Read them as citations into the 2026-05-29 tree — recoverable with
>    `git show`, not with a grep of HEAD.

ACID is defined here exactly as the mandate states:

- **Atomicity** — every transaction is all-or-nothing: either every write
  becomes visible together or none of them do. Partial application after a
  crash or error is forbidden.
- **Consistency** — every committed transaction leaves the graph satisfying
  every declared invariant; reads never observe an invariant-violating state.
- **Isolation** — concurrent transactions behave as if serialised; readers
  never observe the partial writes of an in-flight transaction; writers never
  silently overwrite each other.
- **Durability** — once a commit acknowledgement is returned, the change
  survives process crash, host crash, and `kill -9`.

## Scope and method

The audit covers the full write/read/recovery path, not only `store/`:

- `store/wal` — the write-ahead log (frame format, fsync, truncate).
- `store/txn` — the transaction surface (`Begin`/`Commit`/`Rollback`).
- `store/recovery` — snapshot + WAL replay on `Open`.
- `store/checkpoint` — the background snapshot+truncate loop.
- `store/snapshot` — the on-disk snapshot writer/reader.
- `graph/adjlist`, `graph/lpg` — the in-memory engine readers/writers see.
- `cypher/exec` — the write operators (CREATE/SET/MERGE/DELETE) that produce
  multi-op transactions.

Evidence baseline (2026-05-29): `go test -race ./store/... ./internal/crashinject/...`
is **green**. The gaps below are therefore *untested* paths, not failing
tests: the suite validates atomicity only for **single-op** transactions
(`store/recovery/torn_tail_test.go:68` — "each commit is exactly one op").

## Findings

| ID | Property | Severity | Status | One-line |
|----|----------|----------|--------|----------|
| F1 | Atomicity | **Critical** | **fixed** | Multi-op transactions are not atomic across a crash — recovery can replay a *prefix* of a transaction's ops. |
| F2 | Durability + Consistency | **Critical** | **fixed** | A checkpoint writes a CSR-only snapshot then truncates the WAL, destroying committed labels/properties (and the mapper for non-string keys). |
| F3 | Isolation | **High** | **fixed** | The in-memory apply loop publishes ops one-by-one, so a lock-free reader can observe a partially-applied, in-flight transaction. |
| F4 | Durability | **Medium** | **fixed** | `wal.Open` never fsyncs the parent directory, so a freshly-created WAL file's directory entry may not survive a crash. |
| F5 | Atomicity | **Low** | **fixed** | `Tx.Commit` applies after `Sync`; an apply error mid-loop leaves the in-memory view partial while the WAL is fully durable, and returns an error although the transaction is durably committed. |

### F1 — Multi-op transactions are not atomic across a crash (Atomicity)

**Evidence.** The WAL frame carries no transaction identity: it is
`magic | version | len | crc32c | payload`, one mutation per frame
(`store/wal/format.go:53-84`). `Tx.Commit` appends one frame per buffered op
and calls `Sync` exactly once at the end (`store/txn/txn.go:436-456`).
Recovery replays frame-by-frame and applies each op immediately, stopping at
the first torn/CRC-bad frame after having already applied everything before it
(`store/recovery/recovery.go:662-683`). There is no commit record.

**Why it breaks Atomicity.** A transaction with N>1 ops (every Cypher
`CREATE`/`MERGE`/`SET`/multi-`DELETE` produces several ops in a single `Tx`)
can be torn between op *k* and op *k+1*: a crash, a torn tail write, or a CRC
failure on a middle frame leaves recovery applying ops `1..k` and dropping
`k+1..N`. Example: `CREATE (a:L {p:1})-[:R]->(b)` partially replays as "a node
with a label but no property" or "an edge whose endpoint lost its label" —
a state the transaction never intended to be visible.

**Fix (design under specialist review).** Introduce transaction atomicity in
the WAL so a torn multi-op transaction is dropped *entirely*. Two candidate
designs: (a) explicit COMMIT-record framing with a per-transaction sequence,
recovery buffering ops until the matching COMMIT; (b) encode the whole op
batch as a single CRC-protected frame (all-or-nothing by construction). The
chosen design must preserve replay of existing single-op v1/v2 WALs unchanged.

**Acceptance.** A new crash-injection scenario tears a multi-op transaction at
every interior frame boundary; recovery must yield either the full transaction
or none of it — never a prefix. Existing single-op torn-tail tests still pass.

**Resolution (fixed).** Implemented the commit-record design at the payload
layer (no `wal` frame-format bump). A new `txn.OpRecordV3` (0xFD) envelope
prefixes each typed op frame with a per-`Store` transaction sequence
(`txn.Store.txnSeq`), and a typed commit appends a trailing `txn.OpCommit`
marker frame for that sequence before the single `wal.Sync`
(`txn.Tx.appendAndSync`). `CommitWALOnly` uses the same framing. Recovery
(`openCodec`, the sole codec recovery path) buffers a v3 transaction's
ops and applies them only on reading the durable `OpCommit` marker; an
incomplete trailing transaction (no marker) is discarded. Backward compatible
with v2: v2 frames have no marker and self-commit exactly as before, so v2
on-disk WALs — and the cross-process SIGKILL/recovery fixtures — replay
unchanged, and a mixed v2-then-v3 log is also correct. (The v1 WAL record
format was removed (#929); a v1 frame is now rejected on read with
`recovery.ErrUnsupportedRecordVersion`.) The bufio 64 KiB
auto-flush is provably benign because durability is gated on the single fsync
and recovery discards any op frames not followed by a durable marker. Tests
(`-race` green across `store/...`, `internal/crashinject`, `cypher/exec`,
`bolt/...`): `recovery.TestRecovery_MultiOpTransactionAtomic_TornAtEveryBoundary`
commits a 6-op transaction and truncates the WAL at **every byte offset**,
asserting the recovered graph is empty for every truncation before the marker
and complete only for the whole WAL — never a prefix; the existing single-op
`torn_tail_test.go` and all crash-injection scenarios still pass (single-op
commits are trivially all-or-nothing as `[op][marker]` pairs). The legacy v1
fmt-codec write path (former `txn.NewStore`) was removed (#929); every
store now uses the v3 typed, durable-multi-op-atomic path.

### F2 — Checkpoint destroys committed labels/properties (Durability + Consistency)

**Evidence.** `checkpoint.runCheckpoint` builds a CSR from the adjacency list
and calls `snapshot.WriteSnapshotCSR` — the *legacy CSR-only* writer, whose own
doc says callers needing label durability must use `WriteSnapshotFull`
(`store/snapshot/writer.go:177-184`) — then immediately calls `wlog.Truncate()`
(`store/checkpoint/checkpoint.go:234-244`). The CSR snapshot captures adjacency
only: no labels, no properties, no indexes, no mapper.

**Why it breaks Durability/Consistency.** Labels and properties committed before
the checkpoint are durable *only* in the WAL. The checkpoint snapshot does not
capture them, and the truncate erases the WAL frames that held them. On the next
`recovery.Open` the graph rebuilds adjacency but the labels/properties are gone —
a committed transaction did not survive. For non-string node keys the loss is
worse: `WriteSnapshotFull` only emits `mapper.bin` (the NodeID↔key table) for
`N=string` (`store/snapshot/full.go:41-66`); for other `N` it relies on WAL
replay to re-intern keys, so truncating the WAL also strands the adjacency.

**Fix.** The checkpoint must persist a *self-sufficient* snapshot — CSR + labels
+ properties + indexes + mapper for **all** `N` — and fsync it durably
(including the parent directory and the publish rename) *before* truncating the
WAL. The crash-safe ordering is: write+fsync snapshot tmp dir → rename → fsync
parent dir → `wal.Sync` → `wal.Truncate`.

**Acceptance.** A test commits node/edge labels and properties, runs a
checkpoint (truncating the WAL), reopens via `recovery.Open`, and asserts every
label and property survives — for both string and non-string `N`. A
crash-injection scenario between snapshot-publish and WAL-truncate must never
lose committed data.

**Resolution (fixed).** `runCheckpoint` now calls `snapshot.WriteSnapshotFull`
(CSR + labels + properties + indexes + mapper) instead of the CSR-only
`WriteSnapshotCSR`, and truncates the WAL **only** when the resulting snapshot
is self-sufficient — detected by the presence of `mapper.bin` in the manifest
(`snapshotIsSelfSufficient`). For string keys (every production caller) the
snapshot is fully self-sufficient (v3) and the WAL is reclaimed as before, now
with labels/properties/mapper preserved. For non-string keys the snapshot lacks
`mapper.bin`, so truncation is skipped (surfaced via
`store.checkpoint.truncate_skipped_not_self_sufficient`) and the WAL is retained
and replayed at recovery — **no committed data is ever lost for any `N`**.
Regression tests: `recovery.TestCheckpointDurability_LabelsPropertiesEdgesSurvive`
(string `N`: edges + labels + node/edge properties survive with `WALOps == 0`),
`recovery.TestCheckpointDurability_NonStringKeysNotLost` (int64 `N`: guard
engages, WAL retained, all state survives), plus the strengthened
`recovery.TestSequencing_WALCheckpointWAL`, `checkpoint.TestCheckpoint_TransitionRecovery`,
and `bulk.TestSequencing_BulkCheckpointSnapshotRecovery`. Extending `mapper.bin`
to all key types (so non-string checkpoints can also truncate, bounding WAL
growth) is a tracked operational follow-up; it does not affect the Durability
guarantee, which now holds for every `N`.

### F3 — Readers can observe partial transactions (Isolation)

**Evidence.** The adjacency list publishes each single op atomically via
`atomic.StorePointer` per shard/slot, and readers are lock-free
(`graph/adjlist/adjlist.go:16-30, 92-99`). But `Tx.Commit` applies a
transaction's ops to the live graph one at a time in a plain loop
(`store/txn/txn.go:457-463`); the loop is not atomic with respect to concurrent
readers.

**Why it breaks Isolation.** A reader running concurrently with a committing
writer can load the graph after ops `1..k` are published and before `k+1..N`
are — observing a partially-applied, in-flight transaction. The mandate
requires "readers never observe the partial writes of an in-flight
transaction". Single-writer means write-write conflicts are out of scope, which
simplifies the target to *atomic visibility* of each transaction.

**Fix (design under specialist review).** Make a whole transaction's writes
flip visible to lock-free readers atomically (e.g. a single top-level
versioned-snapshot pointer swapped once per commit, with structural sharing so
no full-graph copy is needed), such that secondary indexes flip atomically too.
Read paths must stay lock-free and allocation-free on the hot loop.

**Acceptance.** An invariant checker runs many lock-free readers asserting a
cross-op invariant (e.g. "if the edge exists, both endpoint labels exist")
while a writer commits multi-op transactions, under `-race`; no reader ever
observes a violation.

**Resolution (fixed).** Delivered as a staged epic (F3.1–F3.6); design in
[`isolation-design.md`](isolation-design.md). A graph-level transaction-
visibility barrier — `lpg.Graph.ApplyAtomically` (write lock) and
`lpg.Graph.View` (read lock) — made a whole transaction's writes flip visible
to readers as one atomic step, so **no reader ever observes a partial
transaction**:

> **Mechanism updated since (rmp #2379, 2026-08-10).** The *guarantee* still holds,
> but the read side named here is gone: rmp #2344 removed `lpg.Graph.View`, and a
> reader now pins an MVCC snapshot (`BeginRead` / `ReadAt` / `EndRead`) instead of
> taking a lock. rmp #2378 (commit `509929e2`) completed the cross-substructure half
> by pinning each snapshot's visibility verdict per commit record — zero tears in
> 300 runs against a pre-fix 2–5 per 100. `ApplyAtomically` is unchanged.

- **store/txn API** (F3.2): `Tx.Commit` applies inside `ApplyAtomically`.
- **Cypher engine** (F3.3): `Engine.Run` executes inside `View`, `Engine.RunInTx`
  inside `ApplyAtomically`, each *materialising* its rows under the barrier so
  the lock is released before the caller iterates — deadlock-free for the lazy,
  caller-managed `ResultSet` (verified: `cypher/exec` never re-enters the
  barrier).
- **Secondary indexes** (F3.4): the `index.Manager` buffer is committed inside
  the same write barrier, so index seeks never observe a partial transaction;
  the live roaring label bitmaps already update there.
- **Checkpoint/recovery** (F3.5): the checkpointer runs its whole
  snapshot-capture + WAL-truncate window under the store's commit
  serialisation (`txn.Store.RunUnderCommitLock`, wired via
  `checkpoint.WithCommitSerialiser`), and additionally builds the CSR inside
  `lpg.Graph.View`. The earlier claim that the externally-supplied `storeMu`
  serialised the checkpoint against the engine apply was FALSE for the engine
  path: the engine holds the store's *private* commit mutex from
  `txn.Store.Begin` until the transaction commits in `cypher.Result.Close`
  (with the eager `ApplyAtomically` apply and the WAL `Append` both inside
  that window), and that mutex was never the same object as the `storeMu` an
  external checkpointer was constructed with. So the old wiring excluded
  nothing: the checkpoint could build the CSR mid-apply (a partial-transaction
  snapshot) and could truncate a WAL frame committed after the snapshot — and
  `wal.Writer.Truncate` discards the whole WAL prefix — losing that committed
  transaction. Running the window under the real commit mutex closes both: no
  transaction can be between `Begin` and commit while the checkpointer holds
  it, so the snapshot is a consistent transaction-boundary image and the
  truncation never drops a committed frame (recovery proven by F2). Verified
  under `-race` by `cypher.TestCheckpoint_SnapshotUnderBarrier_NoPartialTransaction`,
  which asserts both the partial-transaction invariant (every edge keeps both
  endpoints in the snapshot-only graph) and the no-committed-transaction-lost
  invariant.

Proven under `-race` by the invariant battery, all power-checked:
`lpg.TestIsolation_ApplyAtomically_View_NoPartialReads` (property atomicity,
364 626 violations without the barrier),
`lpg.TestIsolation_CrossSubstructure_EdgeImpliesLabels` (adjacency+label
atomicity), `txn.TestIsolation_Commit_NoPartialTransactionObservable`, and
`cypher.TestIsolation_Cypher_NoPartialWriteObservable` (concurrent Cypher
reads/writes, 3 321 violations without the barrier). TCK stays 3897 green;
the comprehensive `-race` battery passes; the barrier spawns no goroutines.

This is a correctness-first RWMutex barrier (the expert's "single visibility
flip"). Its costs — reader/writer mutual exclusion and `O(rows)` materialisation
allocations, both on the mutable-graph *transactional* path only — are documented
in `isolation-design.md`; the immutable-CSR analytics hot path is untouched and
stays lock-free. The lock-free per-shard `atomic.Pointer[Snapshot]` (Approach 1c)
is the tracked optimisation that removes both costs without changing the
isolation contract.

### F4 — WAL file creation is not durable against directory loss (Durability)

**Evidence.** `wal.Open` opens with `O_RDWR|O_CREATE|O_APPEND` and never fsyncs
the parent directory (`store/wal/writer.go:54-65`); `Sync` fsyncs the file only
(`store/wal/writer.go:124-152`). The snapshot package already fsyncs parent
directories (`store/snapshot/parent_fsync_unix.go`), but the WAL does not.

**Why it breaks Durability.** On POSIX filesystems, fsyncing a newly-created
file does not guarantee its directory entry is durable. A crash after the first
commit's file fsync but before the directory metadata is flushed can lose the
entire WAL file — and with it every transaction it held.

**Fix.** fsync the parent directory once after creating the WAL file (reuse or
mirror the snapshot package's parent-fsync helper, with the existing
unix/other build-tag split).

**Acceptance.** A unit test verifies the parent directory is fsynced on first
`Open` of a not-yet-existing WAL path; existing WAL tests still pass.

**Resolution (fixed).** Added a `parentDirFsync` helper to `package wal` with
the same unix/other build-tag split the snapshot package uses
(`store/wal/parent_fsync_unix.go`, `parent_fsync_other.go`). `wal.Open` now
stat-detects whether it is creating the file and, only on create, fsyncs the
parent directory once so the new file's directory entry is durable; appends
mutate the inode (made durable by `Writer.Sync`), so no per-`Sync` directory
fsync is added to the commit hot path. On Windows the helper is a no-op (the
directory entry is journalled). Tests: `wal.TestParentDirFsync_ExistingDir`,
`wal.TestParentDirFsync_MissingParent`, and
`wal.TestOpen_FreshCreateFsyncsParentAndReopens` (create path runs the fsync,
reopen skips it, frames round-trip). Verified to build for both `GOOS=windows`
and `GOOS=linux`.

### F5 — A failed Commit can be durably committed (Atomicity, minor)

**Evidence.** `Tx.Commit` fsyncs the WAL, then applies ops to memory; an apply
error mid-loop returns an error to the caller even though every op is already
durable in the WAL (`store/txn/txn.go:457-463`). The only reachable apply error
today is `adjlist.ErrShardFull`, and only when `MaxShardCapacity` is set.

**Why it is a wart.** The caller sees a non-nil error from `Commit` and may
assume the transaction did not happen, but on the next recovery the durable WAL
replays all ops — the in-memory and durable views disagree until restart.

**Fix.** Resolved as a by-product of F1 (atomic apply once the transaction is
known-durable) plus validating apply-ability before `Sync` where feasible, or
documenting the post-durability apply error as "committed; in-memory catches up
on next recovery" and surfacing it as a distinct sentinel.

**Resolution (fixed).** `Tx.Commit` now wraps a post-durability apply error in
the new exported sentinel `txn.ErrCommittedNotApplied` (which also wraps the
underlying `adjlist.ErrShardFull`), so a durable commit is never reported as a
plain, ambiguous failure — the caller can distinguish "committed durably; the
in-memory view is temporarily behind and recovery will reconcile" from a true
rollback, and must not retry. This is correct under F1: the transaction carries
a complete commit marker, and recovery rebuilds the graph **without** a
shard-capacity cap, so it replays the transaction in full and atomically. Test:
`recovery.TestCommit_DurableButApplyFails_ReconciledByRecovery` commits 400
edges into a `MaxShardCapacity:1` graph (apply overflows a shard after the WAL
is durable), asserts `Commit` returns `errors.Is(err, ErrCommittedNotApplied)`
and `errors.Is(err, adjlist.ErrShardFull)`, then recovers (uncapped) and
asserts all 400 edges are present (`WALOps == 400`). A full apply-ability
pre-check before `Sync` was considered but rejected: it would require either an
in-memory undo log or duplicating shard-capacity accounting, for a path only
reachable when a capacity cap is configured — disproportionate to the risk now
that the durable state is provably atomic and self-reconciling.

## Remediation order

1. **F2** (self-contained, highest data-loss risk) — checkpoint full snapshot.
2. **F1** (atomic WAL commit) — the central atomicity guarantee.
3. **F4** (WAL parent-dir fsync) — small, completes durability of creation.
4. **F3** (transaction-atomic visibility) — the deepest change; isolation.
5. **F5** (folded into F1).

Each item follows Specify → Implement → Test → Document and is tracked as an
atomic task in the `gograph` roadmap (`rmp`).
