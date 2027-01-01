# Operating a store larger than RAM

The paged engine keeps the graph in data files and caches pages in a bounded
arena ([storage format v1](storage-format-v1.md)). This guide sizes the
memory, WAL, undo and checkpoint settings, and names the metrics to watch.
Stores of the previous format must be migrated first ([migration guide](migration-v1.md)).

## Where the options are set

| Surface | Used for | Options |
|---|---|---|
| `store.Options` | Durable store: `store.Open`, `store.OpenCtx`, `store.OpenPagedCtx` | page cache, memory budget, I/O mode, eviction, undo, purge, checkpoint, WAL buffer, weight copy, `MaxTxnOps` |
| `paged.Options` (`graph/lpg/paged`) | Second argument of `store.OpenPagedCtx` | the same engine fields, plus `Streams` and `Label`. A zero field takes the `store.Options` value; one field set to two different non-zero values is refused. |
| `lpg.Config` | In-memory graph: `lpg.New`, `lpg.NewCtx` | `PageCacheBytes`, `MemoryBudgetBytes`, `PageSize`, `EvictionReserve`, `Weightless` |
| `cypher.EngineOptions` | `cypher.NewEngineWithOptions` | statement memory and result limits |

Out-of-range values are refused at open with an error wrapping
`paged.ErrInvalidOptions` (`lpg.ErrInvalidOptions` is the same sentinel).

