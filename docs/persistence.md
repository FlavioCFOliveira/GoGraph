# Persistence

How GoGraph stores a graph durably, commits transactions, and recovers after a crash. The paged storage engine is the only storage engine. Related documents:

| Subject | Document |
|---|---|
| Byte layout of every page, record and WAL record | [`storage-format-v1.md`](storage-format-v1.md) |
| Page cache and memory budget | [`page-cache.md`](page-cache.md) |
| Isolation level and its proof | [`isolation-design.md`](isolation-design.md) |
| Metric names | [`metrics.md`](metrics.md) |
| Read-only analytic export (Tier 2) | [`tier2.md`](tier2.md) |

A store in the legacy snapshot + WAL format is converted offline by `cmd/gograph-migrate` (`internal/migrate`); `store.OpenCtx` refuses it (§3).

## 1. Packages

| Package | Responsibility |
|---|---|
| `store` | `Open` / `OpenCtx` / `OpenPagedCtx`: format gate, creation, assembly; `DB`: shutdown |
| `graph/lpg/paged` | Assembles the engine (`Assemble`), runs its goroutines, and is the store-backed graph (`*paged.Graph`, `paged.Tx`) |
| `store/pagefile` | Data files, page header, file header, meta page, space map, id allocation |
| `store/pagecache` | Off-heap page cache, latches, eviction, write-back, prefetch ([`page-cache.md`](page-cache.md)) |
| `store/record` | Node, relationship, dynamic-run, chain, token, schema, user-key and statistics stores |
| `store/btree` | The one B+tree kind behind every index.bin and dense.bin tree |
| `store/index` | Token index, property and relationship indexes, constraints |
| `store/undo` | Undo pages, per-stream history, rollback, purge, retention |
| `store/wal` | WAL v5 records, group commit, segments, control file |
| `store/checkpoint` | Fuzzy checkpointer and active-transaction table |
| `store/recovery` | Redo from the last checkpoint; queues unfinished transactions for rollback |
| `store/kernel` | Read cursors over the store, used by `graph/lpg`, Cypher, `search` and CSR projection |
| `store/txn`, `store/txn/pagedcommit` | `txn.Store`: buffered Begin / Commit / Rollback over the paged engine |
| `graph/mvcc` | Timestamps, commit-status table, horizon, write claims and waits |
| `graph/index/count` | Durable count store (format §12.7) |
| `store/bulk` | `bulk.Build`: creates a paged store from input streams; `bulk.Loader`: Tier 2 csrfile |
| `store/csrfile` | Tier 2 csrfile export ([`tier2.md`](tier2.md)) |
| `store/snapshot`, `internal/migrate` | Legacy format, read only by the migration |

## 2. Store directory

| Path | Content |
|---|---|
| `wal.control` | WAL control file, version 3; its durable rename commits the creation of the store |
| `wal.d/` | WAL segments (`wal.DefaultSegmentSize` = 16 MiB) |
| `wal.lock` | WAL lock; a second process opening the store gets `wal.ErrWALLocked` |
| `pages/nodes.bin`, `rels.bin`, `props.bin`, `dense.bin`, `index.bin`, `undo.bin` | Data files, 16 KiB pages (format §3.1) |

`pages.tmp/` and `.bulk-build/` exist only while a store is created (format §3.2).

## 3. Opening a store

`store.OpenCtx(ctx, dir, opts)` (`store.Open` without ctx) is `store.OpenPagedCtx` with no extra paged options. It returns a `*store.Opened`:

| Accessor | Returns |
|---|---|
| `Graph()` | `*lpg.Graph` over the store |
| `Store()` | `*txn.Store`, the buffered transactional surface |
| `Paged()` | `*paged.Graph`, the engine's own transactional graph |
| `WAL()` | the WAL writer; closed by the embedded `DB`, never directly |
| `PagedRecovery()` | the recovery outcome (`*recovery.PagedOutcome`) |
| `Close()` / `CloseCtx(ctx)` | the embedded `*store.DB`: the engine's shutdown (§8) |

The format gate runs first and writes nothing (format §3.3):

