# Persistence

How GoGraph stores a graph durably, commits transactions, and recovers after a crash. The paged storage engine is the only storage engine. Related documents:

| Subject | Document |
|---|---|
| Byte layout of every page, record and WAL record | [`storage-format-v1.md`](storage-format-v1.md) |
| Page cache and memory budget | [`page-cache.md`](page-cache.md) |
| Isolation level and its proof | [`isolation-design.md`](isolation-design.md) |
| Metric names | [`metrics.md`](metrics.md) |
| Read-only analytic export (Tier 2) | [`tier2.md`](tier2.md) |
| Conversion of a store written by v0.19.0 or earlier | [`migration-v1.md`](migration-v1.md) |
| Format versions, supported platforms | [`semver.md`](semver.md) |

To operate a store: [open](#3-opening-a-store), [close](#8-close), [back up and restore](#11-backup-and-restore), [detect a stopped store](#12-detecting-a-stopped-store), [upgrade and roll back](#13-upgrade-and-rollback).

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
| `store/wal` | WAL v5 records in v6 frames (format §14), group commit, segments, control file |
| `store/checkpoint` | Fuzzy checkpointer and active-transaction table |
| `store/check` | `Verify` and `Repair` of a store that no process has open; `cmd/gograph-check` runs them (§11) |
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
| `wal.control` | WAL control file, version 4; its durable rename commits the creation of the store |
| `wal` | A fixed marker, 54 bytes, with which a release that predates `wal.control` refuses the store instead of reading it |
| `wal.d/` | WAL segments (`wal.DefaultSegmentSize` = 16 MiB) |
| `wal.lock` | WAL lock; a second process opening the store gets `wal.ErrWALLocked` |
| `pages/nodes.bin`, `rels.bin`, `props.bin`, `dense.bin`, `index.bin`, `undo.bin` | Data files, 16 KiB pages (format §3.1) |

`pages.tmp/` and `.bulk-build/` exist only while a store is created (format §3.2).

## 3. Opening a store

This program opens the store in the directory given as its argument, creates it when it is absent, writes a node and counts the nodes:

```go
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: people DIR")
	}
	if err := run(context.Background(), os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, dir string) (err error) {
	opened, err := store.OpenCtx(ctx, dir, store.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	})
	if err != nil {
		return err
	}
	// The error of Close matters: it tells a clean stop from a failed one.
	defer func() { err = errors.Join(err, opened.Close()) }()

	eng := cypher.NewEngineWithOpened(opened)
	res, err := eng.RunInTx(ctx, "CREATE (:Person {name: 'Alice'})", nil)
	if err != nil {
		// Nothing is stored, unless the error wraps cypher.ErrCommitted or cypher.ErrCommitUnknown (§5.4).
		return err
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		return err
	}
	people, err := opened.Graph().Order(ctx) // the number of nodes
	if err != nil {
		return err
	}
	fmt.Println("nodes:", people)
	return nil
}
```

Schema definitions are part of the store: every engine constructor reads them from it, and none takes the constraints or indexes of a recovery. The parent directory of a new store must exist.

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
| the mark of a migration, `.migration-*` | error wrapping `store.ErrMigrationUnfinished`: run `gograph-migrate -store DIR` again ([`migration-v1.md`](migration-v1.md)) |
| nothing (absent or empty), and `DIR.migrating`, `DIR.v2-backup` or `DIR.restoring` stands beside it | `*store.DataBesideError` (wraps `store.ErrDataBeside`): a migration, a rollback or a restore was interrupted, or still runs. The message says what to do. For a new, empty store, move away what stands beside it |
| absent or empty, otherwise | a new, empty store is created by `bulk.Build` with no input, then opened |
| `wal.control` v4 and `pages/` | the store is opened and recovered (§7) |
| a store created with other codecs | `*store.CodecMismatchError` (wraps `store.ErrFormat`), see below |
| a store of a newer format or with a feature this build does not know | error wrapping `store.ErrFormat` |
| `wal.control` v1/v2, or a single-file WAL without control file | `*store.LegacyFormatError` (wraps `store.ErrLegacyFormat`); its message names `cmd/gograph-migrate` |
| a creation that never committed: `.bulk-build/` or `pages.tmp/` without `wal.control` | `*store.UncommittedStoreError` (wraps `store.ErrUncommittedStore`); never repaired: remove the directory and create the store again |
| `wal.control` v4 without `pages/`, or `pages/` or `wal.d/` of a committed store without `wal.control` | error wrapping `store.ErrCorruption` that names what is missing; keep the directory and restore the missing part or the whole directory from a backup |
| of a store only the file `wal`, in which no record can be read | error wrapping `store.ErrCorruption`: an interrupted copy leaves that; copy the whole store again, and do not migrate it |
| a store that another process has open or is creating | error wrapping `wal.ErrWALLocked` |
| a name of the store that stands for something else: a symbolic link, a named pipe, a device, a directory in the place of a file | `*store.UnsafeFileError` (wraps `store.ErrUnsafeFile`), which names the path, see below |
| anything else | `bulk.ErrTargetNotEmpty` |

An open that refuses a store has written nothing.

**Links and special files.** The store directory itself, and every directory above it, may be a symbolic link. Nothing in the store may: `pages/`, `wal.d/`, the files in them, `wal`, `wal.control` and `wal.lock` must be directories and regular files. **To keep a store on another disk, link its whole directory to a directory on that disk.** Whatever makes a store in a directory you name, or replaces the store there, takes such a link: `store.OpenCtx`, `bulk.Build`, `BackupDir`, `check.Repair`, `gograph-import` and `gograph-migrate`. It must lead to a directory that exists: through a link to nothing, for example to a disk that is not mounted, no store is made. The names beside a store (`DIR.migrating`, `DIR.v2-backup`, `DIR.restoring`) stand beside the directory that the link leads to, so a restore renames there and the link stays. The root of a file system is no place for a store: with `lost+found` in it, it is not empty and is refused, it cannot be renamed, and with the disk not mounted an open would make an empty store. Make a directory in it. Open, `CheckFormat`, `Verify`, `Repair`, `BackupDir` and `gograph-migrate` refuse anything else with `*store.UnsafeFileError`. They do not wait for it, so a named pipe cannot hold them up, and they write nothing outside the store. Each file is judged after it was opened, so an exchange of a file, or of `pages/` or `wal.d/`, between the look and the open changes nothing. `CheckFormat` looks at the names in the store directory only, and at none in `pages/` and `wal.d/`. Files with names that the store does not use are ignored. A program that may write to the store directory *while* the store is open is not kept out: give the directory mode 0700.

A log segment longer than 8 GiB is damage (`wal.ErrSegmentLength`, which wraps `store.ErrCorruption`); the writer makes none. The scan of the log ends with the context of the open.

**A program that must not create a store** calls `store.CheckFormat(dir)` before the open. The error matches `fs.ErrNotExist` when there is no store, so a wrong path or a disk that is not mounted stops the start instead of giving an empty store. [`production.md`](production.md#2-a-complete-server) has a program that creates a store only when it is told to.

**Codecs.** A store records the names of its key and weight codecs when it is created (`codec.Named`) and opens only with codecs of the same names. The built-in codecs have names that describe the bytes, so a store written with `codec.Int()` opens with `codec.Int64()`. **Give a codec of your own a name before you create a store with it.** Two codecs without names cannot be told apart: the wrong one can read keys as other values, or add keys in another form, without an error. The name, or its absence, cannot be changed later. A caller of `bulk.Build` passes the names in `BuildOptions.Codecs`; without them the build fails at once with `bulk.ErrUnnamedCodec`, unless `BuildOptions.UnnamedCodecs` states that the codecs have none.

**The end of the log.** After a power failure or a killed process the log can end with records that no fsync covered. After such a stop no commit in them was acknowledged. Open cuts them off and reports the range in `Opened.PagedRecovery().DiscardedTail` and the metric `store.recovery.paged.tail_discarded`. Damage of durable bytes is something else: acknowledged commits may be lost, so Open refuses the store with `*store.UncleanPagedError` (wraps `store.ErrUncleanRecovery` and `*store.LogDamageError`, which names the position, the proof and how far the log had been durable) and writes nothing. The rules and the cases that cannot be told apart are in the format, §14.8. The paged engine has no read-only open.

When a store reports a `DiscardedTail` and the machine did not lose power or crash, treat it as damage: a disk that lost a sector of the last records gives the same picture, and then **acknowledged commits may be missing**, also when `DiscardedTail.Commits` is 0, because the damaged record itself cannot be read. **There is a limit: when the disk gives the last synced records back as zeros up to the end of the file, Open reports nothing**, because the log of every store in use ends with zeros (format §14.8, case U1). Such a disk has broken its promise that synced bytes are durable (assumption A1). A killed process alone leaves at most one frame that was not written to its end. Close the store before it takes new writes and run `check.Verify` (§11): it names the pages that are newer than the log, and new writes hide them.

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
| `UndoSpaceLimit` | 8 GiB (`undo.DefaultUndoSpaceLimit`); from half of it on, new write transactions wait for purge, at most 1 s each, while purge makes room | ≥ one page, ≥ `MaxTxUndoBytes` |
| `MaxTxUndoBytes` | min(2 GiB, `UndoSpaceLimit`/4) | ≤ `UndoSpaceLimit` |
| `UndoRetentionBytes` | `UndoSpaceLimit`; negative disables revocation | — |
| `PurgeMaxTxs` / `PurgeMaxRecords` | 256 / 16 384 per purge pass | not negative |
| `CheckpointWALBytes` | 256 MiB of WAL growth | not negative |
| `CheckpointInterval` | 5 min, once the WAL has grown | not negative |
| `CheckpointRateBytesPerSec` | 32 MiB/s for background checkpoints; negative: unbounded | — |
| `WALBufferBytes` | 16 MiB (`wal.DefaultBufferBytes`) | 4 MiB to 1 GiB |
| `WeightCopy` | copy a fixed weight of ≤ 8 bytes into adjacency entries (D18) | fixed at creation |
| `SyncLatency` | nil; a test instrument that delays every WAL fsync | — |

`paged.Options` adds `Streams` (undo streams, default 256, 1 to 4 096), which bounds the write transactions alive at once (§5.2).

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

The size is fixed for the life of the open: a store that grows keeps its cache until it is reopened. The arena is an anonymous mapping whose frames become resident only as pages are read into them, so an unused part of the cache costs no resident memory. `lpg.New` has a rule of its own (§4), because its store always starts empty.

Measured on the 2025 Portal BASE store (2.31 GB of data pages, RAM drive, task 3585): the sum of 95 questions was 466.2 s with 64 MiB, 158.3 s with 512 MiB and 111.2 s with 2 GiB, with identical result digests. Sizing advice in Neo4j is the same shape: store plus native indexes plus about 20 % (`MemoryRecommendationsCommand`).

## 4. In-memory graphs

`lpg.New` / `lpg.NewCtx` run the same engine in its in-memory mode: a private temporary directory, the same files, no fsync, deleted by `Graph.Close`. It keeps no write-ahead log: nobody could read it after `Close` or a crash. Its checkpoints write no page; a page goes to the temporary directory only when the page cache needs its frame. When the temporary directory has no space, pages stay in the page cache; a write that finds no room there fails with `store.ErrDiskFull`, and goes on once there is space. `lpg.Config` sets `Weightless`, `PageCacheBytes`, `MemoryBudgetBytes`, `PageSize` and `EvictionReserve`. A crash loses such a graph.

With `PageCacheBytes` 0 the page cache of each graph is a quarter of the host's memory or of the container's limit, at least 64 MiB and at most 4 GiB. It is 64 MiB with a `MemoryBudgetBytes`, in a race build, where the host's memory cannot be read, and where the system refuses a larger mapping. The system gives the memory as the graph uses it. A graph that is larger than its cache writes pages to its temporary directory and reads them back.

**A process that is killed leaves its directory, `gograph-mem-*` in the temporary directory (`$TMPDIR`).** The next `lpg.New` of the same user on the same host removes it. The owner of a directory holds a lock (`flock(2)`) on the file `memory.lock` in it, which the operating system releases when the process ends; a directory is removed only by a process that got this lock. One call looks into at most 16 directories. The metrics `paged.inmemory.abandoned.removed` and `.errors` count the result.

These directories are not removed:

| Directory | Why |
|---|---|
| without `memory.lock` | An earlier version made it, or its file system has no locks: nothing proves that its owner is gone. |
| made on another host, for example by an earlier container on a shared volume | The host of the lock is not known to share its locks. |
| on Windows, Solaris, AIX and other systems without `flock(2)` in the Go standard library | No lock ends with its process. |

To remove them by hand, stop every program that uses GoGraph with this temporary directory, then delete the `gograph-mem-*` directories in it.

## 5. Write transactions

### 5.1 Entry points

| API | Transaction |
|---|---|
| `paged.Graph.Update(ctx, fn)` / `UpdateTS` | one bounded transaction; re-runs `fn` after a conflict it may wait out (§5.3); returns once the commit is visible to new snapshots |
| `paged.Graph.Begin` + `Tx.Commit` / `Tx.CommitTS` / `Tx.Rollback` | explicit transaction; a commit returns once it is visible to new snapshots |
| `txn.Store.Begin` + `Tx.Commit` | buffered ops, applied and committed as one paged transaction at `Commit` (`store/txn/pagedcommit`); no page is touched before `Commit`; returns once the COMMIT record is durable and the transaction visible |
| `lpg.Graph` mutators | one implicit transaction per call |
| `cypher.Engine` | one transaction per statement, or `Engine.BeginTx` for an explicit one |

### 5.2 Admission

Every write transaction holds a slot of the store's admission gate (`graph/lpg/paged/admission.go`, D613, D617, D618): `Update` before its transaction is taken; an explicit transaction from its first write (through Cypher, from its first writing statement, before the statement takes the schema gate). Read-only explicit transactions take none. Limit: min(undo streams, max(1, shared budget / 16 / per-writer estimate)); the undo stream count when the store has no memory budget. A writer past the limit waits in arrival order until a slot frees or its context ends. Saturation is backpressure for as long as write transactions end. Once none has ended for `paged.DefaultAdmissionWait` (5 s), because idle explicit transactions hold every slot, the waiting writers fail with `store.ErrNoWriteSlot`: nothing was written, an explicit transaction whose first write was refused can go on, and a retry succeeds once one of the others ends.

Lock order: admission slot first, then the Cypher schema gate. No statement waits for a slot while it holds the gate, and a DDL statement runs no storage transaction while it holds the gate exclusively, so writers, explicit transactions and `DROP INDEX` cannot wait for each other in a cycle (rmp #4011).

### 5.3 Conflicts and waits

Writes are first-updater-wins. A write refused by a version committed after the transaction's snapshot, or by a writer still in flight, returns `mvcc.ErrSerializationConflict`. `Update` re-runs `fn` at once after a newer committed version and waits behind an in-flight writer, keeping its place in the queue; after `mvcc.DefaultWaitBudget` (1 s) it returns the last refusal wrapped in `mvcc.ErrWaitBudgetExceeded` (which also satisfies `errors.Is(err, mvcc.ErrSerializationConflict)`). A write of an explicit transaction (`Begin`) is not re-run: its refusal is returned to the caller. A writer blocked by an in-flight explicit transaction is refused at once rather than parked, because an explicit transaction may run caller code across round-trips. Isolation level and anomalies: [`isolation-design.md`](isolation-design.md).

**A node with many relationships.** The relationships of one type at one node leave the node record once in their life, when they pass 170 (255 in a store without weights). A transaction that began before that change was committed, and writes a relationship of that type at that node, gets `mvcc.ErrSerializationConflict`; it succeeds when it is run again. After the change, writers of different relationships of the node do not conflict (rmp #4033).

**Indexes and constraints beside writers.** `CREATE INDEX` and `CREATE CONSTRAINT` run while others write. The build first waits until every transaction that was open before it has ended, read-only ones and idle ones too, bounded by its context; end them first. `DROP INDEX` does not wait for them.

A UNIQUE insert refused by a transaction that is committing waits for it, then checks again: the loser gets a constraint violation, not a serialization conflict (D651). A wait that would close a cycle of committing transactions dooms the waiter instead.

### 5.4 Commit

The protocol is format §15.4: commit timestamp allocated, COMMIT record (with count-store deltas) appended, group-commit fsync (`wal.Writer.SyncGroup`), commit status published, then visibility. A commit is acknowledged only after its COMMIT record is durable and every new snapshot sees it (rmp #4148). For the second it waits until the commits with a lower timestamp have reached the disk or failed; its context does not end that wait. A reader never waits.

**What an error says about the writes** (rmp #4147), in `graph/lpg/paged`, `graph/lpg` and `cypher`:

| The error of a commit wraps | The writes |
|---|---|
| `ErrCommitted` | are stored; the error was met after the commit. Do not repeat them |
| `ErrCommitUnknown` | are stored or not: the log did not confirm the record, and the store has stopped. The next open finds out; look for them before you repeat them |
| neither | are not stored |

| Case | Outcome |
|---|---|
| transaction that changes more than 524 288 distinct counters (`count.MaxTxDeltas`) | the write that crosses the limit fails with `paged.ErrTxTooLarge` before it takes memory; the transaction can only roll back; the store stays usable |
| COMMIT record larger than half the WAL buffer and no disk space for it | `store.ErrDiskFull`, nothing logged, rolled back; the store stays usable. Where the file system cannot allocate space ahead of the write, the store fail-stops instead |
| `txn.Store` transaction with more ops than `MaxTxnOps` | `txn.ErrTransactionTooLarge`; nothing written |
| WAL fsync fails | the store fail-stops: the commit and every later write return an error wrapping `store.ErrStoreUnavailable`, that of the commit `ErrCommitUnknown` too; for reads see §12 |
| page write-back fails (eviction or checkpoint) | the page cache fail-stops; every later operation, the commit of an open transaction included, returns an error wrapping `store.ErrStoreUnavailable` |
| panic inside the commit path | before the timestamp: rolled back; after the COMMIT record is durable: published as on success; while durability is unknown: fail-stop. The panic is then re-raised (D653). A panic of the metrics backend does not get here: `metrics.SetBackend` contains it |

### 5.5 Undo space and retention

Each in-place write appends an undo record holding the previous version (format §13). `MaxTxUndoBytes` bounds one transaction (`undo.ErrTxUndoLimit`); `UndoSpaceLimit` bounds live undo space (format §13.4). At the limit: purge runs, the oldest revocable reader is revoked (`mvcc.ErrSnapshotTooOld`, above `UndoRetentionBytes`), a new first write waits a bounded time and then fails with `undo.ErrUndoSpace`; an in-flight writer that needs a new undo page fails at once. After `undo.ErrTxUndoLimit` or `undo.ErrUndoSpace` from a write of `lpg.WriteView`, a write refused before any change leaves the transaction able to commit, and the commit stores the earlier writes; after a write that stopped half-way, the commit fails with `paged.ErrWriteFailed` and stores nothing. No undo limit stops a rollback. A failed page read, a full disk or a lack of memory does not stop purge: it repeats the pass, 10 ms to 1 s later, and `undo.ErrUndoSpace` names the cause meanwhile. An error that cannot pass stops the store. Below the limit, while live undo exceeds `UndoRetentionBytes` and purge has not yet freed all that no snapshot needs, a new first write waits the same bounded time for purge and then proceeds; it does not wait for history a reader holds. A reader is revoked only after a purge pass that purged every transaction that ended before its snapshot, so not because purge is behind. The undo of transactions that have not ended counts too: a large one can cost an older reader its snapshot although that reader holds little yet; it would hold that undo once the transaction commits.

**The number of transactions is bounded too.** Each write transaction, committed or rolled back, keeps an entry in the commit-status rings from its first write until purge has passed it: 256 for each undo stream, so 65,536 with the default 256 streams. Purge passes an entry once no snapshot is older than the transaction. While half of the entries are in use and purge is behind, a new first write waits for purge, as above. At three quarters the oldest revocable reader is revoked (not when `UndoRetentionBytes` is negative). When no stream has a free entry, a first write waits for as long as purge goes on freeing entries, and fails with `mvcc.ErrNoUndoStream` once it has freed none for 2 s (`mvcc.DefaultStreamAcquireWait`): a snapshot that cannot be revoked holds them, or purge fails. Small transactions reach this bound long before `UndoSpaceLimit`: with one writer, 65,536 commits take less than a second. The number of open snapshots has no such bound; each one is tracked.

**What is never revoked:** an explicit write transaction (`BeginTx`, whether it has written or not), and a snapshot whose reader did not opt in (`lpg.Graph.BeginRead`, `View`). A read-only explicit transaction (`BeginReadTx`, or a Bolt `BEGIN` with mode `r`) can be revoked: its next statement, or the one that runs, fails with `mvcc.ErrSnapshotTooOld`, and so does every later one. One that stays open stops every write in the end. `Health` reports the state (§12), and the gauges `lpg.mvcc.rings.entries` and `undo.purge.held_seconds` show it coming.
Purge frees undo pages, ids and pages once no snapshot needs them (format §15.6). Its cost for a record that many transactions write grows with their number, not with the length of the version chain: the pointers of a chain once walked are kept, up to 1 MiB for each of the two purgers that walk it.

## 6. Durability

* **WAL first.** A page is written back only after the WAL is durable up to the page's LSN (`pagecache.Pager.WriteBack`, format §15.1).
* **Group commit.** Concurrent committers share one fsync round (`wal.Writer.SyncGroup`): a committer whose target a round makes durable returns at once, and the leader of the round has published its commit by then ([design](design-group-publication.md)).
* **fsync primitives.** WAL: `fdatasync` on Linux, `os.File.Sync` elsewhere (`F_FULLFSYNC` on macOS). Data files: `os.File.Sync` per file at checkpoint (`pagecache.Pager.SyncFile`). An fsync failure fail-stops the store and is never retried.
* **Failed fsync.** On Linux a failed fsync marks the pages it did not write as clean and reports the error once. They can still be read, by a later process too, and later fsyncs succeed without writing them. What holds here:
  * **Log.** Open does not trust the end of the log that it reads. It writes the records that nothing proves to be durable again and fsyncs them, before it changes anything else (format §14.8). A commit whose fsync failed returned an error, and its outcome is open: the next Open shows it or not, and what it shows stays.
  * **Data files.** Recovery starts at the last checkpoint whose fsyncs all succeeded and restores each page changed since then from the log, whatever the file seems to hold.
  * **Directories and `wal.control`.** An existing store also survives when a lost change of a name is never written and later fsyncs of the directory succeed. A journaling file system is expected to stop instead; that was not verified here. That holds for the creation of a store, a backup and a repaired copy too, when their process dies in the failed fsync included.
  * **A store that was moved.** Every open makes the name of the store durable before it returns: it fsyncs the parent directory, that of a symbolic link through which the store is opened, and `pages/`. When one of these fsyncs fails, the open fails with an error that names the directory and wraps `store.ErrIOFailure`. Two things about the directories above the store do not keep it from opening. *No right to read one* (mode 0711, for example): on Linux the open syncs the whole file system of the store instead, which also waits for what other programs have written there; elsewhere it goes on, so run `sync` yourself after you move a store there. *A file system that is read-only or cannot sync a directory*: names do not change there. The counters `store.open.parent_denied` and `store.open.parent_fixed` count both. On a file system without a journal, the open after a *failed* fsync of the parent cannot see that the new name may be lost: check the device, and give the store another name and its own back before you open it again. **Other links are yours to sync.** An open syncs no link but the last element of its path, and only that one of a chain of links; nor does it sync the names of the directories above the parent. After you make or change such a link or name, run `sync` before you open the store through it. Else a power failure can bring the old state back: the path then leads nowhere, and the open fails and creates nothing, or it leads to where the link pointed before. The store itself is whole at its real path.
  * **After a failed creation.** When `store.Open` of a new store returns an error, call it again once the cause has gone: a failed creation removes what it made, the directory too when it made that, and nothing of anybody else. When the open then returns `store.ErrUncommittedStore`, the process died in the creation, or the remains could not be removed safely; no commit was acknowledged, so remove the directory and create the store again. This is also the answer after a failed fsync of the parent of an empty directory that the application had made itself. A directory beside the store named `<name>.failed-<number>` is the rest of a failed creation or copy; it can be removed.
  * **Not covered.** A file system that gives files no stable identity (§11, overlayfs without `xino` for example): every open takes the store for a copy and syncs it. An fsync of the names that fails shuts the store when the process sees the error; a process that is killed inside such an fsync leaves no trace of it. And a file system that reports the failure only at the next fsync: ext4 with `data=journal` ([Rebello et al., 2020](https://www.usenix.org/conference/atc20/presentation/rebello)). The fsync before a commit was acknowledged has then returned success.
  * **Direct I/O and macOS.** With `DirectIO`, data pages bypass the cache of the operating system; the log never does. macOS (`NoCache`, the default there) may still serve pages from the cache; what a failed `F_FULLFSYNC` leaves there was not verified. The rules above do not depend on it: they never take a page that was read as proof that it is on the disk.
* **Page newer than the log.** A page read from disk whose LSN is past the durable end of the WAL fail-stops the store with an error wrapping `store.ErrCorruption` that says the log has lost its last records.
* **Checkpoint.** Fuzzy and lock-free for commits (format §15.3): read the redo point P0, write back every page dirtied before P0, fsync the data files, fold the count deltas, append and sync the CHECKPOINT record, then publish P0 in `wal.control` and remove WAL segments below it, those that an earlier process left included. Triggers: WAL growth ≥ `CheckpointWALBytes`; age ≥ `CheckpointInterval` once the WAL has grown; a writer short of WAL space; Close; the end of a recovery whose log does not end with the CHECKPOINT record recovery started from (§7). Only the WAL-size and age checkpoints are paced, and they stop sleeping when the WAL grows faster than their write-back (D619). After a background checkpoint that failed, the next one waits: from one poll up to 10 s.

## 7. Recovery

Open recovers the store before it returns (format §15.7): read `wal.control`; validate every file header; find the end of the log; write the records again that nothing proves to be durable, cut a tail that no fsync covered, and fsync the active WAL segment, the store directory and the segment directory, because the process before may have died before its own fsync or after one that failed (§6); scan the WAL once from the last checkpoint's redo point; redo every page record the data files lack (full-page images repair torn pages); restore the clock and stream sequences; replay count deltas newer than their folded value; mark every unfinished transaction ABORTING and queue its rollback to the background rollback pool; finish interrupted tree releases and statistics refreshes; queue retired pages for freeing. Open reads the file headers, the pages the WAL tail touches and metadata pages, independent of the store's size. Readers never see an ABORTING transaction's writes.

When the log holds any record after the CHECKPOINT record of the checkpoint that `wal.control` names, Open then runs one checkpoint before it returns. The next recovery starts at that checkpoint's redo point. It replays only what this Open's checkpoint logged (its count folds and its CHECKPOINT record) and what is written after it. If that checkpoint fails, Open fails and the store stays recoverable from the WAL.

A CREATE that fails drops its definition itself, also when the undo space is full; when that drop fails for another reason, the next schema statement drops it (rmp #4038). An index or constraint definition left POPULATING by a CREATE that never returned success is dropped by Open, in one transaction, before Open returns; that transaction waits for a recovery loser that still holds the definition to finish its rollback. If that drop does not commit, the open fails and the definition is dropped by the next open; if it commits but reports an error, the open fails with the definition already dropped. It is never rebuilt. A schema definition committed POPULATING through `Tx.CreateSchema` or `Tx.SetSchemaState` and not made ONLINE in the same open of the store is dropped by the next open, before that open returns.

## 8. Close

`DB.CloseCtx` runs format §15.8: refuse new work; cancel a running backup and wait for its end, bounded like the next step; wait, bounded by `ctx` (or `paged.DefaultCloseQuiesceWait` when `ctx` has no deadline), until no reader or writer remains registered; stop the metrics publisher and the prefetcher; let purge finish, for at most 1 s and within `ctx` (what it leaves is purged after the next open); stop purge and the rollback pool (pending rollbacks stay ABORTING for the next open); return unused id extents; stop the page reclaimer; run a final checkpoint, unless the store is in memory; stop the evictor; close the pager, arena, data files and WAL. Close is idempotent.

**When the wait ends first.** `CloseCtx` returns an error wrapping `paged.ErrTransactionsRemain` and `ctx`'s error, and the store is closed all the same. The host may keep running: a reader, a writer, a cursor or an index build that is still at work ends with an error that matches `lpg.ErrClosed`, never with data of another page and never with a fault. A commit that returned nil before is durable. A wait that only a transaction still open could end (an index build, a write that waits for admission) ends with the same error. End such a transaction or view as usual; its `Commit` fails, and the next open rolls it back.

What the host gets back, and when:

| Resource | Given back |
|---|---|
| memory of the page cache | when Close returns, except a page that a goroutine holds latched at that moment (and its neighbours in the same VM page), which goes with the address space |
| address space of the page cache | at a garbage collection after nothing refers to the store any more: the graph, its views, transactions, cursors and results. A host that keeps one of them keeps the addresses, not the memory |
| data files, WAL, the store lock | when Close returns |
| directory of an in-memory store | when Close returns; an error of Close names what could not be deleted |

On Windows, and in a build with `-race`, the memory goes with the address space.

## 9. Errors

| Error | Meaning |
|---|---|
| `store.ErrCorruption` | a page or record failed its checksum, a structural check or a decoder bound; fail-stop |
| `store.ErrIOFailure` | a data-file read, write, fsync or extension failed (not a full device) |
| `store.ErrDiskFull` | a data file could not grow, or no page could leave the page cache; transient, nothing acknowledged was lost. The store goes on by itself once there is space, and so does a rollback. Meanwhile a read of a page outside the page cache can fail with it too, when no frame is free. When the log itself cannot grow, the store stops (`store.ErrStoreUnavailable`), except for a COMMIT record above half of the WAL buffer, which is refused with this error (§5.4) |
| `store.ErrCacheExhausted` | no page-cache frame after bounded eviction laps; transient. With `store.ErrDiskFull` when a full disk is the reason |
| `store.ErrStoreUnavailable` | the store fail-stopped; every write returns it until the store is closed and opened again (§12) |
| `lpg.ErrClosed` | the graph's store was closed, or is closing; every later read, write and Cypher statement matches it, with the error of the storage layer wrapped. After a fail-stop it matches both errors. The errors of the cursors of `Kernel()` match it too |
| `store.ErrLegacyFormat`, `store.ErrUncommittedStore`, `store.ErrUncleanRecovery` | refused opens (§3) |
| `paged.ErrTxTooLarge`, `txn.ErrTransactionTooLarge`, `undo.ErrTxUndoLimit` | transaction above a size bound (§5.4, §5.5) |
| `undo.ErrUndoSpace`, `mvcc.ErrNoUndoStream` | undo space, or the entries of the commit-status rings, used up (§5.5); transient: a retry succeeds once the snapshots that hold them end. The text says for how long the oldest one has held purge back |
| `store.ErrNoWriteSlot` | every write slot is held by a transaction that stays open (§5.2); transient |
| `mvcc.ErrSerializationConflict`, `mvcc.ErrWaitBudgetExceeded` | write-write conflict (§5.3) |
| `mvcc.ErrSnapshotTooOld` | a reader revoked by undo retention (§5.5) |
| `lpg.ErrCommitted`, `lpg.ErrCommitUnknown` (the same values in `cypher` and `paged`) | the writes are stored, or may be (§5.4) |

Bolt status codes: `bolt/server/errors.go` and format §17.

## 10. Bulk creation

`bulk.Build(ctx, dir, …)` creates a paged store in an absent or empty directory, or through a link to an empty one (§3), from streams of nodes (keys, labels, properties) and relationships (types, weights, properties), with indexes and constraints, outside the transactional write path; `cmd/gograph-import` runs it. The parent of the directory must exist: neither creates it, nor do `store.OpenCtx`, `BackupDir` and `gograph-check cut-log`. On error nothing it created remains; on success the store is committed with an empty redo tail.

**Placement of nodes.** Unless `BuildOptions.PreserveIDs` is set, the build chooses the node ids, and with them the pages. The nodes of a frequent first label (`Node.Labels[0]`) take ids from ranges of whole record pages of their own, and their bodies follow in the same order, so a statement about one label reads few pages of other nodes. A label gets ranges of its own after 127 of its nodes (one record page), once a second label has come; at most 63 labels do. All other nodes keep the order of the stream. The ids that stay unused at the end of a range are free, and later creations use them first. Relationships name their endpoints by the position of the node in the stream, from 1. The build remembers the placement in about 1.3 bytes for each node, within `BuildOptions.MemoryBytes`: about 9 million nodes with the default of 512 MiB. The nodes after that limit keep the order of the stream, and a very small budget groups none; raise `MemoryBytes` for a larger load.

## 11. Backup and restore

A backup is a copy of the store that `Opened.BackupDir` makes while the store is in use, or a copy of the whole store directory taken while no process has it open.

**A restore goes into an empty directory, never over an existing store.** The first open of a copy recognises it as one, reads every page once, makes the files and their names durable before it returns, and refuses a copy whose files do not belong together (`*store.MixedFilesError`). Files that are put back in place with their times kept cannot be recognised. `PagedRecovery().CopyCheck` and the metric `store.open.copy_check` say when an open read the whole store, and why.

Some file systems give no stable identity, so that every open looks like the first open of a copy and reads the whole store (about 200 s for 100 GB at 500 MB/s): overlayfs with layers on several file systems and no `xino`, SMB mounts without persistent inode numbers, FUSE file systems that number files themselves, and any file system without birth times. There, `Options.AssertNotCopied` states that nobody copied or restored the directory since the store last ran, and skips the reading. A false statement can give wrong answers without an error.

Do not make a copy out of hard links: the store refuses a data file or a log segment with a second link (`*store.SharedFilesError`).

**Never copy the directory of an open store**, also when nothing seems to write to it. A copy reads the files one after another, while commits append to the WAL and checkpoints rewrite pages, move the redo position in `wal.control` and delete WAL segments. The copy then mixes several instants of the store. The first open of a copy refuses it when it sees that (`*store.MixedFilesError`); do not count on it, and use `BackupDir`.

### Back up an open store

```go
import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/store"
)

// backup writes a backup of the open store o into dir, for example
// /backup/gograph-2026-12-24.
func backup(ctx context.Context, o *store.Opened[string, float64], dir string) (store.BackupInfo, error) {
	return o.BackupDir(ctx, dir, store.BackupOptions{})
}
```

The directory must be absent or empty, or a link to an empty one, with a parent that exists, and outside the store. The backup is a store: every commit acknowledged before the call is in it, and those up to `info.End` in the log. Readers and writers do not wait. The backup reads every data file once and keeps the WAL written meanwhile from being removed: at 500 MB/s, 100 GB take 200 s, and 50 MB/s of WAL then hold 10 GB. `BackupOptions.MaxHeldBytes` limits that (default: the size of the data files, at least 1 GiB); above it the backup fails with `store.ErrBackupWALLimit`, so a slow destination cannot fill the disk of the store. `BackupOptions.BytesPerSec` limits the reading. A failed or cancelled backup removes what it created and nothing else; when it cannot sync its directory meanwhile, it leaves an unfinished copy there, and the error says so. One that a crash cuts leaves an unfinished copy: an open refuses it with `store.ErrUncommittedStore` and says so. Remove the directory and make the backup again; a directory that holds only the mark `.unfinished-copy` can be used as it is. `Close` cancels a running backup and waits for it within its own limit.

A backup opened where it was written changes. Copy it into an empty directory and open the copy; its first open reads every page, which also checks the medium.

### Back up a closed store

1. Close the store. In the process that has it open, call `Close` and check that it returns nil (§8); a program that serves Bolt closes it with `Server.Shutdown` ([`bolt.md`](bolt.md#graceful-shutdown)). A process that died without closing leaves a store that can be copied too: the open of the copy recovers it (§7).
2. Copy the directory, with its permissions, to a directory that does not exist yet:

   ```bash
   cp -Rp /var/lib/gograph/store /backup/gograph-2026-12-24
   sync
   ```

3. Open the store again.

`pages/`, `wal`, `wal.control` and `wal.d/` belong together. A copy that lacks one of them, or that combines files of two backups, is no backup.

### Verify

Verify a copy of the backup, not the backup itself: an open writes to the directory. `cp -Rp /backup/gograph-2026-12-24 /tmp/verify`, then run this program with `/tmp/verify`. It reads every node, relationship and property:

```go
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: verify DIR")
	}
	if err := verify(context.Background(), os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

func verify(ctx context.Context, dir string) (err error) {
	if _, err := os.Stat(dir); err != nil {
		return err // OpenCtx would create an empty store
	}
	opened, err := store.OpenCtx(ctx, dir, store.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, opened.Close()) }()

	eng := cypher.NewEngineWithOpened(opened)
	for _, query := range []string{
		"MATCH (n) RETURN count(n), sum(size(keys(properties(n))))",
		"MATCH ()-[r]->() RETURN count(r), sum(size(keys(properties(r))))",
	} {
		res, err := eng.Run(ctx, query, nil)
		if err != nil {
			return err
		}
		for res.Next() {
			fmt.Println(query, "=>", res.ValueAt(0), res.ValueAt(1))
		}
		if err := errors.Join(res.Err(), res.Close()); err != nil {
			return err
		}
	}
	return nil
}
```

Compare the figures with those of the store at the time of the backup.

### Restore

1. Stop every process that has the store open.
2. Copy the backup beside the store, move the damaged directory away, and give the copy its name. `store.restoring` and `store.damaged` must not exist before:

   ```bash
   cp -Rp /backup/gograph-2026-12-24 /var/lib/gograph/store.restoring && sync &&
   mv /var/lib/gograph/store /var/lib/gograph/store.damaged &&
   mv /var/lib/gograph/store.restoring /var/lib/gograph/store && sync
   ```

   When the store directory is a symbolic link, use the path of the directory that it leads to, in all three lines; the link stays (§3). Leave the second line out when there is no store any more. The copy needs the name of the store with `.restoring`: while it stands there and the store does not, an open fails with `store.ErrDataBeside` instead of creating an empty store (§3). When the copy was interrupted, delete `store.restoring` and begin again; when only a rename is missing, do the rename.

   Until the last `sync` or the first open has returned, a power failure can take the copy or a part of it: then restore again. The first open reads every page and then makes the files durable itself, which can take as long as writing them. A process that is killed meanwhile, by a limit on its start for example, loses nothing: the next open goes on after the files that are done, and writes the one that was in progress again. An open refuses the copy, with an error that matches `store.ErrIOFailure`, when parts of it may be lost: an fsync of the names of the files failed, or the process was killed in these fsyncs, which take milliseconds; or the file that was in progress, or the log, is not what it was. The last also happens when another copy was written over an interrupted one, with `rsync` for example. Then copy the store again from its source into an empty directory. When the refused directory is the only copy left, copy it without the directories `.unsynced-copy` and `.unfinished-copy` in it, and check the new copy with `gograph-check verify -cross` before it is used: what is lost may be missing there too. The process needs permission to read the directory that holds the store.

3. Open the store with the codecs it was created with. Commits made after the backup are not in it.

### Check and repair

`check.Verify(ctx, dir, check.VerifyOptions{})` of the package `store/check`, or `gograph-check verify DIR`, reads the whole store and reports what is damaged, by file, page and rule. It writes nothing and needs no permission to write. `CrossReferences` (`-cross`) also checks the content against itself. A store that a process has open is refused with `wal.ErrWALLocked`.

**A store that was not closed**, because its process was killed or the power failed, or because it is a backup made by `BackupDir`, is judged as the next open finds it. The files are read first as they are; a wrong checksum, header or log record in them is damage, whatever a recovery makes of it. Then the recovery of an open runs in memory, over the unchanged files, and its result is checked. A store that the recovery refuses is damaged. The report says that the store was recovered (`VerifyReport.Recovered`), and names as harmless what a crash may leave and an open repairs: a page torn on disk that the log holds whole, and an end of the log that was never synced. The recovery holds in memory what was written since the last checkpoint, at most `VerifyOptions.MemoryBytes` (`-memory-mib`, default 2 GiB) for the log records with their pages, and as much again for the pages the recovery writes, plus a page cache of 64 MiB. When that is not enough, `Verify` fails with `check.ErrMemory` and `gograph-check` exits with 2: nothing is said about the store then. Allow more, or open and close the store first; the checkpoint of the close leaves nothing to recover.

The content check reports a property index that lacks an entry (rule `property-index`) and two holders of one value under a UNIQUE constraint (rule `constraint`). The records are the data and the index is derived from them, so no backup is needed: drop the index and create it again. For a constraint, drop it, find the values held twice (`MATCH (n:L) WITH n.k AS k, collect(n) AS ns WHERE size(ns) > 1 RETURN k, ns`), correct them and create the constraint again; `CREATE CONSTRAINT` refuses while a value is held twice. A node that lacks a NOT NULL property, or holds a value of another type than a property-type constraint allows, is reported by the same rule: correct the node, or drop the constraint. `Repair` does not do this: it only cuts a damaged log.

It also names as harmless a **stale index entry** (rule `stale-index-entry`, counted in `VerifyReport.StaleIndexEntries`): an entry of an index that no version of its node or relationship justifies. The store is sound and its answers are right, because every query checks an entry against the record. A write that was rolled back while the disk was full leaves one when the pages that `undo.bin` keeps for rollbacks were used up; the counter `index.undone.unrecorded` tells of it. Nothing has to be done. To remove it from the index of a property, drop the index, or the constraint it belongs to, and create it again. To remove it from the built-in index of labels, add the label to the node and remove it again, in two transactions.

A store that Open refuses with `*store.LogDamageError` has lost or damaged records of its log. The way back is a backup. Without one, `check.Repair(ctx, src, dst, check.RepairOptions{CutLog: true})`, or `gograph-check cut-log DIR NEW-DIR`, writes a copy whose log ends where its intact part ends, and lists the commits that are lost with it. The record at the cut is damaged, so nobody can say what it was: **a repaired store may always lack an acknowledged commit**, and the report says so. It refuses, with `check.ErrNotRepairable`, damage before the last checkpoint and stores whose pages hold changes from after the cut. It never changes the damaged store, and Open never runs it.

`gograph-check` exits with 0 for a sound store, 1 for a damaged one, 2 when it could not run, also because a build with another format wrote the store (`store.ErrFormat`), a process has it open, or the memory did not suffice, and 3 when `cut-log` wrote a sound copy that lacks records. Neither finds a page whose last write the device silently lost while the version before it is intact; a file system with checksums (ZFS, Btrfs) does.

## 12. Detecting a stopped store

A store stops when it can no longer keep its guarantees: a page cannot be written back, the WAL cannot be written or synced (a full device included), a page is corrupt, purge meets an error that cannot pass. It never resumes by itself. Every write then returns an error for which `errors.Is(err, store.ErrStoreUnavailable)` is true, with the cause in its text.

**A host asks the store with `Opened.Health()`**, which reads memory only, so a health endpoint can call it at any rate:

```go
import (
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// state describes the store for a health endpoint. Only "ok" and "degraded"
// serve writes.
func state(opened *store.Opened[string, float64]) string {
	err := opened.Health()
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, lpg.ErrClosed):
		return "closed"
	case errors.Is(err, store.ErrStoreUnavailable):
		return fmt.Sprintf("stopped, close and reopen the store: %v", err)
	case errors.Is(err, store.ErrWritesRefused):
		return fmt.Sprintf("serves reads only: %v", err)
	case errors.Is(err, store.ErrDegraded):
		return fmt.Sprintf("degraded: %v", err)
	default:
		return err.Error()
	}
}
```

| `Health()` returns | State |
|---|---|
| nil | the store and its background services work |
| an error that wraps `store.ErrDegraded` | the store serves, but purge, the page reclaimer or the last checkpoint failed and is tried again, or purge has been behind for more than a minute with history that no snapshot holds; the error names the service and the cause |
| an error that wraps `store.ErrWritesRefused` | the store serves reads and refuses new write transactions, because a bound is used up: undo space, the commit-status rings (§5.5) or the slots of the write admission (§5.2). The error names the bound and says for how long the oldest snapshot has held purge back. It ends by itself once the snapshots or transactions that hold the bound end. It can come together with `store.ErrDegraded` |
| an error that wraps `store.ErrStoreUnavailable` | the store has stopped |
| an error that wraps `lpg.ErrClosed` | the store was closed; after a stop it wraps both errors, so test this one first |

**Do not take a statement that succeeds as proof that the store runs.** After a failed WAL fsync, reading Cypher statements still answer from the committed data; after a failed data-page write they fail when they reach the store. `RETURN 1` reads nothing and succeeds on a stopped store. On a closed store every statement fails with `lpg.ErrClosed`.

**One transaction that stays open can stop every write.** It holds back purge until the undo space or the commit-status rings are used up; then reads work, and every write fails with `undo.ErrUndoSpace` or `mvcc.ErrNoUndoStream` (§5.5). One client that opens a transaction and goes silent is enough ([`bolt.md`](bolt.md#abandoned-transactions)). `Health` then returns `store.ErrWritesRefused`. To see it before it happens, watch the gauge `undo.purge.held_seconds`, and `lpg.mvcc.rings.entries` against `lpg.mvcc.rings.capacity` and `undo.space.live_bytes` against `UndoSpaceLimit` ([`metrics.md`](metrics.md)). A check over Bolt: [`bolt.md`](bolt.md#health-check).

**Use the readers of `lpg.Graph` that return an error.** The others (`NodeLabels`, `HasNodeLabel`, `GetNodeProperty`, `NodeProperties`, `EdgeProperties`, `GetEdgeProperty` and their `ByID`, `AsOf` and `ReadView` forms) have no error result: on a stopped or closed store they answer as if the node had no label and no property.

| Instead of | Use |
|---|---|
| `NodeLabels`, `HasNodeLabel` | `NodeLabelsCtx` |
| `NodeProperties` | `NodePropertiesCtx` |
| `GetNodeProperty` | `NodePropertyCtx` |
| `EdgeProperties` | `EdgePropertiesCtx` |
| `GetEdgeProperty` | `EdgePropertyCtx` |

`HasEdge`, `Order`, `Size` and `View` return an error too; after an iteration of a `View`, check `View.Err`.

To recover, close the store and open it again. `Close` returns the cause; that is expected here. The open recovers every acknowledged commit from the WAL (§7). If the cause is a failing device or a full disk, remove it first. If the open is refused, keep the directory as it is, and restore a backup beside it (§11).

## 13. Upgrade and rollback

**From v0.19.0 or an earlier release**, the store has to be converted: follow [`migration-v1.md`](migration-v1.md). The changes of the API are in [`CHANGELOG.md`](../CHANGELOG.md).

**Between builds that use the paged format**, the store is opened as it is. The format versions are in [`semver.md`](semver.md#on-disk-formats); a store of a version the build does not know is refused.

1. Close the store and take a backup (§11). It is the only way back that does not depend on the new build.
2. Start the new build, and check the store (§12) and its counts.
3. To roll back, stop the new build, restore the backup (§11), and start the old build. Commits made under the new build are lost.

---

*Last reviewed: 2026-12-31 against commit `405c24af`: the checkpoints of a graph in memory (§4) and the placement of nodes (§10); at `b146f72d`: the whole text was read again; of what changed since `b581f3d6`, the rules for links and for data beside a store (§3), the default page cache of a graph in memory (§4), the commit and its errors (§5.4), the revocation of readers (§5.5) and the move of a store (§6) were compared with the code or run, and of the rest only the names. The first program, the verify program, and the backup and restore steps, also through a symbolic link, were run again. The repair of a damaged log was last run at `e11ab547`, and the measurement in §3.2 was not repeated. If you edit code referenced by this document and do not update this footer, the doc-staleness lint will flag the PR.*
