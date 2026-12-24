# Migrating a store to the paged format

`cmd/gograph-migrate` converts, offline, a store of the previous engine into a
store of the paged engine ([storage format v1](storage-format-v1.md)). The
conversion code is `internal/migrate` (`migrate.Migrate`).

A migration is required because `store.Open`, `store.OpenCtx` and
`store.OpenPagedCtx` refuse a previous-engine directory with a
`*store.LegacyFormatError` that wraps `store.ErrLegacyFormat`
([storage format §3.3](storage-format-v1.md#33-open-gate-c4279)). The refusal
writes nothing.

## What is converted

| Source (previous engine) | Result (paged engine) |
|---|---|
| `<store>/snapshot/` (published snapshot, `manifest.json`) | `<store>/pages/` and a version 3 WAL control file |
| `<store>/wal` (single-file log), or `<store>/wal.control` and `<store>/wal.d` (segmented log) | the WAL tail replayed into the paged store, then checkpointed |
| constraints (`constraints.bin`) and index definitions (`indexdefs.bin`), with every CREATE/DROP of the WAL tail applied | the same constraints and indexes, created by the bulk build |

A store with only a snapshot (written by `cmd/gograph-import`) has no tail and
migrates directly. A directory with neither a snapshot nor a WAL is refused
with `migrate.ErrNotFound`.

## Changes visible after migration

| Change | Detail | Reported as |
|---|---|---|
| Node and relationship ids change | The paged store assigns dense ids. `id(n)` and `id(r)` differ from the source; every relationship keeps its endpoints, type, weight and properties. Applications that persisted ids outside the store must re-resolve them by key or property. | — |
| Multi-typed relationships are split | A relationship the previous engine reported with several types becomes one relationship per type, each with the same endpoints, weight and properties. | `split_rels`, `split_added_rels` |
| Relationships without a live endpoint are dropped | A snapshot relationship whose endpoint is no live node is not carried over; the previous engine resolved no such relationship. | `dropped_rels` |
| Legacy undirected stores become directed | Each undirected edge becomes one directed relationship. If its two directions hold different values, the migration is refused (`migrate.ErrLegacyMirrorConflict`). | — |

## Preconditions

| Precondition | Why | Failure if not met |
|---|---|---|
| No process has the store open | The tool takes the previous engine's exclusive, non-blocking `flock` on `<store>/wal.lock` for the whole run. | `migrate.ErrStoreLocked` |
| Node keys are `string` and weights `float64` | The command uses `txn.NewStringCodec` and `txn.NewFloat64WeightCodec`, the codecs of the Cypher engine and `store.Open`. A store written with other codecs cannot be migrated with this command. | decode errors from the snapshot or WAL tail |
| The WAL tail is clean | A torn, corrupt or over-cap tail is not migrated. | `migrate.ErrTailNotClean` |
| The WAL tail needs no previous-engine replay | See [Tails that need the previous engine](#tails-that-need-the-previous-engine). | `migrate.ErrTailNeedsOldRecovery` |
| No `<store>.v2-backup` exists beside a non-paged `<store>` | The backup of an earlier migration must be moved away first. | `migrate.ErrBackupExists` |
| Free disk space | See [Disk space](#disk-space). | `migrate.ErrInsufficientSpace` |

### Disk space

The gate estimates the space from the snapshot size (the sum of the manifest's
file sizes) and the WAL size (`<store>/wal` and `<store>/wal.d`):

| Location | Estimate |
|---|---|
| Scratch directory (external-sort runs) | about 3 × snapshot size |
| Parent directory of `<store>` (staging store `<store>.migrating`, replayed tail) | about 2 × snapshot size + WAL size |
| Both on one filesystem | the sum of the two |

The source is kept as `<store>.v2-backup`, so it stays on disk in addition to
the migrated store. The check runs only on Linux, Darwin, FreeBSD and OpenBSD
(`statfs`); on other platforms it is skipped.

## Running the migration

Build the command in a checkout of this module:

```bash
go build -o gograph-migrate ./cmd/gograph-migrate
```

or in a module that requires this one:

```bash
go build -o gograph-migrate github.com/FlavioCFOliveira/GoGraph/cmd/gograph-migrate
```

Run it on the stopped store:

```bash
gograph-migrate -store DIR [-scratch DIR] [-memory-mib N]
```

| Flag | Default | Meaning |
|---|---|---|
| `-store` | — (required) | Previous-engine store directory, migrated in place. |
| `-scratch` | `<store>.migrate-scratch` | Directory for the external-sort runs. The tool works in `<scratch>/gograph-migrate-<base name of store>` and removes it at the end; the default scratch root is removed when empty. |
| `-memory-mib` | 1024 (`migrate.DefaultMemoryBytes`) | Memory budget in MiB. Accepted range: 64 (`migrate.MinMemoryBytes`) to 1 073 741 824. |

Memory use within `-memory-mib` (M):

| Consumer | Share |
|---|---|
| External sorts | M/2, in at most four buffers of M/8 each, spilled to sorted runs in the scratch directory |
| Bulk build | M/2 |
| Staged store, opened for the tail replay | page cache of min(M/2, M − 16 MiB WAL buffer − 16 MiB replay headroom), rounded down to 16 KiB pages; refused with `migrate.ErrBudget` when below `paged.MinPageCacheBytes` (1 MiB) |

SIGINT and SIGTERM cancel the run; the source stays intact and a rerun starts
over.

### Steps and crash safety

| Step | Crashpoint | Effect |
|---|---|---|
| 1. Gate | `migrate.gate` | Resume an interrupted publication; take the lock; remove stale staging and scratch; open the snapshot; scan the WAL tail; check free space. |
| 2. Stream | `migrate.stream` | Stream every snapshot component into the external sorts. |
| 3. Sort | `migrate.sort` | Join node slots with their label cells. |
| 4. Identity | `migrate.identity` | Assign paged node ids; translate relationship endpoints. |
| 5. Build | `migrate.build` | `store/bulk` builds the paged store into `<store>.migrating`. |
| 6. Replay | `migrate.replay` | Open the staged store, raise its commit-timestamp floor, replay the WAL tail, make a checkpoint durable, close. |
| 7. Publish | `migrate.publish` | Rename `<store>` to `<store>.v2-backup`, then `<store>.migrating` to `<store>`; fsync the parent directory. |

Until the first rename of step 7 the source is untouched. A crash before it
leaves a discardable `<store>.migrating`; the rerun deletes it and starts over.
A crash between the two renames leaves `<store>.v2-backup` and
`<store>.migrating` without `<store>`; the rerun completes the publication and
prints `completed the interrupted publication of …`.

### Output

On success the command prints one line to standard output:

```
migrated <store> in <duration>: <n> nodes, <n> relationships, <n> tail transactions replayed; <n> relationships without a live endpoint dropped, <n> multi-typed relationships split into one per type (<n> added); backup <store>.v2-backup
```

The node and relationship figures are the records the bulk build wrote, before
the tail replay. Step progress is logged to standard error (`log/slog` text).
On failure the command prints `gograph-migrate: <error>` to standard error and
exits with status 1.

## Errors

Every error below is a `migrate` sentinel; the printed message contains its
text, and `errors.Is` matches it.

| Error | Cause | Action |
|---|---|---|
| `ErrInvalidConfig` | `<store>` is not a directory. (A missing `-store` or an out-of-range `-memory-mib` is refused by the command before `migrate.Migrate` runs, with a plain message.) | Correct the command line. |
| `ErrNotFound` | `<store>` does not exist, or holds neither a snapshot nor a WAL. | Check the path. |
| `ErrAlreadyMigrated` | `<store>` already holds a paged store (`<store>/pages/` exists). | None; open it with `store.OpenCtx`. |
| `ErrBackupExists` | `<store>.v2-backup` exists beside a non-paged `<store>`. | Move the old backup away; rerun. |
| `ErrInconsistentLayout` | `<store>.v2-backup` exists without `<store>` and without `<store>.migrating`. | Inspect the directories by hand; the backup is the source. |
| `ErrStoreLocked` | Another process holds `<store>/wal.lock`. | Stop that process; rerun. |
| `ErrInsufficientSpace` | Free space below the [estimate](#disk-space). | Free space, or put `-scratch` on another filesystem. |
| `ErrTailNotClean` | The previous engine's recovery would classify the WAL tail as not clean: corruption, an undecodable committed op, an over-cap transaction, or a snapshot the log does not reach. Wraps the stop reason. | Nothing is migrated; the tool offers no repair. |
| `ErrTailNeedsOldRecovery` | See [below](#tails-that-need-the-previous-engine). | Follow that procedure. |
| `ErrTailChanged` | The replay read a different tail than the gate scan: the source changed during the run. | Ensure nothing writes the store; rerun. |
| `ErrLegacyMirrorConflict` | A legacy undirected edge holds different values in its two directions. | Nothing is migrated; the tool offers no repair. |
| `ErrBudget` | A sort buffer, a single record, or the staged store's page cache, WAL buffer and replay headroom do not fit `-memory-mib`. | Raise `-memory-mib`. |
| `ErrSourceInvalid` | Content that cannot be carried over faithfully: a record the snapshot decoder skips, a duplicate node id, an unknown schema kind, a weight of the wrong width, a special file. | Nothing is migrated. |
| `ErrScratchCorrupt` | A scratch file did not read back as written. | Check the scratch device; rerun. |

Also returned: `snapshot.ErrCorrupted` (a snapshot component failing its
checksum), errors of `store/bulk` (for example a constraint the data violates),
errors of the paged store, and context cancellation.

### Tails that need the previous engine

Decision D641 (sprint 382): the tool no longer embeds the previous engine's
recovery. It refuses with `ErrTailNeedsOldRecovery` when the WAL tail holds at
least one committed transaction and one of these holds:

* the store is a legacy undirected store;
* the store is a legacy simple-graph store;
* the history was written before rmp #3138;
* the snapshot records no WAL redo position;
* the tail creates or drops a constraint.

An empty tail migrates in every one of these cases. The remedy is therefore to
fold the tail into the snapshot with the previous engine, then migrate:

1. With GoGraph v0.19.0 (the last tagged release with the previous engine),
   open the store with `store.OpenCtx`.
2. Take one checkpoint with that release's `store/checkpoint`
   (`checkpoint.New`, then `Checkpointer.RunCheckpoint`, with
   `checkpoint.WithCommitSerialiser(opened.Store().RunUnderCommitLock)`), and
   close the store. Closing alone does not checkpoint in v0.19.0 unless the
   `store.DB` owns a checkpointer and was given `store.WithFinalCheckpoint`.
3. Rerun `gograph-migrate`.

This program does steps 1 and 2. Build it in a module that requires
`github.com/FlavioCFOliveira/GoGraph v0.19.0`, and pass it the store directory:

```go gate:skip=it uses the API of v0.19.0, which this release does not have
package main

import (
	"errors"
	"log"
	"os"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("usage: fold DIR")
	}
	dir := os.Args[1]
	opened, err := store.Open(dir, store.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	})
	if err != nil {
		log.Fatal(err)
	}
	var mu sync.Mutex
	cp := checkpoint.New(checkpoint.Config{Dir: dir}, opened.Graph(), opened.WAL(), &mu,
		checkpoint.WithCommitSerialiser[string, float64](opened.Store().RunUnderCommitLock))
	if err := errors.Join(cp.RunCheckpoint(), opened.Close()); err != nil {
		log.Fatal(err)
	}
}
```

## Verification

1. Open the migrated store with `store.OpenCtx(ctx, dir, store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()})`.
   A refusal is reported as in [store errors](#store-errors-after-migration).
2. Compare counts with the report, through Cypher `MATCH (n) RETURN count(n)`
   and `MATCH ()-[r]->() RETURN count(r)`. With 0 tail transactions they equal
   the reported nodes and relationships; with a tail they differ by the tail's
   net creations and deletions. Account for `dropped_rels` and
   `split_added_rels` when comparing with counts taken on the source.
3. Check that every expected constraint and index exists.
4. Run the application's own read checks. Do not rely on ids from before the
   migration.
5. Delete `<store>.v2-backup` once the store is accepted.

### Store errors after migration

| Error | Meaning |
|---|---|
| `*store.LegacyFormatError` (`store.ErrLegacyFormat`) | The directory is still in the previous format. |
| `*store.UncommittedStoreError` (`store.ErrUncommittedStore`) | A creation that never committed. |
| `store.ErrCorruption` | A part of a committed store is missing; the message names it. Keep the directory. |
| `wal.ErrWALLocked` | Another process has the store open or is creating it. |
| `*store.UncleanPagedError` (`store.ErrUncleanRecovery`) | The paged WAL does not end cleanly. |

## Rollback

Before the backup is deleted, with no process using the store:

```bash
mv STORE STORE.migrated
mv STORE.v2-backup STORE
```

Do not open a migrated store with v0.19.0. It refuses it with `recovery did not
complete cleanly` and `wal: control file is corrupt`; the store is not damaged.
The restored directory opens only with v0.19.0; this release
refuses it with `store.ErrLegacyFormat`. Writes made to the migrated store are
not carried back.