| Directory holds | Result |
|---|---|
| absent or empty | a new, empty store is created by `bulk.Build` with no input, then opened |
| `wal.control` v3 and `pages/` | the store is opened and recovered (§7) |
| `wal.control` v1/v2, or a single-file WAL without control file | `*store.LegacyFormatError` (wraps `store.ErrLegacyFormat`); its message names `cmd/gograph-migrate` |
| a creation that never committed: `.bulk-build/` or `pages.tmp/` without `wal.control` | `*store.UncommittedStoreError` (wraps `store.ErrUncommittedStore`); never repaired: remove the directory and create the store again |
| `wal.control` v3 without `pages/`, or `pages/` or `wal.d/` of a committed store without `wal.control` | error wrapping `store.ErrCorruption` that names what is missing; keep the directory and restore the missing part or the whole directory from a backup |
| a store that another process has open or is creating | error wrapping `wal.ErrWALLocked` |
| anything else | `bulk.ErrTargetNotEmpty` |

A WAL whose scan stops at a frame that fails its checksum, cannot be decoded, or at a damaged segment set is refused with `*store.UncleanPagedError` (wraps `store.ErrUncleanRecovery` and the scan error) before anything is written; a torn final frame is clean. The paged engine has no read-only open.

`OpenPagedCtx` must not run concurrently with another open of, or a build into, the same directory. `ctx` bounds creation, recovery and the schema load; the engine's goroutines live until Close.

### 3.1 Options

`store.Options` carries the codecs (`Codec` required; `WeightCodec` nil exactly for a weightless store, fixed at creation), `MaxTxnOps` (`txn.DefaultMaxTxnOps` = 16 000 000 ops; `txn.MaxTxnOpsUnlimited` = −1 disables the cap) and the engine options below. Each engine option maps to the `paged.Options` field of the same name; `OpenPagedCtx` refuses a field set to two different non-zero values in `store.Options` and `paged.Options`. Every value is validated before any file is created or opened (error wrapping `paged.ErrInvalidOptions`).

| Option | Zero selects | Bound |
|---|---|---|
| `PageCacheBytes` | sized to the store at open (§3.2); `paged.Options` alone: 64 MiB (`paged.DefaultPageCacheBytes`) | ≥ 64 pages, rounded down to whole pages |
| `MemoryBudgetBytes` | 0: track, never refuse | otherwise > `PageCacheBytes` + `WALBufferBytes` |
| `IOMode` (pointer) | `pagefile.DefaultIOMode`: `NoCache` on Darwin, `Buffered` elsewhere | `Buffered`, `NoCache`, `DirectIO` |
| `PageSize` | 16 384 | only 16 384 |
| `EvictionReserve`, `WriteBackWorkers`, `PrefetchWorkers`, `PrefetchQueueLen` | page-cache defaults ([`page-cache.md`](page-cache.md)) | page-cache maxima |
| `UndoSpaceLimit` | 8 GiB (`undo.DefaultUndoSpaceLimit`) | ≥ one page, ≥ `MaxTxUndoBytes` |
| `MaxTxUndoBytes` | min(2 GiB, `UndoSpaceLimit`/4) | ≤ `UndoSpaceLimit` |
| `UndoRetentionBytes` | `UndoSpaceLimit`; negative disables revocation | — |
| `PurgeMaxTxs` / `PurgeMaxRecords` | 256 / 16 384 per purge pass | not negative |
| `CheckpointWALBytes` | 256 MiB of WAL growth | not negative |
| `CheckpointInterval` | 5 min, once the WAL has grown | not negative |
| `CheckpointRateBytesPerSec` | 32 MiB/s for background checkpoints; negative: unbounded | — |
| `WALBufferBytes` | 16 MiB (`wal.DefaultBufferBytes`) | 4 MiB to 1 GiB |
| `WeightCopy` | copy a fixed weight of ≤ 8 bytes into adjacency entries (D18) | fixed at creation |
| `SyncLatency` | nil; a test instrument that delays every WAL fsync | — |

`paged.Options` adds `Streams` (undo streams, default 256, 1 to 4 096), which bounds the write transactions alive at once (§4.1).

### 3.2 Default page-cache size

When `PageCacheBytes` is 0 in both `store.Options` and the `paged.Options` of `OpenPagedCtx`, the open sizes the page cache to the store (task 3602), after the format gate and before the engine is assembled:

