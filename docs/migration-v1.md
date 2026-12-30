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
| `<store>/snapshot/` (published snapshot, `manifest.json`) | `<store>/pages/` and a version 4 WAL control file |
| `<store>/wal` (single-file log), or `<store>/wal.control` and `<store>/wal.d` (segmented log) | the WAL tail replayed into the paged store, then checkpointed |
| constraints (`constraints.bin`) and index definitions (`indexdefs.bin`), with every CREATE/DROP of the WAL tail applied | the same constraints and indexes, created by the bulk build |

A store with only a snapshot (written by `cmd/gograph-import`) has no tail and
migrates directly. A directory with neither a snapshot nor a WAL is refused
with `migrate.ErrNotFound`.

## Changes visible after migration

| Change | Detail | Reported as |
|---|---|---|
| Node and relationship ids change | The paged store assigns dense ids. `id(n)` and `id(r)` differ from the source; every relationship keeps its endpoints, type, weight and properties. Applications that persisted ids outside the store must re-resolve them by key or property. | — |
| Ids and relationship handles are used again | v0.19.0 never gave the id of a deleted node or relationship, or the handle of a deleted relationship, to a new one. The paged store does. A program that keeps ids or handles beyond the transaction that read them can read, change or delete another element without an error. Find elements by a property with a UNIQUE constraint instead. | — |
| Multi-typed relationships are split | A relationship the previous engine reported with several types becomes one relationship per type, each with the same endpoints, weight and properties. | `split_rels`, `split_added_rels` |
| Parallel relationships have no order | v0.19.0 kept the relationships between two nodes in the order of their creation, and its Go methods that name a relationship by its two nodes used it: `RemoveEdge(a, b)` deleted the oldest one, and `GetEdgeProperty(a, b, k)` gave the value of the newest one that has `k`. The paged store does not record the order: both take a relationship that is the same within a snapshot and need not be the oldest or the newest. A program that has several relationships between two nodes should name one by its handle, or find it by a property of its own. The migration itself applies the records of the old log in the old order. Cypher is not affected. | — |
| Relationships without a live endpoint are dropped | A snapshot relationship whose endpoint is no live node is not carried over; the previous engine resolved no such relationship. | `dropped_rels` |
| Legacy undirected stores become directed | Each undirected edge becomes one directed relationship. If its two directions hold different values, the migration is refused (`migrate.ErrLegacyMirrorConflict`). | — |

## Preconditions

