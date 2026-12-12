# Example 17 — Durable ledger: transactional log, checkpointing, and crash recovery

## What it demonstrates

The full durability path of GoGraph's paged store, driven by a financial
ledger: committing weighted transfers one transaction at a time while the
store's **background fuzzy checkpointer** writes dirty pages back to the data
files and reclaims the write-ahead log, and recovering the exact committed
ledger — every transfer with its **bit-exact amount** — after a close and a
reopen. The transfer amount is the durable **relationship weight**, stored
through the int64 weight encoding the store fixes at creation, and the
recovered amounts are verified individually through a `graph.View`.

The example ships **two** crash demonstrations. The default is an **in-process**
round trip (fast and deterministic, pinned by the regression test): it closes
the store and reopens it from disk. The `-real-crash` flag adds a **real
cross-process `kill -9`** demonstration: it re-execs this binary as a child,
commits a fixed number of fsynced transfers, then hard-kills the child with
`SIGKILL` **with the store open and a torn WAL frame in flight**, and the parent
proves recovery reconstructs exactly the durably-committed prefix — exercising
OS-level torn-frame handling the in-process round trip never touches.

## Domain / scenario

A financial **ledger** modelled as a directed property graph: accounts are
nodes, transfers are directed edges, and each transfer's amount (in integer
cents) is the edge weight.

```
(:ACCOUNT {id})                       // id is a 24-char hex string
(:ACCOUNT)-[transfer]->(:ACCOUNT)     // weight = amount in cents
```

A seeded generator produces `accounts` accounts and `transfers` distinct
directed transfers. The ledger is a **simple directed graph**: at most one
transfer per ordered `(src, dst)` pair and no self-loops. That keeps the
per-amount verification unambiguous — one relationship per pair means the
weight read for `(src, dst)` is exactly that transfer's amount. After recovery
the example runs a **double-entry reconciliation**: it reads every account's
recovered relationships and their weights through one `graph.View`
(`readLedger`), reconstructs each account's net position (inflows minus
outflows) from them, and checks it against the net position obtained by
replaying the plan, together with the store's relationship count. Because the
reconstruction reads the recovered relationships directly — not the plan's — it
would fail if a recovered relationship were spurious, duplicated, missing, or
attributed to the wrong endpoint. `ledger.debit_sum` (outflows per source)
and `ledger.credit_sum` (inflows per destination) are reported from that same
walk; for a balanced ledger both equal the sum of all committed amounts. No
redundant `amount` property is stored; the edge weight is the single source of
truth.

Each transfer is committed as its own transaction through the store's
`txn.Store`; each commit is durable (WAL fsync) before it returns. While the
transactions commit, the store's background checkpointer runs whenever the WAL
has grown past a small threshold and `-checkpoint-every` has elapsed. After the
last commit the example closes the store and reopens it from disk alone,
verifying that every transfer survived with its exact amount.

The store lives under a directory created with `os.MkdirTemp`, so the absolute
path differs on every run and is never asserted on.

### The ACID coordination

The paged engine's checkpointer is **fuzzy**: it runs beside committing
transactions without stopping them. Every page change is logged to the WAL
before the page is written back (WAL-first), so a checkpoint may write back a
page that holds an uncommitted change; recovery redoes the log from the
checkpoint's redo point and undoes every transaction without a `COMMIT` record,
so **Atomicity** holds whatever a checkpoint captured. The WAL below a
checkpoint's redo point is reclaimed only once every page it describes is on
disk, so no committed state is lost. The example therefore needs no lock of its
own around the checkpointer.

### The two crash modes

- **In-process (default).** `run` commits the whole ledger, closes the store,
  and reopens it from disk with `store.OpenPagedCtx`.
  It is fast and byte-deterministic, so the regression test pins it — but
  because nothing was interrupted mid-write, it never exercises the WAL reader's
  torn-frame path.
- **Real cross-process `kill -9` (`-real-crash`).** `runRealCrashDemo` re-execs
  this binary (`os.Args[0]`) as a **crash-child** in a separate OS process. The
  child opens the store, commits `-crash-committed` transfers — each its own
  fsynced transaction, so each is durable on return — then appends a **torn
  partial WAL frame** (a header declaring a payload it never writes) to model an
  interrupted next commit, and hard-kills itself with `SIGKILL` while the store
  is still open. The parent waits for the child to die, confirms it was killed
  by `SIGKILL`, scans the WAL it left (`wal.OpenLogWithOptions`; the reopen's
  WAL writer discards a benign torn final frame before recovery scans the log,
  so this scan is where the torn tail is observed), then reopens the data
  directory with `store.OpenPagedCtx` and
  asserts the ledger balances to **exactly the durably-committed prefix**: every
  committed transfer present with its bit-exact amount, the interrupted transfer
  absent, no spurious relationship conjured from the torn frame, and the benign
  torn tail detected and the reopen clean (`PagedOutcome.IsClean`) rather than
  rejected as corruption. Any lost
  committed transfer, resurrected uncommitted transfer, or accepted torn frame
  is surfaced as a `DURABILITY:` error carrying a deterministic repro recipe —
  it is treated as a module durability defect, never hidden. The path needs a
  self-directed `SIGKILL` and is a clean no-op on platforms that lack it.