```
size = min(max(1.2 × data-file bytes, 64 MiB), ceiling), rounded down to whole pages, at least 64 pages
```

* **data-file bytes**: the total size of the six files under `pages/` (`nodes.bin` … `undo.bin`) at open; a store created by the same open counts its new, almost empty files.
* **ceiling** with `MemoryBudgetBytes` > 0: (`MemoryBudgetBytes` − `WALBufferBytes`) / 2, so the shared remainder keeps at least as much for query memory and RAM metadata as the cache takes.
* **ceiling** with `MemoryBudgetBytes` = 0: half of the host memory, the smaller of physical RAM (`sysinfo(2)` on Linux, `sysctl hw.memsize` on macOS) and the cgroup memory limit (v2 `/sys/fs/cgroup/memory.max`, else v1 `/sys/fs/cgroup/memory/memory.limit_in_bytes`; `max` and the v1 sentinel mean no limit) (`internal/memlimit.Host`). `GOMEMLIMIT` is not read: it bounds the Go heap, and the arena is off-heap.
* **fallback**: when neither physical RAM nor a cgroup limit can be read (platforms other than Linux and macOS without a cgroup file), the ceiling is 64 MiB, the former fixed default.
* a ceiling below 64 MiB wins over the 64 MiB floor. The options are validated again with the computed size, so a budget too small for 64 pages plus the WAL buffer is still refused.

The size is fixed for the life of the open: a store that grows keeps its cache until it is reopened. The arena is an anonymous mapping whose frames become resident only as pages are read into them, so an unused part of the cache costs no resident memory. `lpg.New` (§4) keeps the fixed 64 MiB default: its store always starts empty, where the policy also yields 64 MiB.

Measured on the 2025 Portal BASE store (2.31 GB of data pages, RAM drive, task 3585): the sum of 95 questions was 466.2 s with 64 MiB, 158.3 s with 512 MiB and 111.2 s with 2 GiB, with identical result digests. Sizing advice in Neo4j is the same shape: store plus native indexes plus about 20 % (`MemoryRecommendationsCommand`).

## 4. In-memory graphs

`lpg.New` / `lpg.NewCtx` run the same engine in its in-memory mode: a private temporary directory, the same files, no fsync, deleted by `Graph.Close`. `lpg.Config` sets `Weightless`, `PageCacheBytes` (0: 64 MiB, not store-sized), `MemoryBudgetBytes`, `PageSize` and `EvictionReserve`. A crash loses such a graph.

## 5. Write transactions

### 5.1 Entry points

| API | Transaction |
|---|---|
| `paged.Graph.Update(ctx, fn)` / `UpdateTS` | one bounded transaction; re-runs `fn` after a conflict it may wait out (§5.3); returns once the commit is visible to new snapshots |
| `paged.Graph.Begin` + `Tx.Commit` / `Tx.CommitTS` / `Tx.Rollback` | explicit transaction |
| `txn.Store.Begin` + `Tx.Commit` | buffered ops, applied and committed as one paged transaction at `Commit` (`store/txn/pagedcommit`); no page is touched before `Commit`; returns once the COMMIT record is durable and the transaction visible |
| `lpg.Graph` mutators | one implicit transaction per call |
| `cypher.Engine` | one transaction per statement, or `Engine.BeginTx` for an explicit one |

### 5.2 Admission

Every write transaction holds a slot of the store's admission gate (`graph/lpg/paged/admission.go`, D613, D617, D618): `Update` before its transaction is taken; an explicit transaction from its first write. Read-only explicit transactions take none. Limit: min(undo streams, max(1, shared budget / 16 / per-writer estimate)); the undo stream count when the store has no memory budget. A writer past the limit waits in arrival order until a slot frees or its context ends; saturation is never an error.

### 5.3 Conflicts and waits

Writes are first-updater-wins. A write refused by a version committed after the transaction's snapshot, or by a writer still in flight, returns `mvcc.ErrSerializationConflict`. `Update` re-runs `fn` at once after a newer committed version and waits behind an in-flight writer, keeping its place in the queue; after `mvcc.DefaultWaitBudget` (1 s) it returns the last refusal wrapped in `mvcc.ErrWaitBudgetExceeded` (which also satisfies `errors.Is(err, mvcc.ErrSerializationConflict)`). A write of an explicit transaction (`Begin`) is not re-run: its refusal is returned to the caller. A writer blocked by an in-flight explicit transaction is refused at once rather than parked, because an explicit transaction may run caller code across round-trips. Isolation level and anomalies: [`isolation-design.md`](isolation-design.md).

