# Running GoGraph in production

GoGraph is a library: your program owns the process, the store directory and the server. This page takes one program from
configuration to backup, monitoring and upgrade. The values are starting points for a host with 8 GiB of memory; the text
says how to change them. The reference pages are linked where they hold more.

## 1. Before you start

* **Platform:** Linux or macOS, amd64 or arm64 ([semver.md](semver.md#supported-platforms)).
* **Directory:** a local disk that keeps what `fsync` wrote. One process opens a store at a time. Use a directory on the
  disk, not its mount point; a symbolic link to the store directory is allowed, one inside it is not
  ([persistence.md §3](persistence.md#3-opening-a-store)).
* **Space:** the data, up to `UndoSpaceLimit` (8 GiB by default) of undo records, and the write-ahead log. A checkpoint
  starts when the log has grown by 256 MiB, and the log is longer while one runs. A backup needs its own space, on another
  disk.
* **Memory:** decide what the process may use and set the limits of §3. **Without them no statement is refused for the
  memory it holds**, and one large sort can end the process.

## 2. A complete server

The program opens a store and serves it over Bolt with TLS and a password. It has limits on memory and time, a health
check, metrics and a backup while it runs, and it closes the store when it gets `SIGTERM`.

```go
// Command graphd serves one GoGraph store over Bolt.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	create := flag.Bool("create", false, "create the store when there is none")
	flag.Parse()
	env := map[string]string{}
	for _, name := range []string{"GOGRAPH_STORE", "GOGRAPH_BACKUPS", "GOGRAPH_USER", "GOGRAPH_PASSWORD", "GOGRAPH_TLS_CERT", "GOGRAPH_TLS_KEY"} {
		if env[name] = os.Getenv(name); env[name] == "" {
			return fmt.Errorf("%s is not set", name)
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	// Before the store and the server: some gauges are set once, at their start.
	registry := metrics.NewPrometheusRegistry()
	metrics.SetBackend(registry)

	certs, err := server.NewCertReloader(env["GOGRAPH_TLS_CERT"], env["GOGRAPH_TLS_KEY"], func(err error) { log.Printf("certificate: %v", err) })
	if err != nil {
		return err
	}
	go certs.Watch(time.Minute, ctx.Done())
	tlsConfig := server.DefaultTLSConfig()
	tlsConfig.GetCertificate = certs.GetCertificate

	// OpenCtx creates a store where there is none. Here only -create may: a wrong path, a disk that
	// is not mounted or a restore that is not finished must stop the start, not serve an empty store.
	if err := store.CheckFormat(env["GOGRAPH_STORE"]); err != nil && !(*create && errors.Is(err, fs.ErrNotExist)) {
		return err
	}
	opened, err := store.OpenCtx(ctx, env["GOGRAPH_STORE"], store.Options[string, float64]{
		Codec:             txn.NewStringCodec(),
		WeightCodec:       txn.NewFloat64WeightCodec(),
		PageCacheBytes:    2 << 30,
		MemoryBudgetBytes: 5 << 30, // page cache, log buffer and statements together
	})
	if err != nil {
		return err
	}
	if tail := opened.PagedRecovery().DiscardedTail; tail != nil {
		log.Printf("the log ended with records that were never synced: %+v", *tail)
	}

	engine := cypher.NewEngineWithOptions(opened.Graph(), cypher.EngineOptions{
		Store:              opened.Store(),
		MaxStatementMemory: 512 << 20,
	})
	bolt, err := server.NewServer(engine, server.Options{
		Auth:                    server.BasicAuthHandler{Validate: server.ConstantTimeValidate(env["GOGRAPH_USER"], env["GOGRAPH_PASSWORD"])},
		TLSConfig:               tlsConfig,
		Closer:                  opened, // closed after the last connection has ended
		MaxConnections:          256,
		MaxOpenTxPerPrincipal:   64,
		MaxTxIdleTime:           time.Minute,
		DefaultTxTimeout:        5 * time.Minute,
		DefaultStatementTimeout: time.Minute,
		MaxStatementTimeout:     5 * time.Minute,
		ConnTimeout:             65 * time.Minute,
	})
	if err != nil {
		return errors.Join(err, opened.Close())
	}

	// The operator's own endpoint, for this host only.
	admin := http.NewServeMux()
	admin.Handle("GET /metrics", registry.Handler())
	admin.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		if err := opened.Health(); err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		}
	})
	admin.HandleFunc("POST /backup", func(w http.ResponseWriter, r *http.Request) {
		dir := filepath.Join(env["GOGRAPH_BACKUPS"], time.Now().UTC().Format("20060102T150405Z"))
		info, err := opened.BackupDir(r.Context(), dir, store.BackupOptions{BytesPerSec: 200 << 20})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprintf(w, "%s: %d bytes\n", dir, info.Bytes)
	})
	adminServer := &http.Server{Addr: "127.0.0.1:9090", Handler: admin, ReadHeaderTimeout: 5 * time.Second}

	served := make(chan error, 2)
	go func() {
		err := bolt.ListenAndServe(ctx, ":7687")
		if errors.Is(err, server.ErrServerClosed) { // the signal came first
			err = nil
		}
		served <- err
		stop()
	}()
	go func() {
		err := adminServer.ListenAndServe()
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		}
		served <- err
		stop()
	}()

	<-ctx.Done()
	end, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = errors.Join(adminServer.Shutdown(end), bolt.Shutdown(end))
	return errors.Join(err, <-served, <-served)
}
```

Build it, give it a certificate, and start it, the first time with `-create`:

```bash
go build -o graphd .
export GOGRAPH_STORE=/var/lib/gograph/store GOGRAPH_BACKUPS=/backup
export GOGRAPH_USER=neo4j GOGRAPH_PASSWORD='a long random password'
export GOGRAPH_TLS_CERT=/etc/gograph/cert.pem GOGRAPH_TLS_KEY=/etc/gograph/key.pem
GOMEMLIMIT=5GiB ./graphd -create   # only the first time; later: GOMEMLIMIT=5GiB ./graphd
```

**Leave `-create` out of the service definition.** With it the program creates an empty store when the directory is absent
or empty; without it that is an error. The backup directory must exist. The certificate needs a
`subjectAltName` with the name the clients use. The endpoint on port 9090 has no password, so it listens on the loopback
address only.

A program without Bolt uses the same store and engine options, and passes a `context.Context` with a deadline to every
call.

## 3. Limits

### Memory

| Setting | Default | Here | What it does |
|---|---|---|---|
| `store.Options.MemoryBudgetBytes` | 0: counts, refuses nothing | 5 GiB | one budget for page cache, log buffer and all statements |
| `store.Options.PageCacheBytes` | 1.2 × the data files, at most half of the budget or of the host's memory | 2 GiB | the page cache, outside the Go heap |
| `cypher.EngineOptions.MaxStatementMemory` | half of what the budget leaves; without a budget 0: counts, refuses nothing | 512 MiB | one statement |
| `cypher.EngineOptions.MemoryBudget` | 0: counts, refuses nothing | not set | all statements together, for a store without a budget; ignored with one |
| `GOMEMLIMIT` | none | 5 GiB | makes the garbage collector work harder near the limit; the default limits of the server follow it |

Choose them in this order:

1. Take the memory the process may use, for example 8 GiB.
2. Give the page cache what the data needs, at most about half.
3. Set `GOMEMLIMIT` to the rest, less 1 GiB for what neither counts.
4. Set `MemoryBudgetBytes` to the page cache plus about 60 % of `GOMEMLIMIT`.
5. Set `MaxStatementMemory` to what your largest statement needs. A statement above it fails with
   `cypher.ErrStatementMemoryExceeded` and the others go on.

The limits count what a statement holds. Garbage not yet collected comes on top: a `collect()` stopped by a limit of
256 MiB was measured with a heap of 1.0 GiB, without `GOMEMLIMIT`. That is why step 4 leaves room.

### Time and connections

All time limits below are off by default, except the first two.

| Setting | Default | Here | Ends |
|---|---|---|---|
| `AuthTimeout` | 30 s | default | a connection that has not logged in |
| `StallTimeout` | 15 min | default | a client that stops in the middle of a message, or stops reading |
| `MaxTxIdleTime` | 0: off | 1 min | a transaction whose client is silent. **Set it: one such transaction can stop every write** |
| `DefaultTxTimeout` | 0: off | 5 min | an explicit transaction, however busy, when the client names no limit |
| `DefaultStatementTimeout` | 0: off | 1 min | a statement outside a transaction, when the client names no limit |
| `MaxStatementTimeout` | 0: off | 5 min | lowers what a client asks for, for both |
| `ConnTimeout` | 0: off | 65 min | a silent connection. It also ends a longer statement; keep it above the `MaxConnectionLifetime` of the clients' pools (1 h in the Go driver) |
| `MaxConnections` | 1024 | 256 | further connections are closed at once |
| `MaxUnauthenticatedMessageBytes` | 16 KiB | default | a larger message of a client that has not logged in |
| `MaxInboundDecodeBytes` | one eighth of `GOMEMLIMIT`, or 1 GiB | default: 640 MiB | the memory of all messages together. A message of large texts passes up to five sixteenths of it, one of many small values much less; what can never fit is refused with a `ClientError` ([bolt.md](bolt.md)). For the 16 MiB that `MaxMessageBytes` admits, set 52 MiB or more |
| `MaxOpenTxPerPrincipal` | 2048 | 64 | further transactions of one user are refused |

The server does not limit connections per client address. Do that in front of it.

## 4. Errors a client must expect

| Error | Bolt code | What to do |
|---|---|---|
| `mvcc.ErrSerializationConflict` | `Neo.TransientError.…` | run the transaction again. The managed transactions of the drivers (`ExecuteWrite`) do |
| `store.ErrNoWriteSlot`, `undo.ErrUndoSpace`, `mvcc.ErrNoUndoStream`, `store.ErrDiskFull` | `Neo.TransientError.…` | run it again later; find the cause (§5, §7) |
| `cypher.ErrStatementMemoryExceeded`, `cypher.ErrStatementTooComplex` | see the table in [bolt.md](bolt.md#common-error-codes) | change the statement |
| `store.ErrStoreUnavailable` | `Neo.TransientError.General.DatabaseUnavailable` | the store has stopped; restart the program (§5) |
| `cypher.ErrCommitted` | `Neo.DatabaseError.Statement.ExecutionFailed` | the writes are stored: do not repeat them |
| `cypher.ErrCommitUnknown` | `Neo.DatabaseError.Transaction.TransactionCommitFailed` | the disk did not confirm the commit, and the store has stopped. Restart the program, then look for the writes before you repeat them |

A `TransientError` is sent only when nothing of the write is stored. What each answer says about a write is in
[bolt.md](bolt.md#what-a-client-may-conclude-about-a-write). A connection that ends before the answer leaves it open.

`CREATE INDEX` and `CREATE CONSTRAINT` wait until every transaction that was open before them has ended. Run them with a
deadline, at a quiet moment.

## 5. Health and monitoring

`GET /health` calls `Opened.Health`, which reads memory only.

| It returns | Do |
|---|---|
| nil | nothing |
| `store.ErrDegraded` | read the cause in the error; a background service fails and is tried again, or purge is slower than the writers for more than a minute |
| `store.ErrWritesRefused` | end the oldest transaction (`Server.Transactions`, `Server.TerminateTransaction`); reads still work |
| `store.ErrStoreUnavailable` | remove the cause it names, then restart the process. The next open recovers every acknowledged commit |
| `lpg.ErrClosed` | the store was closed |

Metrics have dots in GoGraph and underscores in Prometheus (`undo.purge.held_seconds` is `undo_purge_held_seconds`). The
thresholds are proposals to start with; adjust them to your load. [metrics.md](metrics.md) lists every metric.

| Metric | Alert when | Meaning |
|---|---|---|
| `undo.purge.held_seconds` | above 300 | one transaction stays open and holds history back |
| `lpg.mvcc.rings.entries` | above half of `lpg.mvcc.rings.capacity` | the same; writes stop when it is full |
| `undo.space.live_bytes` | above half of `UndoSpaceLimit` | the same, by size |
| `undo.purge.failing` | 1 for 1 min | purge meets an error |
| `store.checkpoint.paged.errors` | increases | a checkpoint failed; the log grows |
| `store.pagecache.write.errors`, `store.pagecache.checksum_failures` | increases | the disk fails. Restore a backup on another one |
| `store.pagecache.hit_ratio` | below 0.95 for long | the page cache is small for the load |
| `paged.admission.refused` | increases | open transactions hold every write slot |
| `cypher.memory.rejected.statement`, `cypher.memory.rejected.pool` | increases | statements meet a memory limit |
| `bolt.server.conn.rejected` | increases | `MaxConnections` is used up |
| `bolt.server.tx.idlereaped` | increases often | clients leave transactions open |
| `bolt.server.failures{classification="DatabaseError"}` | increases | the server failed, not the statement |
| `store.recovery.paged.tail_discarded` | increases at a start that no power failure or crash of the host preceded | check the store (§6) before it takes writes |

Watch the free space of the disk too. **When the disk of the data files is full**, writes fail with `store.ErrDiskFull`
and go on by themselves once there is space; a read can fail with it too, when its page is not in the page cache. When the log cannot grow, the store stops: free space, then restart.

**The log of the Bolt server holds data.** It logs a failed statement at ERROR with the text of its error. That text can
carry values of parameters and literals: the value of a UNIQUE violation, the text given to `date()`, `duration()` or
`datetime()`, the pattern of `=~`. It can also quote parts of the statement, literals included. Protect the log as you
protect the data: the same access and the same retention, also in every system it is sent to. Of many failures of one
kind it writes only a part ([bolt.md](bolt.md#limits-and-backpressure)): count them with the metrics, not with the lines of the log.

## 6. Backup, check and restore

**Back up** while the server runs, on a schedule:

```bash
curl -sSf -X POST http://127.0.0.1:9090/backup
```

It calls `Opened.BackupDir`, which writes to a new directory and returns once the copy is complete and synced. It reads at
most 200 MiB/s here. The log it needs is kept meanwhile, up to the size of the data files (`BackupOptions.MaxHeldBytes`);
above that the backup fails and the store goes on. **Never copy the directory of an open store with `cp` or a file backup
tool.**

**Check** each backup, on another machine if you can. `gograph-check` writes nothing to it:

```bash
go build -o gograph-check github.com/FlavioCFOliveira/GoGraph/cmd/gograph-check
./gograph-check verify -cross /backup/20261224T030000Z
```

It exits with 0 for a sound store, 1 for a damaged one and 2 when it could not run. It also judges a store
whose process was killed, with `-cross` too. A finding marked `(harmless)` does not change the answer: the backup is good.
Keep it. `stale-index-entry` is such a finding: a write that was rolled back while the disk was full left an entry in an
index. Queries reject it; [persistence.md §11](persistence.md#check-and-repair) says how to remove it.

**Restore** with the server stopped. Copy the backup beside the store, then rename. `store.restoring` and `store.damaged`
must not exist before:

```bash
cp -Rp /backup/20261224T030000Z /var/lib/gograph/store.restoring && sync &&
mv /var/lib/gograph/store /var/lib/gograph/store.damaged &&
mv /var/lib/gograph/store.restoring /var/lib/gograph/store && sync
```

When the store directory is a symbolic link, use the path of the directory that it leads to. Leave the second line out
when there is no store any more. Use the name `store.restoring`, the name of the store with
`.restoring`: while it stands there, no open creates an empty store in the place of a missing one. When the copy was
interrupted, delete `store.restoring` and begin again; when only a rename is missing, do the rename. Commits after the backup are not in it. Practise this before you need it.

**Without a backup**, a store with a damaged log can be cut at the damage with `gograph-check cut-log DIR NEW-DIR`. The
copy can lack acknowledged commits. Details: [persistence.md §11](persistence.md#11-backup-and-restore).

## 7. When writes fail

1. Ask `Opened.Health`: it names the bound that is used up, and for how long the oldest transaction has been open.
2. `Server.Transactions()` lists the open transactions, oldest first; end one with `Server.TerminateTransaction(id)`.
3. With a full disk, free space.
4. With a store that has stopped, keep the error, remove its cause and restart. When the open is refused, keep the
   directory and restore a backup beside it.

## 8. Upgrade from v0.19.0

The store has to be converted, offline, and the program needs changes.

1. Try it with a copy of the store first.
2. Stop the program, copy the store directory, and count nodes and relationships with v0.19.0.
3. `gograph-migrate -store STORE`. It keeps the original as `STORE.v2-backup` and prints the counts of the new store.
   When it was interrupted, run it again before anything else.
4. Compare the counts, start the new program, and take a backup.
5. To go back, put `STORE.v2-backup` in the place of the store and start the old program. Later commits are lost.

The steps, the refusals and what to do about them are in [migration-v1.md](migration-v1.md); the changes to the API are in
the [CHANGELOG](../CHANGELOG.md). Identifiers from `id()` change.

## 9. Known limits

| Limit | Value | Source |
|---|---|---|
| Processes per store | 1; there is no read-only open | [persistence.md §3](persistence.md#3-opening-a-store) |
| Replication, clustering | none; a backup is the only second copy | no package implements it |
| Isolation | snapshot isolation: write skew is possible, except on UNIQUE values | [isolation-design.md](isolation-design.md) |
| Write transactions at one time | 256 (`paged.Options.Streams`), fewer with a small budget; more wait, and fail after 5 s in which none ended | [persistence.md §5.2](persistence.md#52-admission) |
| Write transactions behind the oldest open one | 65,536, then writes fail | [persistence.md §5.5](persistence.md#55-undo-space-and-retention) |
| Undo records | 8 GiB (`UndoSpaceLimit`); one transaction 2 GiB (`MaxTxUndoBytes`) | [persistence.md §3.1](persistence.md#31-options) |
| Changes of one transaction | bounded by its undo records and by the counters it changes; do a large delete in parts | [operations-larger-than-ram.md](operations-larger-than-ram.md#per-transaction-limits) |
| Text of a statement | 1 MiB; 20,000 steps; 2,000 levels of an expression | [cypher.md](cypher.md#statement-size) |
| Result of a statement | 10,000,000 rows, 1 GiB | [cypher.md](cypher.md#resource-budgets) |
| Labels of one node | 65,535; more than 32 cost the planner its exact counts | [cypher.md](cypher.md#nodes-with-more-than-32-labels) |
| Label, type, property name | 65,535 bytes | [bolt.md](bolt.md#common-error-codes) |
| Constraints and indexes | one label and one property; no relationship constraints; 4,080 indexes and UNIQUE constraints together | [cypher.md](cypher.md) |
| Names in a schema statement | shorter than the names of data | [cypher.md](cypher.md#create-index) |
| Values and messages over Bolt | bounded in nesting and in size, more tightly before the login | [bolt.md](bolt.md) |
| Import and export files | bounded for one line, element or record | [io.md](io.md#bounds) |
| Users | one check of name and password; no roles | [bolt.md](bolt.md) |
| Encryption of the files | none; use an encrypted disk | no package implements it |
| Platforms | Windows and 32-bit systems are not supported | [semver.md](semver.md#supported-platforms) |

Before you go live, read the checklist in [SECURITY.md](../SECURITY.md#checklist-for-production).

---

*Last reviewed: 2026-12-29 against commit `da50eb08`: the row on `MaxInboundDecodeBytes`; at `b146f72d` the whole text was read again; the program, the backup, the check of a backup and of a killed store, and the restore, also through a symbolic link, were run again; the errors of §4 were compared with `bolt/server`. The migration and the table of §9 were last checked at `b581f3d6`. The thresholds of §5 are proposals and were not measured.*