## How to run

```sh
go run ./examples/17_transactional_log                                   # small deterministic default (in-process crash)
go run ./examples/17_transactional_log -accounts 50000 -transfers 2000000 -seed 7  # observable-scale run
go run ./examples/17_transactional_log -real-crash                       # real cross-process kill -9 crash + recovery
go run ./examples/17_transactional_log -real-crash -crash-committed 2000 -accounts 60 -seed 7  # larger crash workload
```

## Scale and flags

| Flag | Meaning | Default | Large value |
|---|---|---|---|
| `-accounts` | number of `ACCOUNT` nodes | `100` | `50000` |
| `-transfers` | number of distinct directed transfer edges | `600` | `2000000` |
| `-min-amount` | minimum transfer amount in cents (inclusive) | `100` | `100` |
| `-max-amount` | maximum transfer amount in cents (inclusive) | `1000000` | `1000000` |
| `-seed` | RNG seed (fixes the deterministic data shape) | `1` | any |
| `-checkpoint-every` | background checkpointer age threshold (once the WAL has grown, how often dirty pages are written back and the WAL reclaimed) | `5ms` | `50ms` |
| `-real-crash` | run the real cross-process `kill -9` crash + recovery demo instead of the in-process one | `false` | `true` |
| `-crash-committed` | real-crash demo: durably-committed transfers before the kill | `50` | `2000` |

`-crash-committed` applies only with `-real-crash`; the demo sizes its plan to
`crash-committed + 1` transfers (the extra one is the deterministic in-flight
transfer the crash interrupts) and requires that count not to exceed
`accounts*(accounts-1)`. The internal `-crash-child-dir` flag is set only by the
parent when it re-execs the child; it is not meant to be passed by hand.

`transfers` must not exceed `accounts*(accounts-1)`: a simple directed graph
with no self-loops has at most that many distinct ordered pairs. The default
commits one fsynced transaction per transfer, so it stays comfortably under the
60 s per-package short-test budget while still exercising the WAL, the
background checkpointer (about ten checkpoints at the default), and recovery for real.

## Expected output

The deterministic **facts** (bare lines) are reproducible for a fixed `-seed`.
The **telemetry** lines (prefixed `# `) — commit throughput, the checkpoint
count, the pages it flushed and the WAL it reclaimed, the data files'
footprint, and the recovery wall-clock and work —
vary per run and per machine and are never asserted. A representative run at
the default config:

```
config.accounts=100
config.transfers=600
config.amount=[100,1000000]
config.seed=1
nodes.accounts=100
edges.transfers=600
ledger.amount_sum=288773518
recovered.accounts=100
recovered.transfers=600
recovered.amount_sum=288773518
ledger.debit_sum=288773518
ledger.credit_sum=288773518
ledger.accounts_reconciled=1
ledger.conserved=true
# commit.elapsed=143.064ms           # telemetry — varies, never pinned
# commit.tx_rate=4194 tx/s            # telemetry — varies, never pinned
# checkpoint.count=10                 # telemetry — varies, never pinned
# checkpoint.pages_flushed=231        # telemetry — varies, never pinned
# checkpoint.wal_bytes_reclaimed=0 B  # telemetry — varies, never pinned
# disk.data_bytes=24.22 MiB           # telemetry — apparent size of the data files
# recovery.elapsed=5.17ms             # telemetry — varies, never pinned
# recovery.checkpoint_found=true      # telemetry — the reopen started at a checkpoint
# recovery.wal_records=9              # telemetry — WAL records redone from it
```

The **deterministic invariants** the regression test pins are the recovered
counts (`recovered.accounts`, `recovered.transfers`), the bit-exact recovered
amount sum (`recovered.amount_sum == ledger.amount_sum`), the double-entry
reconciliation (`ledger.accounts_reconciled=1` — each account's net position
reconstructed from the recovered graph equals the plan replay), and the
amount-conservation identity (`ledger.amount_sum` preserved, surfaced as
`ledger.conserved=true`). `ledger.debit_sum` and `ledger.credit_sum` are the
per-source and per-destination totals from that same read. `run` additionally
verifies every individual transfer's recovered weight before reporting these,
so a single corrupted amount fails the run. The checkpoint stats, the recovery
figures, and the temp path are volatile and are not asserted.

### Real cross-process crash (`-real-crash`)

The `-real-crash` demonstration reports a different set of facts — the durability
outcome across a real `SIGKILL`. A representative run
(`-real-crash -crash-committed 50`):