A UNIQUE insert refused by a transaction that is committing waits for it, then checks again: the loser gets a constraint violation, not a serialization conflict (D651). A wait that would close a cycle of committing transactions dooms the waiter instead.

### 5.4 Commit

The protocol is format §15.4: commit timestamp allocated, COMMIT record (with count-store deltas) appended, group-commit fsync (`wal.Writer.SyncGroup`), commit status published, then visibility. A commit is acknowledged only after its COMMIT record is durable.

| Case | Outcome |
|---|---|
| COMMIT record larger than half the WAL buffer (more than about 260 598 distinct count deltas at 16 MiB) | refused before anything is logged with `paged.ErrTxTooLarge` (wraps `wal.ErrCreditsTooLarge`); rolled back; the store stays usable; a larger `WALBufferBytes` raises the limit (D654) |
| `txn.Store` transaction with more ops than `MaxTxnOps` | `txn.ErrTransactionTooLarge`; nothing written |
| WAL fsync fails | the store fail-stops: every later operation returns an error wrapping `store.ErrStoreUnavailable` |
| page write-back fails (eviction or checkpoint) | the page cache fail-stops; every later operation, the commit of an open transaction included, returns an error wrapping `store.ErrStoreUnavailable` |
| panic inside the commit path | before the timestamp: rolled back; after the COMMIT record is durable: published as on success; while durability is unknown: fail-stop. The panic is then re-raised (D653) |

### 5.5 Undo space and retention

Each in-place write appends an undo record holding the previous version (format §13). `MaxTxUndoBytes` bounds one transaction (`undo.ErrTxUndoLimit`); `UndoSpaceLimit` bounds live undo space (format §13.4). At the limit: purge runs, the oldest revocable reader is revoked (`mvcc.ErrSnapshotTooOld`, above `UndoRetentionBytes`), a new first write waits a bounded time and then fails with `undo.ErrUndoSpace`; an in-flight writer that needs a new undo page fails at once and rolls back. A failed page read, a full disk or a lack of memory does not stop purge: it repeats the pass, 10 ms to 1 s later, and `undo.ErrUndoSpace` names the cause meanwhile. An error that cannot pass stops the store. Below the limit, while live undo exceeds `UndoRetentionBytes` and purge has not yet freed all that no snapshot needs, a new first write waits the same bounded time for purge and then proceeds; it does not wait for history a reader holds. A reader is revoked only after a purge pass that left nothing else to free. Purge frees undo pages, ids and pages once no snapshot needs them (format §15.6).

## 6. Durability

* **WAL first.** A page is written back only after the WAL is durable up to the page's LSN (`pagecache.Pager.WriteBack`, format §15.1).
* **Group commit.** Concurrent committers share one fsync round (`wal.Writer.SyncGroup`): a committer whose target a round makes durable returns at once.
* **fsync primitives.** WAL: `fdatasync` on Linux, `os.File.Sync` elsewhere (`F_FULLFSYNC` on macOS). Data files: `os.File.Sync` per file at checkpoint (`pagecache.Pager.SyncFile`). An fsync failure fail-stops the store and is never retried.
* **Page newer than the log.** A page read from disk whose LSN is past the durable end of the WAL fail-stops the store with an error wrapping `store.ErrCorruption` that says the log has lost its last records.
* **Checkpoint.** Fuzzy and lock-free for commits (format §15.3): read the redo point P0, write back every page dirtied before P0, fsync the data files, fold the count deltas, append and sync the CHECKPOINT record, then publish P0 in `wal.control` and remove WAL segments below it. Triggers: WAL growth ≥ `CheckpointWALBytes`; age ≥ `CheckpointInterval` once the WAL has grown; a writer short of WAL space; Close; the end of a recovery whose log does not end with the CHECKPOINT record recovery started from (§7). Only the WAL-size and age checkpoints are paced, and they stop sleeping when the WAL grows faster than their write-back (D619).

## 7. Recovery

