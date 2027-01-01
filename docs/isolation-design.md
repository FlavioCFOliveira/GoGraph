# Isolation Design — Snapshot Isolation in the Paged Engine

This document states the isolation and durability guarantees of the paged
engine (`graph/lpg/paged`) and proves each one from the code that implements
it. Every step names the file and function it rests on. It describes the code
at sprint 382 (`f704d660`), after the old in-memory engine was retired; it
describes no design intent.

The on-disk layout the proof relies on is specified in
[`storage-format-v1.md`](storage-format-v1.md) (§7 record headers, §15
protocols). The anomalies the isolation level permits are catalogued in
[`isolation-anomalies.md`](isolation-anomalies.md).

## 1. Terms

| Term | Meaning | Defined in |
|---|---|---|
| commit ts | Commit timestamp, `1 ≤ ts < TxIDBase` (`1<<63`). | `graph/mvcc/mvcc.go` |
| txid | Transaction id, `≥ TxIDBase`: undo stream (12 bits), per-stream sequence (49 bits), flag bits `ImplicitTxBit`, `BoundedTxBit`. Never reused. | `graph/mvcc/commitstatus.go` `MakeTxID` |
| stamp | The first word of a versioned record header: the writer's txid while in flight, later optionally rewritten to its commit ts or `FrozenTS` (0). | `store/record/header.go`; format §7 |
| cid | Per-transaction write sequence (`uint32`) stored in the header next to the stamp. | `graph/lpg/paged/tx.go` `Tx.cid` |
| undo pointer | Header field naming the UPDATE undo record that holds the previous version. | format §7.2 |
| frontier | `Clock.ReadTS`: the newest commit ts below which no allocated commit is unfinished. | `graph/mvcc/mvcc.go` `Clock.ReadTS` |
| horizon | `Horizon.Oldest(frontier)`: the oldest start ts of any registered, non-revoked reader, capped at the frontier sampled before the scan. | `graph/mvcc/horizon.go` `Horizon.Oldest` |
| snapshot | `mvcc.Snapshot{StartTS, TxID, CID}`. | `graph/mvcc/recordvis.go` |

## 2. Guarantees

| Transaction kind | Entry point | Isolation |
|---|---|---|
| Explicit | `paged.Graph.Begin`; Cypher `BeginTx` (`cypher/paged_write.go` `beginPagedTx`) | Snapshot isolation for the whole transaction; write-write conflicts refused, first updater wins. |
| Bounded (autocommit) | `paged.Graph.Update`/`UpdateTS`; Cypher autocommit (`cypher/paged_write.go` `runPagedAttempts`) | Snapshot isolation per attempt; a refused attempt is rolled back and re-run on a new snapshot within `mvcc.DefaultWaitBudget`. |
| Bounded, per operation | `store/txn/pagedcommit` (`paged.Tx.AdvanceSnapshot`, decision D574) | Statement-level snapshot (READ COMMITTED): the snapshot advances between operations; write-write conflicts are checked against the advanced snapshot. |

All kinds share these properties, proved below:

- **Atomic visibility.** A reader sees all of a committed transaction's
  writes or none of them (§4).
- **No dirty reads.** A reader never sees an uncommitted or rolled-back
  version, except its own transaction's earlier writes (§4, §6).
- **No lost updates.** A transaction never overwrites a version it could
  not have read (§7).
- **Durable before visible.** No reader sees a commit whose COMMIT record is
  not durable (§11).
- **Write skew is not prevented.** Read sets are not tracked, except by
  UNIQUE checks, which read the present state (§10).

## 3. The commit-status table

`mvcc.CommitStatus` (`graph/mvcc/commitstatus.go`) maps a txid stamp to the
state of its transaction. Pages are pointer-free, so the table replaces the
shared per-version commit pointer of the retired engine. `mvcc.CommitInfo`
survives only as the stream's commit record that `Clock.AllocateFor`
registers; it is not stored in versions.