```
config.accounts=100
config.seed=1
crash.committed_before_kill=50
recovery.transfers_replayed=50
recovery.torn_tail_detected=1
recovery.balance_conserved=1
recovery.is_clean=1
# crash.child_termination=signal:killed   # telemetry — how the child died
# recovery.elapsed=6.021ms                 # telemetry — varies, never pinned
# recovery.wal_bytes_scanned=416.84 KiB    # telemetry — WAL from the redo point
# recovery.wal_records=684                 # telemetry — records scanned
# recovery.wal_commits=50                  # telemetry — COMMIT records among them
# recovery.losers=0                        # telemetry — transactions rolled back
```

The **deterministic invariants** here are `recovery.transfers_replayed` equalling
`crash.committed_before_kill` (every fsynced transfer recovered, no more),
`recovery.torn_tail_detected=1` (the interrupted frame was found at the WAL's
end), and both
`recovery.balance_conserved=1` and `recovery.is_clean=1`. The child's
termination, the recovery wall-clock and the WAL figures are telemetry.

## Evidence it collects

This is a persistence/recovery subject, so it reports the evidence from that row
of the taxonomy:

- **Commit throughput** — `# commit.tx_rate` (transactions per second; one
  fsynced transaction per transfer, so this measures the durable write path).
- **Checkpoint stats** — `# checkpoint.count` (background checkpoints during
  the commit stream), `# checkpoint.pages_flushed` (pages they wrote back),
  `# checkpoint.wal_bytes_reclaimed` (WAL reclaimed below their redo points),
  and `# disk.data_bytes` (the data files' apparent size).
- **Recovery wall-clock and work** — `# recovery.elapsed`, whether the reopen
  started at a checkpoint (`# recovery.checkpoint_found`), and the WAL records
  it redid from there (`# recovery.wal_records`).

When you scale it up (`-accounts 50000 -transfers 2000000`), watch how the
checkpoint count and flushed pages grow with the commit stream, how the data
files track the live ledger rather than the full WAL, and how recovery work is
bounded by the WAL tail since the previous checkpoint rather than by the whole
history.

The `-real-crash` mode adds **durability-under-crash** evidence: it recovers the
WAL after a genuine `SIGKILL` and reports the recovery wall-clock
(`# recovery.elapsed`) and the WAL bytes and records scanned from the redo
point (`# recovery.wal_bytes_scanned`, `# recovery.wal_records`), alongside the
deterministic all-or-nothing facts. Scale `-crash-committed` up to see recovery
work grow with the WAL written since the last checkpoint.

## Key APIs

- `store.OpenPagedCtx` (`store.Options` with `NewStringCodec` + `NewInt64WeightCodec`, `paged.Options` with `CheckpointInterval` and `CheckpointWALBytes`) — create, or reopen and recover, the paged ledger store; `Opened.PagedRecovery` reports `IsClean`, `CheckpointFound`, `Stats`, `Losers`, `RedoLSN` and `End`.
- `store/txn.Store.Begin` / `Tx.AddEdge` / `Tx.Commit` (`Opened.Store`) — the transactional write path; `AddEdge(src, dst, amount)` records the amount as the relationship weight, and each commit is a storage transaction made durable by a WAL fsync before it returns.
- `paged.Graph.Components().Checkpoint.Stats` — the background checkpointer's counters (`Checkpoints`, `PagesFlushed`, `WALReclaimedBytes`, `LastError`).
- `DB.CloseCtx` (embedded in `store.Opened`) — final checkpoint, then the WAL.
- `lpg.Graph.View` / `graph.View.Order` / `Size` / `Neighbours` — read the recovered accounts, relationships and amounts at one snapshot.
- `store/wal.OpenLogWithOptions` (`FrameVersion: wal.PagedVersion`) / `Log.Frames` / `Log.TailError` — scan the WAL the crashed child left and observe its torn tail (`wal.ErrTornFrame`).
- `store/wal.Magic` / `wal.PagedVersion` — the frame-header constants the `-real-crash` child uses to append a deliberately torn partial frame (see `appendTornFrame`).
- `os/exec.CommandContext` + `os.Args[0]` (`-real-crash`) — re-exec this binary as a crash-child that commits, tears, and `SIGKILL`s itself; `syscall.Kill(os.Getpid(), SIGKILL)` delivers the kill (see `selfkill_unix.go`).

## Further reading

- [`store/wal`](../../store/wal) — write-ahead log package documentation
- [`store/txn`](../../store/txn) — transactional store, node codecs, and weight codecs
- [`store/checkpoint`](../../store/checkpoint) — the paged engine's fuzzy checkpointer
- [`store/recovery`](../../store/recovery) — WAL-tail recovery of a paged store
- [Example 04 — persistence](../04_persistence) — the simpler save/reopen flow without a background checkpointer
- [Example 21 — typed recovery](../21_typed_recovery) — recovery with typed (non-string) node keys
- [Example 26 — social scale benchmark](../26_social_scale_bench) — the reference end state for the examples standard
- [docs/examples-standard.md](../../docs/examples-standard.md) — the standard every example follows