Open recovers the store before it returns (format §15.7): read `wal.control`; fsync the store directory, the segment directory and the active WAL segment, because the process before may have died before its own fsync; validate every file header; scan the WAL once from the last checkpoint's redo point; redo every page record the data files lack (full-page images repair torn pages); restore the clock and stream sequences; replay count deltas newer than their folded value; mark every unfinished transaction ABORTING and queue its rollback to the background rollback pool; finish interrupted tree releases and statistics refreshes; queue retired pages for freeing. Open reads the file headers, the pages the WAL tail touches and metadata pages, independent of the store's size. Readers never see an ABORTING transaction's writes.

When the log holds any record after the CHECKPOINT record of the checkpoint that `wal.control` names, Open then runs one checkpoint before it returns. The next recovery starts at that checkpoint's redo point. It replays only what this Open's checkpoint logged (its count folds and its CHECKPOINT record) and what is written after it. If that checkpoint fails, Open fails and the store stays recoverable from the WAL.

An index or constraint definition left POPULATING by a CREATE that never returned success is dropped by Open, in one transaction, before Open returns; that transaction waits for a recovery loser that still holds the definition to finish its rollback. If that drop does not commit, the open fails and the definition is dropped by the next open; if it commits but reports an error, the open fails with the definition already dropped. It is never rebuilt. A schema definition committed POPULATING through `Tx.CreateSchema` or `Tx.SetSchemaState` and not made ONLINE in the same open of the store is dropped by the next open, before that open returns.

### Health check

`Opened.Health()` returns nil while the store and its background services work. An error that wraps `store.ErrStoreUnavailable` means that the store has stopped and must be closed and reopened. One that wraps `store.ErrDegraded` means that the store serves, but purge, the page reclaimer or the last checkpoint failed; the error names the service and the cause. The call reads memory only.

## 8. Close

`DB.CloseCtx` runs format §15.8: refuse new work; wait, bounded by `ctx` (or `paged.DefaultCloseQuiesceWait` when `ctx` has no deadline), until no reader or writer remains registered; stop the metrics publisher and the prefetcher; let purge finish, for at most 1 s and within `ctx` (what it leaves is purged after the next open); stop purge and the rollback pool (pending rollbacks stay ABORTING for the next open); return unused id extents; stop the page reclaimer; run a final checkpoint; stop the evictor; close the pager, arena, data files and WAL. Close is idempotent.

## 9. Errors

| Error | Meaning |
|---|---|
| `store.ErrCorruption` | a page or record failed its checksum, a structural check or a decoder bound; fail-stop |
| `store.ErrIOFailure` | a data-file read, write, fsync or extension failed (not a full device) |
| `store.ErrDiskFull` | a data file could not grow; transient, nothing acknowledged was lost |
| `store.ErrCacheExhausted` | no page-cache frame after bounded eviction laps; transient |
| `store.ErrStoreUnavailable` | the store fail-stopped; every operation returns it until reopened |
| `lpg.ErrClosed` | the graph's store was closed, or is closing; every later read, write and Cypher statement matches it, with the error of the storage layer wrapped. After a fail-stop it matches both errors. A caller that uses the cursors of `Kernel()` itself gets the storage error, such as `pagecache.ErrClosed` |
| `store.ErrLegacyFormat`, `store.ErrUncommittedStore`, `store.ErrUncleanRecovery` | refused opens (§3) |
| `paged.ErrTxTooLarge`, `txn.ErrTransactionTooLarge`, `undo.ErrTxUndoLimit` | transaction above a size bound (§5.4, §5.5) |
| `undo.ErrUndoSpace`, `mvcc.ErrNoUndoStream` | undo space or undo streams exhausted; transient |
| `mvcc.ErrSerializationConflict`, `mvcc.ErrWaitBudgetExceeded` | write-write conflict (§5.3) |
| `mvcc.ErrSnapshotTooOld` | a reader revoked by undo retention (§5.5) |

Bolt status codes: `bolt/server/errors.go` and format §17.

## 10. Bulk creation

`bulk.Build(ctx, dir, …)` creates a paged store in an absent or empty directory from streams of nodes (keys, labels, properties) and relationships (types, weights, properties), with indexes and constraints, outside the transactional write path; `cmd/gograph-import` runs it. On error nothing it created remains; on success the store is committed with an empty redo tail.