An `lpg.New` graph is also paged: its data files live in a private directory
`gograph-mem-*` under the process's temporary directory (`$TMPDIR`), without
fsync, deleted at `Close`, or after a kill by the next `lpg.New`
([persistence §4](persistence.md#4-in-memory-graphs)). Its size on disk follows the graph, not the cache.

## Memory model

| Part | Size | Accounting |
|---|---|---|
| Page-cache arena | `PageCacheBytes` | One anonymous `mmap` region, fixed at open. It is outside the Go heap: `GOMEMLIMIT` does not see it. |
| WAL buffer | `WALBufferBytes` | Allocated once at open, charged to the budget. |
| Shared remainder | `MemoryBudgetBytes` − `PageCacheBytes` | Query memory and the store's RAM metadata, together. |

`MemoryBudgetBytes` = 0 tracks memory without refusing anything. A positive
value must exceed `PageCacheBytes` by at least `WALBufferBytes`. Because the
arena is outside the Go heap, a `GOMEMLIMIT` meant to keep the process within
a host or container limit must leave `PageCacheBytes` out of it.

## Page cache

| Option | Default | Bounds | Notes |
|---|---|---|---|
| `PageCacheBytes` | `store.Open*`: sized to the store at open, min(max(1.2 × data-page bytes, 64 MiB), ceiling), where the ceiling is half of the host memory or (`MemoryBudgetBytes` − `WALBufferBytes`)/2 with a budget ([persistence §3.2](persistence.md#32-default-page-cache-size)). `lpg.New`: a quarter of the host memory or the container's limit, at least 64 MiB, at most 4 GiB; 64 MiB with `MemoryBudgetBytes` and in a race build. | ≥ 1 MiB (`paged.MinPageCacheBytes`, 64 pages); rounded down to whole 16 KiB pages | Fixed at open; a store that grows keeps its cache until reopened. |
| `PageSize` | 16 KiB (`pagefile.PageSize`) | only 0 or 16 384 | Fixed by the format. |
| `IOMode` | `pagefile.DefaultIOMode`: `NoCache` on Darwin, `Buffered` on Linux and elsewhere | `Buffered`, `NoCache`, `DirectIO` | `DirectIO` is `O_DIRECT` on Linux (falls back to buffered, logged, when the file system cannot align), `F_NOCACHE` on Darwin. With `Buffered`, the OS page cache holds data pages in addition to the arena. |
| `EvictionReserve` | `pagecache.DefaultEvictionReserve`: max(min(frames/2, 30), min(5 % of frames, 100 000)), at least 1 | ≤ max(1, frames/2) | Free frames the background evictor keeps: it is woken when the total free count falls below this value and refills to min(value + 64, max(value, frames/2)). |
| `WriteBackWorkers` | 4 (`pagecache.DefaultWriteBackWorkers`) | ≤ 8 (`pagecache.MaxWriteBackWorkers`) | Background write-back goroutines. |
| `PrefetchWorkers` | 4 (`pagecache.DefaultPrefetchWorkers`) | ≤ 8 (`pagecache.MaxPrefetchWorkers`) | |
| `PrefetchQueueLen` | 256 (`pagecache.DefaultPrefetchQueue`) | ≤ 65 536 (`pagecache.MaxPrefetchQueue`) | Requests beyond it are dropped (`store.pagecache.prefetch.dropped_pages{reason="queue_full"}`). |

A page fault that finds no usable frame after bounded eviction returns
`store.ErrCacheExhausted` (transient; retry). Sustained occurrences mean the
cache is too small for the pinned and dirty working set.

## WAL buffer and transaction size

| Option | Default | Bounds |
|---|---|---|
| `WALBufferBytes` | 16 MiB (`wal.DefaultBufferBytes`) | 4 MiB (`wal.MinBufferBytes`) to 1 GiB (`wal.MaxBufferBytes`) |

A COMMIT record holds one 32-byte count delta per distinct counter the
transaction changed. One above half of the WAL buffer (262 144 counters at 16 MiB)
is written by the committing goroutine itself, and other commits wait for the end
of that write. A larger `WALBufferBytes` lets such records go through the buffer.

A transaction changes at most 524 288 distinct counters (`count.MaxTxDeltas`),
whatever the size of the buffer. The write that would cross the limit fails with
`paged.ErrTxTooLarge`; the transaction is rolled back and the store stays usable.
Split the work: delete relationships before their nodes, and in parts. Detail:
[storage format §15.4](storage-format-v1.md#154-commit).

## Per-transaction limits

| Limit | Option | Default | Error |
|---|---|---|---|
| Distinct counters changed | none (`count.MaxTxDeltas`) | 524 288 | `paged.ErrTxTooLarge` |
| Undo bytes of one transaction | `MaxTxUndoBytes` | 2 GiB (`undo.DefaultMaxTxUndoBytes`), or a quarter of a smaller `UndoSpaceLimit` | `undo.ErrTxUndoLimit`; see below |
| Ops of one `txn.Store` transaction | `store.Options.MaxTxnOps` | 16 000 000 (`txn.DefaultMaxTxnOps`); `txn.MaxTxnOpsUnlimited` (−1) disables | `txn.ErrTransactionTooLarge` |

After `undo.ErrTxUndoLimit`, or `undo.ErrUndoSpace` (below), from a write of `lpg.WriteView`:

* if the write was refused before any change, the transaction can still commit, and the
  commit stores the earlier writes;
* if the write stopped half-way, the commit fails with `paged.ErrWriteFailed` and stores
  nothing.

A large delete reaches the undo bound first. Deleting one relationship of a node with
many takes about 330 bytes of undo, so by calculation the default holds some 6 million
deletions in one transaction. Delete more than that in parts, with
[`CALL { … } IN TRANSACTIONS`](cypher.md).

## Undo space and purge

Undo records live in `undo.bin` ([storage format §13](storage-format-v1.md#13-undo-store-undobin-c4302))
and are freed by purge once no reader needs them.

| Option | Default | Effect |
|---|---|---|
| `UndoSpaceLimit` | 8 GiB (`undo.DefaultUndoSpaceLimit`) | Bound on live undo bytes; ≥ one page and ≥ `MaxTxUndoBytes`. At the limit a writer gets `undo.ErrUndoSpace` after a bounded wait for purge and revocation; whether its transaction can still commit is stated above; a retry may succeed. |
| `UndoRetentionBytes` | 0 = `UndoSpaceLimit` | Above it, the oldest revocable reader is revoked and gets `mvcc.ErrSnapshotTooOld`. Negative disables revocation. |
| `PurgeMaxTxs` | 256 (`undo.DefaultPurgeMaxTxs`) | Transactions purged per pass. |
| `PurgeMaxRecords` | 16 384 (`undo.DefaultPurgeMaxRecords`) | Undo records visited per pass. |

Open transactions hold undo, and the commit-status entry of every later write
transaction: 256 for each of `Streams`. An explicit one, read-only or not, holds both until it
ends, also when its client is silent; at `UndoSpaceLimit`, or when the entries are used
up, every write fails while it stays open. A reading autocommit statement is revoked
instead. If `undo.space.live_bytes` approaches `UndoRetentionBytes`, or
`lpg.mvcc.rings.entries` approaches `lpg.mvcc.rings.capacity`, end or shorten the open
transactions, or raise the limits. Details:
[persistence.md §5.5](persistence.md#55-undo-space-and-retention).

## Concurrent writers

`paged.Options.Streams` (default 256, `paged.DefaultStreams`) bounds the
simultaneously writing transactions. With a finite memory budget, write
admission also limits them to max(1, shared remainder / 16 / 256 KiB). Writers
past the limit wait in arrival order, bounded by their context; saturation is
backpressure while write transactions end. Once none has ended for 5 s, because idle
transactions hold every slot, the waiting writers fail with `store.ErrNoWriteSlot`
(`paged.admission.*` metrics).

## Statement memory (Cypher)

With a finite store budget (`MemoryBudgetBytes` > 0), statements draw from the
shared remainder.

| `EngineOptions` field | Finite store budget | Store budget 0 |
|---|---|---|
| `MemoryBudget` | Ignored. | 0 tracks without refusing; > 0 bounds an engine-owned pool; < 0 disables tracking. |
| `MaxStatementMemory` | ≤ 0 selects half of the shared remainder. | ≤ 0 sets no per-statement bound. |
| `MemoryAdmissionWait` | Applies; 0 selects 5 s; < 0 fails at once. | Applies only when `MemoryBudget` > 0. |

Refusals: `cypher.ErrMemoryPoolExhausted` (pool), `cypher.ErrStatementMemoryExceeded`
(per statement). A refused write is rolled back completely.

Result limits, independent of the store budget:

| Field | Default | Error |
|---|---|---|
| `MaxResultRows` | 10 000 000 (`cypher.DefaultMaxResultRows`) | `cypher.ErrResultRowsExceeded` |
| `MaxResultBytes` | 1 GiB (`cypher.DefaultMaxResultBytes`) | `cypher.ErrResultBytesExceeded` |
| `GlobalMaxResultBytes` | `GOMEMLIMIT`/2 when set; otherwise half of (cgroup memory limit − `PageCacheBytes`) when that is below 4 GiB; otherwise 4 GiB (`cypher.DefaultGlobalMaxResultBytes`) | `cypher.ErrGlobalMemoryExceeded` |
| `MaxCollectItems` | 10 000 000 (`funcs.DefaultMaxCollectItems`) | `funcs.ErrCollectItemsExceeded` |

## Checkpoints

The engine runs its own fuzzy checkpointer; nothing is wired by the caller.
Recovery at open replays the WAL written since the last checkpoint, so the
checkpoint settings bound restart time and WAL size.

| Option | Default | Effect |
|---|---|---|
| `CheckpointWALBytes` | 256 MiB (`paged.DefaultCheckpointWALBytes`) | WAL growth that triggers a checkpoint. |
| `CheckpointInterval` | 5 min (`paged.DefaultCheckpointInterval`) | Age that triggers a checkpoint once the WAL has grown. |
| `CheckpointRateBytesPerSec` | 32 MiB/s (`paged.DefaultCheckpointRateBytesPerSec`) | Page write-back rate of background checkpoints; negative = unbounded. A checkpoint behind its WAL schedule stops sleeping (D619). |

`Close` runs a final checkpoint; it and the WAL's truncation checkpoints are
never paced. Protocol: [storage format §15.3](storage-format-v1.md#153-checkpoint-c4281).

## Metrics to watch

The store publishes these every 10 s (`metrics.DefaultPublishInterval`) through
the installed metrics backend ([backend integration](metrics.md#backend-integration)).

| Metric | Type | Watch for |
|---|---|---|
| `store.pagecache.hit_ratio` | gauge | Falling ratio: working set larger than `PageCacheBytes`. |
| `store.pagecache.faults`, `store.pagecache.bytes_read` | counter | Read I/O caused by misses. |
| `store.pagecache.evictions{state="clean"\|"dirty"}` | counter | Many dirty evictions: write-back cannot keep up. |
| `store.pagecache.free`, `.dirty`, `.pinned`, `.capacity` | gauge | `free` near 0 with high `dirty` or `pinned`. |
| `store.pagecache.exhausted` | counter | Any increase: `ErrCacheExhausted` returned. |
| `store.pagecache.acquire.blocked`, `store.pagecache.io.blocked` | counter | Faults waiting for frames or I/O slots. |
| `store.pagecache.writeback.errors`, `store.pagecache.write.errors`, `store.pagecache.checksum_failures` | counter | Any increase. |
| `memtrack.budget.total_bytes`, `memtrack.budget.shared_bytes` | gauge | Configured budget and remainder. |
| `memtrack.budget.reserved_bytes{consumer}` | gauge | `page_cache`, `query`, and one value per metadata account. |
| `memtrack.budget.refused{consumer}` | counter | Any increase: reservations refused. |
| `paged.admission.capacity`, `.in_use`, `.waiting` | gauge | `waiting` > 0 persistently: writers queued. |
| `paged.admission.blocked`, `paged.admission.wait` | counter, latency | Admission delay. |
| `paged.admission.refused` | counter | Any increase: idle transactions hold every write slot. |
| `undo.space.live_bytes` | gauge | Approaching `UndoRetentionBytes` or `UndoSpaceLimit`. |
| `undo.purge.lag_ts`, `undo.purge.history` | gauge | Growth: purge held back by old readers. |
| `undo.purge.held_seconds`, `undo.purge.held_commits` | gauge | Growth: one old snapshot holds purge back. |
| `lpg.mvcc.rings.entries` | gauge | Approaching `lpg.mvcc.rings.capacity`: writes will be refused. |
| `undo.retention.revocations` | counter | Readers revoked with `ErrSnapshotTooOld`. |
| `undo.purge.failures` | counter | Any increase. |
| `store.wal.paged.directFrames` | counter | Frames larger than half the WAL buffer. |
| `lpg.mvcc.conflict_rate` | gauge | Write-write conflicts. |

Every series above is listed in [metrics.md](metrics.md) with its source file.

A store that has stopped, and a reader that hides it, are covered in
[persistence §12](persistence.md#12-detecting-a-stopped-store): check the store with
`store.Opened.Health`, and read through `NodePropertyCtx` and the other `Ctx` readers.

## Sizing procedure

1. Choose `PageCacheBytes` for the hot working set; confirm with
   `store.pagecache.hit_ratio` under production load.
2. Set `MemoryBudgetBytes` = `PageCacheBytes` + `WALBufferBytes` + the memory
   for statements and RAM metadata.
3. Set `GOMEMLIMIT` to the host or container limit minus `PageCacheBytes`.
4. Raise `WALBufferBytes` only when commits of many distinct counters hold up
   the others.