| Precondition | Why | Failure if not met |
|---|---|---|
| No process has the store open | The tool takes the previous engine's exclusive, non-blocking `flock` on `<store>/wal.lock` for the whole run. | `migrate.ErrStoreLocked` |
| Node keys are `string` and weights `float64` | The command uses `txn.NewStringCodec` and `txn.NewFloat64WeightCodec`, the codecs of the Cypher engine and `store.Open`. A store written with other codecs cannot be migrated with this command. | decode errors from the snapshot or WAL tail |
| No part of the store is missing | A store whose snapshot holds another number of nodes or relationships than its manifest counts, or a store without a log segment, the log's control file, the snapshot's manifest or a component would migrate to less than it held. See [Incomplete stores](#incomplete-stores). | `migrate.ErrSourceIncomplete` |
| The WAL tail is clean | A corrupt or over-cap tail is not migrated, nor is a torn one unless `-accept-torn-tail` is given. | `migrate.ErrTailNotClean`, with `migrate.ErrTornTail` for a torn one |
| The WAL tail needs no previous-engine replay | See [Tails that need the previous engine](#tails-that-need-the-previous-engine). | `migrate.ErrTailNeedsOldRecovery` |
| No `<store>.v2-backup` exists beside a non-paged `<store>` | The backup of an earlier migration must be moved away first. | `migrate.ErrBackupExists` |
| Free disk space | See [Disk space](#disk-space). | `migrate.ErrInsufficientSpace` |

### Limits of the new store

v0.19.0 did not have these limits, so a store of it can be beyond them. The migration then stops, and the source stays as
it is. Correct the store with v0.19.0, take a checkpoint, and migrate again.

| What the old store can hold | Limit of the new one | When the migration stops |
|---|---|---|
| Indexes and UNIQUE constraints together | 4,080 | At the gate, before anything is converted, with `migrate.ErrTooManyIndexes`: the error says how many to drop |
| Labels of one node | 65,535 | During the build, with `bulk.ErrInvalidInput` |
| A label, relationship type or property name that is not valid UTF-8, which only the Go API could write | none | During the build, with `bulk.ErrInvalidInput`. Rename it |
| Data that violates a constraint | none | During the build or the replay of the log, with `migrate.ErrConstraintViolated`. See [Data that violates a constraint](#data-that-violates-a-constraint) |
| Two values of one instant with different offsets under a UNIQUE constraint | one of them | The same way ([`cypher.md`](cypher.md#declared-divergence-datetime-and-time-are-equal-by-instant)) |

The size of a value is not limited by `-memory-mib`: a value larger than the buffers goes through a file in the scratch
directory. While it is copied it is in memory, with a few times its size, beside the budget.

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
gograph-migrate -store DIR [-scratch DIR] [-memory-mib N] [-accept-torn-tail]
```

| Flag | Default | Meaning |
|---|---|---|
| `-store` | — (required) | Previous-engine store directory, migrated in place. |
| `-scratch` | `<store>.migrate-scratch` | Directory for the external-sort runs. Each run works in a folder of its own, `<scratch>/gograph-migrate-<random>` with mode 0700, and removes it at the end, so several migrations can share one directory. The default directory is removed when empty. |
| `-memory-mib` | 1024 (`migrate.DefaultMemoryBytes`) | Memory budget in MiB. Accepted range: 64 (`migrate.MinMemoryBytes`) to 1 073 741 824. |
| `-accept-torn-tail` | off | Migrate a store whose log [may lack its last records](#incomplete-stores). |

Memory use within `-memory-mib` (M):

| Consumer | Share |
|---|---|
| External sorts | M/2, in at most four buffers of M/8 each, spilled to sorted runs in the scratch directory |
| Bulk build | M/2 |
| Staged store, opened for the tail replay | page cache of min(M/2, M − 16 MiB WAL buffer − 16 MiB replay headroom), rounded down to 16 KiB pages; refused with `migrate.ErrBudget` when below `paged.MinPageCacheBytes` (1 MiB) |

The tail replay collects the operations of old transactions up to about 8 MiB, and always whole
transactions, so a larger transaction of the old log is in memory beside M.

SIGINT and SIGTERM cancel the run; the source stays intact and a rerun starts
over.

### How the log tail is replayed

The old log has one record for each property value that was set or removed. The replay brings the
records of one node or relationship together and writes them at once, also when different
transactions made them, so the new log grows with the values and not with the square of their
number. The new store has fewer transactions than the old log; the graph is the same.

These records are still replayed one at a time, each with a new version of the whole node or
relationship:

* labels added and removed;
* values of a property key that has a constraint.

A record that names relationships by their two nodes, which only the Go API wrote, applies to
the relationships that v0.19.0 applied it to: a value to all of them, a removal to the oldest,
a type to those without one.

For a node that has very many values and very many of these records in the tail, make a checkpoint
with GoGraph v0.19.0 before the migration
([how](#tails-that-need-the-previous-engine)): the tail is then empty.

### Steps and crash safety

| Step | Crashpoint | Effect |
|---|---|---|
| 1. Gate | `migrate.gate` | Resume an interrupted publication; take the lock; remove stale staging and scratch; open the snapshot; scan the WAL tail; check free space. |
| 2. Stream | `migrate.stream` | Stream every snapshot component into the external sorts. |
| 3. Sort | `migrate.sort` | Join node slots with their label cells. |
| 4. Identity | `migrate.identity` | Assign paged node ids; translate relationship endpoints. |
| 5. Build | `migrate.build` | `store/bulk` builds the paged store into `<store>.migrating`. |
| 6. Replay | `migrate.replay` | Open the staged store, raise its commit-timestamp floor, replay the WAL tail, make a checkpoint durable, close. |
| 7. Publish | `migrate.publish` | Mark `<store>.migrating` as complete and fsync it. Rename `<store>` to `<store>.v2-backup` and fsync the parent directory; rename `<store>.migrating` to `<store>` and fsync it again; remove the mark. So the original always has a durable name. |

Until the first rename of step 7 the source is untouched. A crash before it
leaves a discardable `<store>.migrating`; the rerun deletes it and starts over.
A crash later, or an error of step 7, leaves the names of the directories in between, or not yet on
the disk. **A migration that has not reported success is run again before anything else**; the rerun
completes the publication and prints `completed the interrupted publication of …`. Until then an open
fails with `store.ErrDataBeside` or `store.ErrMigrationUnfinished` and creates nothing.

The rerun publishes only a store that is complete, beside the very original it was made from. When it
finds something else, it changes nothing and says what to do: a program built with v0.19.0 that went on
with the old store, a store made by mistake in the gap, or copies under the names `<store>.migrating` and
`<store>.v2-backup`. **It asks you to move a directory away, never to delete one.** Compare it with the
migrated store before you delete it.

After a power failure soon after a migration, an open can fail once more with
`store.ErrMigrationUnfinished`, also when the migration had reported success. Run it again; nothing is
lost.

**Scratch files after a kill.** A run that is killed (SIGKILL, a power failure) leaves its folder
`gograph-migrate-<random>`, up to three times the size of the snapshot. In the default directory
`<store>.migrate-scratch` the next run that starts over deletes it; after the publication no run does, so
delete the directory by hand. In a directory given with `-scratch` no run ever deletes it, because it could
belong to another migration: delete it by hand when no migration uses the directory. No run reads the
files of another one.

### Output

On success the command prints two lines to standard output:

```
migrated <store> in <duration>: <n> nodes and <n> relationships from the snapshot, <n> tail transactions replayed; <n> relationships without a live endpoint dropped, <n> multi-typed relationships split into one per type (<n> added); backup <store>.v2-backup
the new store holds <n> nodes, <n> relationships (<n> without a type), <n> node labels, <n> node properties, <n> relationship properties, <n> constraints, <n> indexes
```

The second line is counted in the finished store, the tail included, before it is published. A node with
two labels counts as two node labels. [Verification](#verification) says how to compare it.

With `-accept-torn-tail`, and only when the log did end that way, a third line follows. It names the
log file, the offset of its end, the number of whole records before it and what cannot be read:

```
WARNING: the new store may lack the last commits of the old one: <file>: <reason> (offset <n>, after <n> whole records)…
```

The step log has the same text from step 1 on, so it is there also when the run is interrupted.

The node and relationship figures of the first line are the records the bulk build wrote, before
the tail replay. Step progress is logged to standard error (`log/slog` text).
On failure the command prints `gograph-migrate: <error>` to standard error and
exits with status 1.

## Errors

Every error below is a `migrate` sentinel; the printed message contains its
text, and `errors.Is` matches it.

| Error | Cause | Action |
|---|---|---|
| `ErrInvalidConfig` | `<store>` is not a directory. (A missing `-store` or an out-of-range `-memory-mib` is refused by the command before `migrate.Migrate` runs, with a plain message.) | Correct the command line. |
| `store.ErrUnsafeFile` | A name of the store, in `<store>` or in `snapshot/`, is a symbolic link, a named pipe or another special file; the message names it. v0.19.0 followed a link in the place of `wal.d/` or `snapshot/`. | Put the directory or the file itself in the place of the link, or mount it there; rerun. |
| `ErrNotFound` | `<store>` does not exist, or holds neither a snapshot nor a WAL. | Check the path. |
| `ErrAlreadyMigrated` | `<store>` already holds a paged store, and no migration of it is unfinished. | None; open it with `store.OpenCtx`. |
| `ErrStoreInTheWay` | A store in `<store>` or in `<store>.migrating` keeps the run from going on: two different stores, an old store that has changed since, or one that no migration is building. | Follow the message: it says which directory to move away. Keep it until you have compared it with the migrated store. |
| `ErrBackupExists` | `<store>.v2-backup` exists beside an old `<store>`. | Move the old backup away; rerun. |
| `ErrInconsistentLayout` | The directories do not fit together: the original is missing or has changed, or the migrated store is not complete. | Follow the message; in most cases, give the original the name `<store>` again and rerun. |
| `ErrStoreLocked` | Another process holds `<store>/wal.lock`. | Stop that process; rerun. |
| `ErrInsufficientSpace` | Free space below the [estimate](#disk-space). | Free space, or put `-scratch` on another filesystem. |
| `ErrSourceIncomplete` | A part of the store is missing; the message names it. | See [Incomplete stores](#incomplete-stores). |
| `ErrTornTail` | The log may lack its last records; the message names the file, the offset and the number of whole records before it. Always together with `ErrTailNotClean`. | See [Incomplete stores](#incomplete-stores). |
| `ErrTailNotClean` | The previous engine's recovery would classify the WAL tail as not clean: corruption, an undecodable committed op, an over-cap transaction, or a snapshot the log does not reach; or the log cannot be read. Wraps the stop reason. | Nothing is migrated; the tool offers no repair. |
| `ErrTailNeedsOldRecovery` | See [below](#tails-that-need-the-previous-engine). | Follow that procedure. |
| `ErrTailChanged` | The replay read a different tail than the gate scan: the source changed during the run. | Ensure nothing writes the store; rerun. |
| `ErrLogMismatch` | A transaction of the log cannot be applied to what the snapshot holds. The snapshot is damaged or belongs to another state of the store. | Nothing is migrated. Bring back a copy of the store whose snapshot and log belong together. |
| `ErrConstraintViolated` | The store holds data that one of its constraints forbids. The message names the constraint, and the node where it is known. | See [Data that violates a constraint](#data-that-violates-a-constraint). |
| `ErrLegacyMirrorConflict` | A legacy undirected edge holds different values in its two directions. | Nothing is migrated; the tool offers no repair. |
| `ErrTooManyIndexes` | The store has more indexes and UNIQUE constraints than the new one can hold. | See [Limits of the new store](#limits-of-the-new-store). |
| `ErrBudget` | A sort buffer, or the staged store's page cache, WAL buffer and replay headroom do not fit `-memory-mib`. | Raise `-memory-mib`. |
| `ErrSourceInvalid` | Content that cannot be carried over faithfully: a record the snapshot decoder skips, a duplicate node id, an unknown schema kind, a weight of the wrong width, a special file. | Nothing is migrated. |
| `ErrScratchCorrupt` | A scratch file did not read back as written. | Check the scratch device; rerun. |

Also returned: `snapshot.ErrCorrupted` (a snapshot component failing its
checksum), errors of `store/bulk`,
errors of the paged store, and context cancellation.

### Data that violates a constraint

v0.19.0 checked constraints only for Cypher statements. A program that wrote with
`store/txn` could store nodes that violate a `NOT NULL`, property-type or `UNIQUE`
constraint, and v0.19.0 opens such a store without an error. The new engine checks every
commit, so the tool refuses with `ErrConstraintViolated`, and the source stays as it is.

1. Find the nodes with v0.19.0, for a constraint on `(:L).p`. The error names one, and there
   can be more:

   | Constraint | Statement |
   |---|---|
   | `NOT NULL` | `MATCH (n:L) WHERE n.p IS NULL RETURN id(n), n` |
   | `UNIQUE` | `MATCH (n:L) WITH n.p AS v, collect(n) AS ns WHERE v IS NOT NULL AND size(ns) > 1 RETURN v, ns` |
   | a property type | `MATCH (n:L) WHERE n.p IS NOT NULL RETURN id(n), n.p`, and look at the values: v0.19.0 has no predicate for the type of a value |

2. Correct them with v0.19.0, in one of these ways:

   | To | Statement |
   |---|---|
   | give the missing property a value | `MATCH (n:L) WHERE n.p IS NULL SET n.p = 0` |
   | take the label from the nodes without it | `MATCH (n:L) WHERE n.p IS NULL REMOVE n:L` |
   | replace a value of the wrong type | `MATCH (n:L) WHERE n.p = 'x' SET n.p = 1` |
   | keep a value on one node only | `MATCH (n:L) WITH n.p AS v, collect(n) AS ns WHERE v IS NOT NULL AND size(ns) > 1 UNWIND ns[1..] AS n REMOVE n.p` |
   | give the constraint up | `DROP CONSTRAINT name` |

3. [Take a checkpoint](#tails-that-need-the-previous-engine) with v0.19.0, and migrate again.
   It is needed after every one of these corrections.

A node that violated a constraint for a time and was corrected by a later write can be
refused too, when both writes are in the log tail or the violation is in the snapshot. The
checkpoint alone is then enough: only the last state is left.

### Incomplete stores

**`ErrSourceIncomplete`: a part is certainly missing.** The tool refuses, with or without
`-accept-torn-tail`:

* a log without its first segment that no checkpoint removed, without any segment, or without its
  control file `wal.control`;
* a snapshot without `manifest.json`, without a component that every snapshot has, or with a
  component that the manifest does not name;
* a snapshot of v0.18.0 or v0.19.0 whose components hold another number of nodes or relationships
  than the manifest counts;
* a store whose last snapshot is in `snapshot.bak`: v0.19.0 was stopped while it published the next
  one. Open and close the store once with v0.19.0, which puts it back.

In the other cases bring the missing files back, from a copy of the store. A log that ends before the
position a checkpoint has read is refused too, with `ErrTailNotClean`.

**`ErrTornTail`: the end of the log may be missing.** The log ends inside a record, inside a
transaction, or without the empty segment that v0.19.0 keeps behind the last one. A crash leaves such
an end, and then nothing that was acknowledged is missing. The loss of acknowledged commits leaves the
same one, and nothing on disk tells them apart. So the tool refuses, and you decide:

* if the process that used the store was killed or the machine crashed, open and close the store once
  with v0.19.0, which recovers it, then migrate. That also cuts the end off for good, so keep a copy when
  you are not sure; or
* accept the end as it is with `-accept-torn-tail`; or
* bring back a copy of the store.

**What the tool cannot see:** a log cut exactly behind a commit record, and an imported snapshot
(`cmd/gograph-import`) that was removed whole before the first checkpoint. Such a store looks like one
that never held more. The same is true of `constraints.bin`, `indexdefs.bin` and `edgehandles.bin` (the
types and properties of the relationships) when the file **and** its name in the manifest are gone, and of
the nodes and relationships of a snapshot written before v0.18.0, whose counts are not compared. Compare
the counts of the summary with those of the old store ([Verification](#verification)).

### Tails that need the previous engine

Decision D641 (sprint 382): the tool no longer embeds the previous engine's
recovery. It refuses with `ErrTailNeedsOldRecovery` when the WAL tail holds at
least one committed transaction and one of these holds:

* the store is a legacy undirected store;
* the store is a legacy simple-graph store;
* the history was written before rmp #3138;
* the snapshot records no WAL redo position;
* the tail creates or drops a constraint;
* a record of the tail gives a relationship a second type, or a type to one that has another. Only the
  Go API could write it: `SetEdgeLabel` on a pair of nodes whose relationships all have
  other types, `SetEdgeLabelByHandle` with another type, or the removal of one of several
  relationships whose type `SetEdgeLabel` had set, after which v0.19.0 gave this type to another
  one of the pair. The same holds for the removals, types and new relationships of such pairs when the
  snapshot does not say how their types were set. The replay finds this, so the refusal comes
  after the build of the new store, which is discarded; the old store stays as it was.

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
2. Compare the second line of the summary with the counts of the old store, taken with v0.19.0 before
   the migration:

   | Count | Cypher |
   |---|---|
   | nodes | `MATCH (n) RETURN count(n)` |
   | relationships | `MATCH ()-[r]->() RETURN count(r)` |
   | relationships without a type | none in a store written through Cypher |
   | node labels | `MATCH (n) UNWIND labels(n) AS l RETURN count(l)` |
   | node properties | `MATCH (n) UNWIND keys(n) AS k RETURN count(k)` |
   | relationship properties | `MATCH ()-[r]->() UNWIND keys(r) AS k RETURN count(k)` |

   A relationship that the old store reported with several types is one relationship per type in the new
   one, each with all its properties; `split_added_rels` says how many were added.
3. Check that every expected constraint and index exists.
4. Run the application's own read checks. Do not rely on ids from before the
   migration, and do not keep new ones: they are used again after a deletion.
5. Delete `<store>.v2-backup` once the store is accepted.

### Store errors after migration

| Error | Meaning |
|---|---|
| `*store.LegacyFormatError` (`store.ErrLegacyFormat`) | The directory is still in the previous format. |
| `*store.UncommittedStoreError` (`store.ErrUncommittedStore`) | A creation that never committed. |
| `*store.DataBesideError` (`store.ErrDataBeside`) | There is no store in the directory, and `<store>.migrating` or `<store>.v2-backup` stands beside it: the migration or a rollback was interrupted. The message says what to do. |
| `store.ErrMigrationUnfinished` | The migration of this store has not reported success, or a power failure followed it. Run `gograph-migrate -store STORE` again. |
| `store.ErrCorruption` | A part of a committed store is missing; the message names it. Keep the directory. |
| `wal.ErrWALLocked` | Another process has the store open or is creating it. |
| `*store.UncleanPagedError` (`store.ErrUncleanRecovery`) | The paged WAL does not end cleanly. |

## Rollback

Before the backup is deleted, with no process using the store:

```bash
mv STORE STORE.migrated && mv STORE.v2-backup STORE
```

`STORE.migrated` must not exist before. Between the two renames there is no
`STORE`: when only the first was done, do the second before a program built
with v0.19.0 starts, because it would create an empty store. This release
refuses that with `store.ErrDataBeside`.

Do not open a migrated store with v0.19.0. It refuses it with `recovery did not
complete cleanly` and `wal: control file is corrupt`; the store is not damaged.
The restored directory opens only with v0.19.0; this release
refuses it with `store.ErrLegacyFormat`. Writes made to the migrated store are
not carried back.