- **Structure.** One ring of `CommitRingSlots` (256) entries per undo
  stream. A transaction holds one stream exclusively from its first change
  (`CommitStatus.Begin`, which mints the txid and stores ACTIVE before the
  first stamp reaches a page) until its commit is published or its rollback
  ends. Its entry is `ring[stream][seq mod 256]`. Purge removes the entry,
  which it finds through the transaction's TXHDR, or the note that the
  transaction left in memory (`store/undo/note.go`); a transaction whose first
  change fails before the TXHDR exists has stamped nothing and removes its own
  entry when it ends (rmp #3973). A write that changes nothing takes no stream:
  it rules on the newest version with the transaction's snapshot, as every
  write does, and then finds that nothing is to be written (`Tx.prepareWrite`,
  rmp #4223).
- **Entry.** Two atomic words: a tag (the txid without flag bits; 0 = free)
  and a state word (kind ACTIVE, ABORTING, ABORTED(freeTS) or
  COMMITTED(ts); ACTIVE may carry the `stCommitting` bit).
- **Lock-free read.** `CommitStatus.Resolve` loads tag, state, tag, and
  accepts the state only when both tag loads equal the key. Txids are never
  reused, so a matching tag cannot name another transaction.
- **Resolution rule.** A stamp whose entry is absent and whose sequence was
  minted resolves `StatusAbsent` with `FrozenTS`: committed and visible to
  every snapshot. A sequence never minted resolves `StatusInvalid`, which the
  caller reports as corruption (`ErrInvalidStamp`).
- **Mapping.** `CommitStatus.StampTS` maps a stamp into the timestamp space
  of `mvcc.Visible` and `mvcc.Conflicts`:

| Stamp state | Mapped value | Visible to snapshot `s` |
|---|---|---|
| commit ts or `FrozenTS` | itself | iff `ts ≤ s.StartTS` |
| reader's own txid | the reader's txid | iff `cid < s.CID` (§6) |
| COMMITTED(ts) | ts | iff `ts ≤ s.StartTS` |
| absent | `FrozenTS` | always |
| ACTIVE, ABORTING | the stamp (a txid) | never |
| ABORTED | `AbortedTS` | never |

## 4. Commit-status publication — atomic visibility

**Commit sequence** (`graph/lpg/paged/tx.go` `Tx.CommitTS`,
`Tx.publishCommit`; format §15.4):

1. `CommitStatus.MarkCommitting` sets the committing bit; the state stays
   ACTIVE.
2. `count.Counts.Prepare`,
   `CommitStatus.AwaitCommitSlot` (advisory back-pressure).
3. `Clock.AllocateFor(t.info, false)` allocates commit ts `c` and registers
   the stream's `CommitInfo` as its owner. `ready` is false, so no helper ever
   publishes a paged commit (`Clock.advance` helps only ready records).
4. `undo.Tx.LogCommit` appends the COMMIT record; `wal.Writer.SyncMember`
   waits until it is durable. When the fsync covers several commits, the leader of the round
   does steps 5 and 6 for all of them, in the order of their timestamps, before it wakes
   their owners (`commitMember.PublishGroup`, [design](design-group-publication.md), rmp #4250).
5. `CommitStatus.Commit(txid, c)`: stamps `CommitInfo` (CAS from the txid),
   then stores COMMITTED(c) in the entry with one atomic store.
6. `count.Store.Apply`, then `Clock.PublishCommit(info, c)`, or `Clock.PublishGroup` for a round.
7. `CommitStatus.Release`, `WaitTable.Leave` (wakes waiters), purge notified.

**Lemma 4.1 — the frontier passes `c` only after step 5.** The frontier
passes `c` only in `Clock.finishCommitTS` (own publication, step
6), in `Clock.PublishGroup` over a run of timestamps that all belong to the group, or in
`Clock.advance` over a record that is `finished` (set only by one of the two) or ready (never,
step 3). All follow step 5 of `c` in the program order of the goroutine that publishes it: the
owner, or the leader of its round while the owner sleeps. Go atomics are sequentially consistent, so a reader
whose `Clock.ReadTS` returns `≥ c` observes COMMITTED(c) or a later state.

**Lemma 4.2 — a reader's snapshot is registered before it is read.**
`paged.Graph.pin` and `Tx.start` call `Horizon.EnterHolding` (slot holds
everything back), then `Clock.ReadTS`, then `Horizon.Publish`. A purge pass
samples the frontier before `Horizon.Oldest`, and `Oldest` returns at most
that sample, so it never exceeds the start ts of a reader that registers
during the scan (`horizon.go` `Oldest`, "the fallback is a ceiling"). The same
holds for a reader that takes an idle slot again while the scan passes over it:
its compare-and-swap comes after the scan's load, and its `ReadTS` after that
(`horizon_idle.go`).

**Theorem 4.3 — atomic visibility.** Let T commit at `c` and let a reader
hold snapshot `s` (not T). Every stamp of T resolves, over time, through
ACTIVE → COMMITTED(c) → absent (`Forget`, §9). For each resolution:

- `s.StartTS ≥ c`: by Lemma 4.1 the reader loaded the frontier after step 5,
  so it observes COMMITTED(c) (`c ≤ s.StartTS`, visible) or absent (visible).
- `s.StartTS < c`: ACTIVE maps to a txid (invisible); COMMITTED(c) is
  invisible (`c > s.StartTS`); absent is impossible while the reader is
  registered and not revoked, because `Forget` requires `c ≤ horizon ≤
  s.StartTS` (§9).

Every stamp of T therefore resolves the same way for `s`: all of T or none
of it. The stamp-to-`CommitInfo` path in `Resolve` (an ACTIVE entry whose
stream record is already stamped) returns COMMITTED(c) with the same `c`, so
it does not change the case analysis.

**Corollary 4.4 — snapshots are prefixes of the commit order.** The
frontier is contiguous (`Clock.finishCommitTS`, `commitlog.go`): `ReadTS =
f` implies every commit ts `≤ f` has finished, so a snapshot never includes
a commit while excluding an earlier one.

**Abandoned timestamps.** A commit that fails after step 3
(`Tx.abandonUndurable`, the `LogCommit` error path) calls
`Clock.AbandonCommit`: the frontier passes `c` while T's entry stays ACTIVE,
so no reader sees T. A rollback calls `Clock.Tick` after it ends
(`undo.RollbackPool.end`), so the frontier also moves when no commit occurs.

**An acknowledged commit is in every later snapshot** [rmp #4148]. Let `c` be acknowledged to
anybody, and a snapshot `s` be asked for afterwards, by the same caller or another one, through any
way. Then `s.StartTS ≥ c`: snapshot isolation is strict, it respects real time.

* Every commit goes through `Tx.CommitTS` (explicit transactions, and `lpg` write transactions) or
  `Graph.UpdateTS` (automatic writes, the batches of `CALL { … } IN TRANSACTIONS`, `pagedcommit`,
  schema changes and index builds, D577). Both return only after `Clock.AwaitVisible(c)`, also with an
  error or a panic that follows the commit. The frontier never moves back, so every snapshot taken
  later begins at or above `c`. A reader never waits.
* The committer has ended its transaction before it waits and holds no snapshot, admission slot,
  claim, undo stream or latch. The context does not end the wait: its error would say that a
  committed transaction failed (rmp #4002).

**The wait ends.** It is for the commits with a lower timestamp, a finite number, each between the
allocation of its timestamp and its end. In that stretch a commit runs no code of a caller, and waits
for no snapshot, no other transaction and no lock that a reader holds: it logs one record, waits for
the fsync of its group, publishes. Every way out ends the timestamp: `Clock.PublishCommit` on success,
also when a schema change behind it fails; `Clock.AbandonCommit` when the record cannot be logged, when
the fsync fails or the log is closed, when the publication fails, and in `Tx.settlePanickedCommit`.

## 5. Reading a record — undo-chain reads

`record.Visibility.Resolve` (`store/record/visibility.go`) returns the
version of one record visible to `s`:

1. Map the head stamp with `StampTS`; if `s.SeesTS(ts, cid)`, return the
   head.
2. If the head has `FlagInserted`, the record does not exist at `s`.
3. Otherwise read the UPDATE undo record named by the undo pointer with
   `undo.Store.Read`, checking its kind, target, owner txid (for a txid
   stamp) or the commit-ts index owner (`CommitStatus.TxIDOf`, for a
   rewritten stamp) and cid; continue at step 1 with its `PrevHeader`.

A visible version with `FlagDeleted` means the record does not exist at `s`.
Node labels, properties and the inline adjacency of both directions are one
version of the node record (D8b); a dense adjacency entry and a relationship
record are versions of their own.

**Consistency of each step.** A writer, under the page's exclusive latch,
re-checks that the slot is unchanged, prepares the UPDATE undo record with
the before-image, then writes the new header and body
(`record.NodeStore.Write`, `NodeStore.writeLatched`; `RelStore.Write`).
Readers copy a page region in an optimistic section validated by the frame
version, falling back to the shared latch (`undo.Store.copyWords`,
`record.NodeStore.Read`). A reader therefore sees either the old head, or the
new head whose undo record already exists.

**Termination.** Writers overwrite only versions visible to them (§7), so
along a chain `(mapped ts, cid)` strictly descends, and versions of one
statement are ordered by undo position (`chainOrder`, `undoOrder`). A
violation returns `record.ErrCorrupt`; there is no step cap and no loop.

**Liveness of the pointers followed.** Step 3 is reached only for a version
invisible to `s`: its writer is in flight or committed at `c > s.StartTS ≥
horizon`. Purge frees a transaction's undo only after its commit ts is at or
below the horizon, or, for a rollback, after every registered reader began
after it ended (§9). The undo record a registered, non-revoked reader
follows is therefore live. A revoked reader's pointer may name a freed or
reused page (§9); its failed chain walk returns `mvcc.ErrSnapshotTooOld`
and leaves the undo store healthy (task 3560).

## 6. cid stability — statement-level own writes

- Every write stamps the transaction's current cid (`Tx.setCID`,
  `Tx.getRelChange`; `record.NodeWrite.CID`).
- `Tx.NextStatement` increments the cid; nothing decrements it.
- A statement's reads use `Tx.statementSnapshot`
  (`{StartTS, TxID, CID: current cid}`) through `ReadView.PagedSnapshot`; an
  own version is visible iff its cid is below the snapshot's CID
  (`mvcc.Snapshot.SeesTS`).
- The Cypher statement source advances the cid before it hands out a
  snapshot when the statement has written since the previous one
  (`cypher/paged_mutator.go` `pagedStmtSource.PagedSnapshot`), and each
  explicit-transaction statement starts with `NextStatement`
  (`cypher/paged_write.go` `execPaged`).

**Lemma 6.1.** A cursor that captured CID `k` sees every own write made
before the capture and none made after it. Writes before the capture carry
a cid `< k`: either the cid was already advanced past them, or
`PagedSnapshot` advanced it because they made the statement dirty. Writes
after the capture carry a cid `≥ k`, since the cid only grows. The captured
`Snapshot` is a value and does not change. An own version invisible to the
cursor is resolved through its undo chain to the version the cursor may see
(§5), which is the before-image the transaction wrote first (deletes are
stamps until purge, so a deleted-after-capture record stays readable).
`Tx.Snapshot` uses `AllOwnWrites` and sees every own write.

**Bound.** `Tx.NextStatement` performs no overflow check on the `uint32`
cid; a wrap needs 2³² cid advances, each after a write, in one transaction.

## 7. Write claims and conflict rules

### 7.1 First updater wins

A write over a record is ruled by `mvcc.Claimant.Check` (`graph/mvcc/claim.go`)
inside the record plan (`record.Claims.Node`, `Claims.Rel`,
`store/record/claims.go`): it maps the head stamp with `StampTS` and refuses
when `mvcc.Conflicts(ts, startTS, txID)`, the exact negation of
`mvcc.Visible`. The store then latches the page and re-checks that the slot
is unchanged since the copy the plan ruled on (`NodeStore.writeLatched`,
`errRetry` otherwise), so the ruled-on version is the one overwritten.

**Theorem 7.1 — no lost update.** Let T and U both write record r and both
commit. The second writer, say U, overwrites a head that is T's version. If
T was in flight, U's check saw a txid (ACTIVE) and refused. If T was
committed, U was admitted only if `c_T ≤ U.startTS`, so U read T's version
before overwriting it. Hence U never overwrites a version it could not read.
An aborted head maps to `AbortedTS` and conflicts as well.

### 7.2 Unit of conflict

A node record carries labels, properties, existence and the sparse inline
adjacency of both directions in one header, so the node is the unit of
conflict, and an edge A→B with both adjacencies inline claims both nodes
(decision D19). A dense adjacency entry has its own stamp; a dense insert
does not claim the node header, so a node delete also rules on its dense
entries (`Claims.CheckDenseDelete`). A relationship record is claimed by its
writer before its adjacency entries (`record.RelWriter`).

The relationships of one type at one node move from the node record to the
dense tree once in their life, when they pass the limit of the inline block
(storage format §8.6). The move is a write of the node record, so it conflicts
like any other. A transaction that began before the move committed and writes a
relationship of that type at that node is refused with the serialization
conflict (`DenseStore.denseHere`, `store/record/denseadj.go`; rmp #4033): the
entry would go to the tree, while its reads take the form of the adjacency from
the node version of its snapshot, which is inline. An autocommit statement runs
again. The write is refused in the same way when the node was deleted after the
snapshot and created again under its key: it keeps its id and its dense types,
and the relationship would belong to the new node. The check walks the node's
versions from the newest to the one the snapshot sees, and after the insert it
looks at those written meanwhile (`DenseStore.recheckNode`). When the type is
dense at the snapshot and the node was not deleted, writers of different
relationships of the node never conflict, whatever else changed the node.

### 7.3 Doom

The first refusal is stored by CAS (`Claimant.Doom`); every later write of
the transaction is refused with that same conflict (`Claimant.Check`,
`Tx.checkUsable`), and `Tx.CommitTS` rolls a doomed transaction back. The
error is `*mvcc.Conflict` wrapping `mvcc.ErrSerializationConflict`.

### 7.4 Counters add no conflict

A transaction changes the counters of the store (storage format §12.7) by deltas, which
commute. Each delta follows from the record that the transaction writes: the labels of a
node before and after, and the type of a relationship. No delta follows from a record that
the transaction only read, so no commit is refused because of a counter (rmp #4247). In
particular these pairs of transactions both commit:

- one changes the labels of one end of a relationship, the other those of the other end;
- one changes the labels of a node, the other creates or deletes a relationship whose entry
  at that node is dense, because a dense entry does not claim the node (§7.2).

A new relationship and a delete of one of its ends never both commit. That follows from
the claims: an inline entry claims the node; after a dense entry is written the writer reads the
node again (`DenseStore.recheckNode`), and after the delete stamp is written the delete rules on
the dense entries (`Claims.CheckDenseDelete`), so one of the two sees the other.

### 7.5 Waiting, retry and fairness

- **Who may wait.** `CommitStatus.MayWait(head)` is true for an implicit or
  bounded transaction, `AbortedTS`, or a transaction whose rollback runs
  (ABORTING). An explicit transaction in flight may run client code, so a
  writer it blocks is refused at once.
- **Bounded writers** (`Graph.UpdateTS`): a refused attempt ends holding
  nothing; it waits on the blocker (`WaitTable.Wait`, FIFO hand-off), or
  re-runs at once when the blocking version committed after its snapshot
  (`Graph.ended`). A writer woken by a hand-off, or refused by a committed
  version, keeps its place and its queue (`WaitTable.WaitAhead`, `Take`,
  tasks 3550/3553). Fresh writers defer to such a writer for an adaptive
  limit between `MinBargeDefer` and `MaxBargeDefer`
  (`WaitTable.YieldToHandoffs`, `DeferLimit`). After `DefaultWaitBudget`
  (1 s) the refusal is returned wrapped in `mvcc.ErrWaitBudgetExceeded`
  (which also matches `ErrSerializationConflict`).
- **No deadlock.** A writer waits only after its attempt ended, holding no
  claim, latch or lock; the transaction it waits for is bounded or rolling
  back and never waits for a waiter (`graph/mvcc/txwait.go` file comment).
  The one wait inside an attempt, the UNIQUE wait of §10, has explicit cycle
  detection.
- **Admission.** Write transactions are bounded by `paged.Graph.admit`
  (`admission.go`); an explicit transaction takes its slot at its first write
  (`Tx.prepareWrite`, decision D618). A writer waits FIFO for as long as slots
  are given back, then gets `ErrNoWriteSlot`. Stream acquisition
  (`CommitStatus.Begin`) waits FIFO for as long as purge frees entries, then
  returns `ErrNoUndoStream`.

### 7.6 Statement-level snapshot (D574)

`Tx.AdvanceSnapshot` is allowed only for a bounded transaction. It moves
`startTS` and `Claimant.Advance` to the current frontier; granted claims
stay, and the horizon slot keeps the original start, which is older and
therefore still protects every version the new snapshot needs (§9).
`store/txn/pagedcommit` calls it between operations, so each operation's
reads and its write checks use the same snapshot.

## 8. Abort

`Tx.rollback` → `undo.RollbackPool.Rollback` (`store/undo/rollback.go`,
format §15.5):

1. `CommitStatus.MarkAborting`: ACTIVE → ABORTING. Stamps stay in flight:
   invisible, and conflicting writers wait (`MayWait`).
2. Walk the transaction's undo backwards; each record's target is restored
   (`PrevHeader` and before-image, or the slot cleared for an insert) as one
   CLR.
3. Append END; `CommitStatus.Abort(txid, ReadTS())`: ABORTING →
   ABORTED(freeTS), stream released; `Clock.Tick`.

No step makes an aborted write visible: ACTIVE, ABORTING and ABORTED all map
to invisible values (§3). After step 2 no page carries the txid as a head
stamp, and no other transaction's undo record carries it in a
`PrevHeader`, because no writer overwrites an in-flight or aborted head
(§7.1). A rollback interrupted by its context finishes on the bounded pool;
a rollback interrupted by `Close` resumes as a recovery loser (§11.5).

### 8.1 A write that fails half-way

A write of a transaction logs several changes: a relationship logs its record,
the adjacency entries of both endpoints and its index entries. When it fails, or
panics, after the first of them, the transaction holds a part of a write, and
that part must not commit (rmp #3968).

- Every exported write of `paged.Tx` ends in `Tx.endWrite`, which compares the
  number of changes the transaction logged (`undo.Tx.Writes`) with the number at
  the end of the last complete write. An error after a new change is kept.
- Later writes are refused with `paged.ErrWriteFailed`, which wraps the first
  error. `Tx.CommitTS` rolls the transaction back and returns it, whether or not
  the caller handled the error of the write. It refuses in the same way when a
  change was logged by a write that never ended.
- A write refused before it logged anything (a missing node, a node that keeps
  relationships, an ended context) leaves the transaction usable.
- A refused UNIQUE value ends the transaction: the record that holds the value
  is written before its index entry.
- A transaction doomed by a conflict (§7.3) returns the conflict instead.
- A write of `lpg.WriteView` can be several writes of `paged.Tx`: `SetNodeLabel`
  creates the node and labels it, `SetEdgeProperty` writes every relationship of a
  pair. Each of them ends whole, so `Tx.endWrite` sees no part. `lpg.Graph.bwTx`
  compares `Writes` around the whole (rmp #4102): after an error, or a panic, that
  follows a change, every later write is refused, and the end rolls back, with
  `paged.ErrWriteFailed` wrapping the error of that write. Names, values and the schema validator are
  checked before the first of the writes, so a refusal by them changes nothing.
- A statement of Cypher is many writes. One that fails in an explicit transaction
  poisons it: `ExplicitTx.Commit` rolls back and returns `cypher.ErrTxPoisoned`.
- `store/txn/pagedcommit` and the importers of `graph/io` roll the whole storage
  transaction back at the first error.

## 9. Purge safety

`undo.Purger.pass` (`store/undo/purge.go`, format §15.6) samples
`frontier := Clock.ReadTS()` and then `horizon := Horizon.Oldest(frontier)`.

- **Committed T.** Purged when `T.commitTS ≤ horizon`, in each stream's
  commit order. `Purger.purgeHead` walks T's records (data-side work through
  the `RecordPurger`, guarded by `record.VersionGuard`), then
  `CommitStatus.Forget(T)`, then frees T's undo pages (`Purger.freeChunk`). A T
  without `HAS_PURGE_WORK` has no records to walk; the heads of the streams are
  then moved for a whole run of such transactions (`Purger.logHeads`).
- **Rolled-back T.** Freed when `mvcc.AbortedEntryReclaimable`: every
  registered reader started after `freeTS`, or none is registered.

**Theorem 9.1 — purge never removes a version a registered, non-revoked
reader needs.** A reader with snapshot `s` needs T's before-images only
when T's versions are invisible to it, that is `c_T > s.StartTS`. Purge
requires `c_T ≤ horizon ≤ s.StartTS` (Lemma 4.2). For a rollback, a reader
that began after `freeTS` began after END, when no page holds T's stamp
(§8).

**Theorem 9.2 — forgetting preserves every answer.** After `Forget(T)`,
T's stamps resolve absent = `FrozenTS`, visible to every snapshot. This
equals the previous answer for every registered reader, since all have
`StartTS ≥ c_T`. For a rolled-back T no stamp remains (§8). After a
restart no snapshot survives, and every loser is registered ABORTING before
`Open` returns (§11.5), so previous-incarnation stamps resolve exactly.

**Stamp hints.** `record.HintStamp` rewrites a txid stamp that resolves
COMMITTED(ts) to `ts`, or one that resolves absent to `FrozenTS`, by an
8-byte CAS. Both forms map to the same value for every snapshot, so the hint
is not WAL-logged. The only caller is purge (`store/record/recpurge.go`),
under the page's exclusive latch.

**Order of Forget and free.** `Forget` precedes the page free in
`purgeHead`, so a stamp whose undo page is freed already resolves absent,
and a reader stops at that version (§5 step 1) without dereferencing the
pointer.

**Purge does not repeat over an open.** The walk of T follows links through
the undo of later transactions, whose pages are freed after T is purged. That
a T with purge work is purged is therefore durable before purge takes the next
transaction (one without has no walk, and may be purged again): the
`PURGE ADVANCE` record moves the stream's head past T, or, when T ends at the
end of a full page and the head cannot move, clears `HAS_PURGE_WORK` in T's
TXHDR (`Purger.logPurged`, format §15.6). A T that an older build purged
without that record is recognised by the first link that leads to no live undo
record (`Store.ReadLive`).

**Revocable readers** (`graph/mvcc/horizon_revoke.go`,
`store/undo/retention.go`). When live undo exceeds the retention budget,
purge revokes the oldest revocable reader (`Horizon.RevokeOldest`);
`Horizon.Oldest` then skips its slot. The choice is made at the end of a pass
that purged all that its `horizon` allows, and only a reader with
`StartTS ≤ horizon` is chosen: every version left was committed after that
reader began, or belongs to a transaction that has not ended. A younger oldest reader (an older one left during the pass, or
`horizon` was 0 for a reader about to publish its start) waits for the next
pass, which reads the horizon again (rmp #4122). Theorem 9.1 no longer covers that
reader: it may observe newer versions (absent stamps resolve visible). Its
results are discarded by its next revocation check
(`ReadView.checkRevoked`, which runs before each read operation and after an
iteration ends), which returns `mvcc.ErrSnapshotTooOld`.

Inside one chain step, purge may forget a writer and free and reuse its undo
page between the revoked reader's `StampTS` and its `undo.Store.Read`. The
pinned snapshot carries the reader's horizon slot (`paged.Graph.pin`,
`mvcc.Snapshot.WithSlot`). When a check of `undo.Store.Read` fails and
`Horizon.SnapshotRevoked` reports the reader revoked, `Store.failRead`
returns `mvcc.ErrSnapshotTooOld` without `Store.fail`; `Visibility.Resolve`
returns the same error for any other failed step of a revoked reader. This
is exact: `RevokeOldest` sets the mark before `Horizon.Oldest` can skip the
slot, so a reader that copied reused bytes observes the mark. A failed check
of a reader that is not revoked still fail-stops the store (task 3560).

## 10. Concurrent MERGE and UNIQUE

**UNIQUE insert** (`store/index/unique.go` `Constraints.InsertUnique`,
reached through `paged.Tx.InsertUnique` after the entity's record write):

1. Take the undo reservation and WAL credits, holding no latch.
2. Take the value stripe of the value's folded encoding (equal values,
   including Int64/Float64 twins and one instant with several offsets, share
   a stripe).
3. Resolve every candidate entry at the present state, as the snapshot
   `{StartTS: TxIDBase−1, TxID, AllOwnWrites}` (`Constraints.resolve`,
   `classify`): an own or committed holder is a violation
   (`*index.ConstraintError`, `ReasonDuplicate`); another transaction's
   in-flight or rolling-back version that holds the value, or replaces a
   committed version that holds it, is a blocker.
4. Insert with `btree.Tree.InsertUnique` under the entity stripe; the leaf
   check admits only the entries resolved in step 3, and any other entry
   restarts at step 2 (`btree.ErrUniqueWait`).

Because step 3 reads the present state, not the snapshot, two transactions
can never both commit one value: write skew on a UNIQUE value is excluded.
A transaction can see two holders of a UNIQUE value until it ends, when another
transaction deleted the first holder after its snapshot and it then wrote the
value itself; the committed state is right.

**Committing holder (D651).** A blocker whose entry is ACTIVE with the
committing bit (`CommitStatus.Committing`) runs no client code. The
inserter releases the stripe and waits with `Claimant.AwaitCommitting`, then
resolves again: a committed holder is a violation, a rolled-back one frees
the value. The waiter publishes a waits-for edge on its stream
(`CommitStatus.setWaitsFor`); `CommitStatus.waitCycle` refuses a wait that
would close a cycle of committing transactions (the last to publish sees the
cycle). A refused, cyclic or timed-out wait (`DefaultWaitBudget`) dooms the
inserter with a `*mvcc.Conflict`. `Tx.CommitTS` marks the transaction as
committing and then checks the constraints (`graph/lpg/paged/commitcheck.go`):
it inserts UNIQUE entries for constraints created after the transaction began
and runs `Constraints.CheckEntity` for NOT NULL and property types on every node
and relationship the transaction wrote. Every write path ends in `Tx.CommitTS`:
Cypher, `lpg.Graph`, `store/txn`, `paged.Graph` and the importers. A constraint
that comes into force after the check is not missed: its `CREATE` waits for the
transaction to end and then checks what is stored.

**Any other blocker.** The inserter is doomed; a bounded writer waits it out
(§7.5) and re-runs.

**MERGE contract.**

- **With a UNIQUE constraint, concurrent autocommit MERGE converges on one
  node and every caller succeeds.** A loser whose violation names a holder
  invisible to its snapshot is marked (`cypher/exec/merge_unique_race.go`);
  `cypher/merge_unique_retry.go` `Engine.runInTxMergeRaceRetry` re-runs the
  rolled-back statement after `Clock.AwaitVisible(Clock.Allocated())`, so the
  re-run's snapshot includes the holder and the MERGE matches it (at most
  `mergeRaceMaxAttempts` attempts). A statement of an explicit transaction is
  not re-run: its snapshot is the transaction's, and the violation is
  returned.
- **Without a constraint, concurrent MERGE may create duplicates.** Two
  snapshots that both predate each other's commit both find no match and
  create two distinct records; no record is written by both, so no conflict
  arises. Pinned by `cypher/merge_race_test.go`.

## 11. Durability and the fsync policy

### 11.1 Commit acknowledgement

`Tx.CommitTS` returns success only after `wal.Writer.SyncMember` covers the
COMMIT record's LSN (step 4 of §4), and the commit is published only after that (step 5).
Hence: durable before acknowledged, and durable before visible.

### 11.2 Group commit and the fsync primitive

- `SyncGroup` and `SyncMember` on the paged log (`store/wal/insert_v5.go` `pagedLog.syncTo`,
  `leadLocked`, `endRound`): the first caller to take `writeMu` writes every completed
  frame and syncs; others park and return once the durable position covers
  their target. Durability is tested before the sticky error, so a later
  failed round never fails a caller already durable.
- The sync is `dataSync`: `unix.Fdatasync` on Linux
  (`store/wal/data_sync_linux.go`); `os.File.Sync` elsewhere
  (`data_sync_other.go`), which on macOS issues `fcntl(F_FULLFSYNC)` and
  falls back to `fsync` on `ENOTSUP` (Go `internal/poll/fd_fsync_darwin.go`,
  go1.27.5).
- WAL segment creation and removal fsync the parent directory
  (`store/wal/writer.go` `dirFsync`, `parentDirFsync`).

### 11.3 fsync failure: fail-all, then fail-stop

- `pagedLog.poison` truncates the active segment to the durable position,
  syncs, and records a sticky error wrapping `wal.ErrDurabilityFailed`.
  Every pending and later `SyncGroup` fails; the writer is never retried.
- `Tx.CommitTS` on a `SyncGroup` error calls `Tx.abandonUndurable` (the
  timestamp is finished unpublished, the entry stays ACTIVE, so the commit is
  invisible) and `Graph.failStop`: the store refuses every later operation
  with `pagefile.ErrStoreUnavailable`. Whether the commit survives is decided
  by recovery at the next open.
- `Graph.stopIfFatal` fail-stops the store on `wal.ErrDurabilityFailed`,
  `pagefile.ErrStoreUnavailable` or `undo.ErrFailed` raised by any write
  operation (decision D606) and by the schema statements `Graph.CreateIndex`,
  `Graph.PopulateIndex` and `Graph.CreateConstraint`, whose token creation and
  index bulk build run outside a transaction operation (rmp #3743).
- A page write-back that fails outside any transaction (eviction, checkpoint)
  fail-stops the pager; `Graph.usable` reads `Pager.Err` and records it as the
  graph's fail-stop cause, so `Begin`, `Update`, reads and `Tx.Commit` are
  refused with `pagefile.ErrStoreUnavailable` (rmp #3742).
- Bolt maps the class to a DatabaseError, which drivers do not retry
  (`bolt/server` `TestFailureCode_DurabilityFailureIsNotRetriedByTheRealDriver`).

### 11.4 WAL before data, and limits

- `pagecache.Pager.WriteBack` calls `WALGate.EnsureDurable(page LSN)` before
  `WriteAt`, with the LSN of the replaced content for a page that a cancelled
  allocation zeroed (rmp #3950); a failure fail-stops the pager (`store/pagecache/pager.go`).
  Uncommitted pages may be written back (steal, D1a); their undo is
  WAL-logged, so recovery can undo them.
- A transaction that changes more than 524 288 distinct counters is refused
  before anything of its commit is logged: `paged.ErrTxTooLarge`, rollback, store
  usable (D654, rmp #4060). A COMMIT record above half of the WAL buffer is
  written whole by its committer; without disk space for it, it is refused with
  `store.ErrDiskFull`, rollback, store usable.

### 11.5 Panics and recovery

- **Panic inside `CommitTS` (D653).** `Tx.settlePanickedCommit` settles by
  stage: before the timestamp, rollback; while the record's durability is
  unknown, abandon and fail-stop; once durable (`lsn ≤ DurablePos`), publish
  exactly as on success; during publication, fail-stop. The panic is then
  re-raised. No stage leaves a timestamp unfinished.
- **Recovery** (`store/recovery/paged.go`, format §15.7): redo from the
  checkpoint; `CommitStatus.RestoreFloor` raises the clock to the maximum
  durable commit ts and each stream's sequence above its high-water (txids
  are never reused); `CommitStatus.RegisterLoser` enters every surviving
  active transaction as ABORTING before `Open` returns, and the rollback pool
  undoes it in the background. Stamps of committed transactions of the
  previous incarnation have no entry and resolve absent: committed, visible.

## 12. Defect found by this proof (fixed)

**A revoked reader could fail-stop the undo store inside one chain step**
(rmp 3493 FINDING 5987). Purge may free and reuse a writer's undo page
between a revoked reader's `StampTS` and its `undo.Store.Read`, and the
stale pointer was failed as corruption. Fixed by task 3560: the read path
returns `mvcc.ErrSnapshotTooOld` for a revoked reader and the store stays
healthy (§5, §9). Regression tests: `store/record`
`TestResolveRevokedReaderUndoReused` and
`TestResolveCorruptPointerNotRevokedFailsStop`.

## 13. Tests that pin these properties

| Property | Tests |
|---|---|
| Resolution rule, mapping, publication order, restart floor and losers | `graph/mvcc/commitstatus_test.go`: `TestCommitStatus_ResolutionRule`, `TestStampTS_VisibilityAndConflictTable`, `TestCommitStatus_PublicationOrder`, `TestCommitStatus_RestartFloorAndLosers` |
| First updater wins, doom | `TestClaimant_FirstUpdaterWinsAndDoom`, `TestClaimant_ConcurrentDoomKeepsTheFirst`, `TestCommitStatus_MayWait` |
| Committing wait (D651) | `graph/mvcc/committing_test.go`; `store/index/unique_committing_test.go`: `TestUniqueWaitsForCommittingHolder`, `TestUniqueCommittingHolderRollsBack`, `TestUniqueCommittersCrossedValuesNoDeadlock` |
| Concurrent MERGE | `cypher/merge_race_test.go`: `TestMerge_ConcurrentSameKey_Unique`, `TestMerge_ConcurrentSameKey_NoConstraint`, `TestMerge_SerialSameKey` |
| Writer place and wait budget (3550/3553) | `graph/lpg/paged/handoff_place_test.go`: `TestWokenWriterKeepsItsPlace`, `TestRefusedWriterKeepsItsPlace`, `TestImplicitWriteWaitBudgetExceeded` |
| Visible on return (D577) | `graph/lpg/paged/visible_d577_test.go` `TestD577SequentialUpdatesSeeEachOther` |
| A write that fails half-way (§8.1) | `graph/lpg/paged/partial_write_3968_test.go`: `TestInterruptedWriteNeverCommitsAPart`, `TestPartialWriteRefusedOnEveryWayToCommit`, `TestPanicInAWriteNeverCommitsAPart`, `TestIgnoredUniqueViolationNeverCommits`, `TestWriteRefusedWholeLeavesTheTransactionUsable`; `graph/lpg/half_write_4102_test.go`: `TestInterruptedWriteIsWholeOrNothing_4102`, `TestRefusedWriteChangesNothing_4102`; `cypher/half_statement_4102_test.go`; `store/txn/pagedcommit`: `TestCommitOps_CancelAtEveryPointIsAllOrNothing` |
| Panic settlement (D653) | `graph/lpg/paged/commit_panic_d653_test.go`: `TestCommitPanicAfterDurablePublishesTheCommit`, `TestCommitPanicBeforeTimestampRollsBack` |
| Revocation | `store/undo/retention_engine_test.go` `TestRetention_ErrSnapshotTooOldAboveBudget` |
| Group commit fail-all | `store/wal/syncgroup_test.go` `TestSyncGroup_FailAll` |

## 14. References

- Berenson et al., *A Critique of ANSI SQL Isolation Levels*, SIGMOD 1995.
- Fekete et al., *Making Snapshot Isolation Serializable*, ACM TODS 30(2),
  2005.
- Mohan et al., *ARIES*, ACM TODS 17(1), 1992 (CLRs, loser undo).
- PostgreSQL REL_18_7: `heapam_visibility.c` (CommandId rule),
  `nbtinsert.c` `_bt_doinsert` (UNIQUE wait), `bufmgr.c` `FlushBuffer`
  (WAL before data), as cited in the files above.
- Memgraph `src/storage/v2/mvcc.hpp` (txid/commit-ts encoding,
  `PrepareForWrite`), as cited in `graph/mvcc/mvcc.go` and `claim.go`.
