# Example 04 — Persistence and recovery

## What it demonstrates

The full GoGraph durability path on a real directory, at a configurable,
reproducible scale: build a seeded graph entirely through **committed
transactions on a paged store** (`store.OpenPaged`: data files of 16 KiB
pages, a bounded page cache and a write-ahead log), **close** it (the final
checkpoint writes every dirty page back and logs a checkpoint record), then
**reopen** it from disk — recovery redoes the WAL tail after the checkpoint
without loading the graph into memory — proving that node and edge topology,
labels, and typed properties all survive a restart.

It also demonstrates **Atomicity on the abort path deliberately**: just before
the close, two extra transactions run on the same store — a committed
"survivor" publication and a "phantom" publication that is intentionally
**rolled back** because its release declares a `DEPENDS_ON` its own owning
package (a self-dependency the supply-chain invariant forbids). After the reopen
the recovered graph must equal the pre-transaction state exactly: the survivor
is present, none of the phantom's nodes/edges/labels/properties are, and the
retained WAL holds **not one byte** of the aborted transaction.

Atomicity of the committed path is proved **on the recovered data**: the example
keeps its own record (the *oracle*) of every write each acknowledged transaction
made, and after the reopen checks that every transaction is **wholly present**
— labels, typed properties, typed edges and edge properties, with their values
— and none partial or lost. The all-or-nothing guarantee is asserted, not
assumed: a partial or lost transaction, or a rolled-back mutation that survived,
is surfaced as a fatal error.

## Domain / scenario

A software-supply-chain graph, the kind a package registry maintains:

```
(:Package {name, language, downloads})
(:Release {coord, version, published})
(:Package)-[:PUBLISHED  {weight}]->(:Release)
(:Release)-[:DEPENDS_ON {constraint, weight}]->(:Package)
```

A seeded generator (`math/rand` from `-seed`) creates `-packages` packages,
each owning exactly one release (`coord = name@version`), and gives every
release a random number of `DEPENDS_ON` edges — in `[-deps-min, -deps-max]` —
to other packages. Every node carries typed properties of three kinds (string
`name`/`coord`, int64 `downloads`, timestamp `published`), and every edge
carries a durable int64 weight plus, for `DEPENDS_ON`, a semver `constraint`
string. Fixing `-seed` fixes the data shape — and therefore the recovered
counts and sampled values — exactly.

Every mutation is written **inside a committed transaction**: a `store/txn`
transaction buffers its ops and applies them at commit as one storage
transaction, whose page changes are logged to the WAL and made durable before
`Commit` returns; recovery redoes the changes whose pages were not yet written
back, starting at the last checkpoint. The store is written
under a directory created with `os.MkdirTemp`, so its absolute path differs on
every run; that path is deliberately kept out of stdout, so the deterministic
report below is stable.

### The atomic-rollback contrast

Two fixed publications run on the same store just before the close:

- **Survivor** (`hotfix-security-pkg@2.0.0`) — a well-formed publication that
  legitimately depends on an existing package. It is **committed** and must be
  present after the reopen.
- **Phantom** (`phantom-rogue-pkg@9.9.9`) — a full publication (Package and
  Release nodes with labels and typed properties, a `PUBLISHED` edge, and a
  `DEPENDS_ON` edge) whose release declares a dependency on its own owning
  package. That self-dependency violates the supply-chain invariant, so the
  whole transaction is **aborted with `Tx.Rollback`** instead of committed.

Both publications go through the same builder and differ only in whether the
caller calls `Commit` or `Rollback`, so the recovered graph is a clean A/B proof
of Atomicity: the committed one survives, the rolled-back one leaves no trace —
in the graph or in the WAL. The pre-transaction baseline is read from the store
at one snapshot right after the survivor commit and before the phantom
transaction, and the recovered store is required to match it exactly (node,
relationship, label, and node-property counts; the properties are counted by a
scan of every node).

## How to run

```sh
go run ./examples/04_persistence                       # small deterministic default
go run ./examples/04_persistence -packages 200000 -seed 7  # observable-scale run
```

## Scale and flags

| Flag | Meaning | Default | Large |
|---|---|---|---|
| `-packages` | number of `Package` nodes (each owns one `Release`) | `300` | `200000` |
| `-deps-min` | minimum `DEPENDS_ON` out-degree per release | `2` | `2` |
| `-deps-max` | maximum `DEPENDS_ON` out-degree per release | `6` | `20` |
| `-batch` | packages processed between context-cancellation checks | `50` | `500` |
| `-seed` | RNG seed (fixes the data shape) | `1` | any |

The default is intentionally modest because persistence I/O is the slow part:
it persists, checkpoints and recovers in well under a second, keeping `go test`
inside the short-layer 60 s package budget. The large run is where the
persistence cost — commit throughput, on-disk bytes, recovery wall-clock —
becomes observable.

## Expected output

The deterministic **fact** lines at the default config (`-packages 300
-seed 1`):

```
config.packages=300
config.deps=[2,6]
config.batch=50
config.seed=1
nodes.packages=300
nodes.releases=300
edges.published=300
edges.depends_on=1221
survivor.committed=1
rollback.ops_attempted=13
wal.markers_within_commits=1
wal.phantom_frames=0
recovered.nodes=602
recovered.edges=1523
recovered.labels=2
recovered.checkpoint_found=true
recovered.sample_name=lib-server-0
recovered.sample_downloads=24941318
recovered.sample_coord=lib-server-0@3.19.1
recovered.sample_published=2021-04-18
oracle.tx_whole=300
oracle.tx_partial=0
oracle.tx_absent=0
oracle.counts_match=1
rollback.applied_after_reopen=0
state.matches_pre_tx=1
survivor.present=1
```

The genesis facts (`nodes.*`, `edges.*`) count the seeded build only; the
committed survivor adds its two nodes and two edges to `recovered.nodes`
(`600 → 602`) and `recovered.edges` (`1521 → 1523`). The atomicity facts read:
`rollback.ops_attempted=13` (mutations the aborted phantom buffered),
`wal.markers_within_commits=1` (the retained WAL holds no more `COMMIT` records
than committed transactions), `wal.phantom_frames=0` (the aborted transaction
left not one byte in the WAL), `oracle.tx_whole=300` with `oracle.tx_partial=0`
and `oracle.tx_absent=0` (every acknowledged transaction recovered whole),
`oracle.counts_match=1` (the recovered totals equal the genesis build plus the
survivor), `rollback.applied_after_reopen=0` (none of its
entities survived), `state.matches_pre_tx=1` (the recovered graph equals the
pre-transaction baseline), and `survivor.present=1` (the committed contrast
survived).

Interleaved with these, the example prints volatile **telemetry** lines
prefixed with `# `, for example:

```
# commit.elapsed=160ms
# commit.tx_rate=1886 tx/s
# disk.wal_bytes=4.50 MiB
# disk.data_bytes=24.33 MiB
# recovery.elapsed=10.898ms
# recovery.wal_records=20
# mem.heap_after=20.28 MiB
```

The telemetry varies per run and per machine (timings, throughput, on-disk
bytes and heap), and the temp path it persists to is never printed — so only
the bare fact lines are pinned by the regression test.

## Evidence it collects

For the persistence / recovery subject (per the examples standard taxonomy):

- **Commit throughput** — `# commit.tx_rate` (tx/s) and `# commit.edge_rate`
  (edges/s) over the write phase (each commit fsyncs the WAL).
- **On-disk footprint** — `# disk.wal_bytes` (WAL segments and control file),
  `# disk.data_bytes` (the paged data files), and `# disk.bytes_per_edge`. The
  figures are apparent file sizes: data files and WAL segments are allocated in
  large units, so at the small default the fixed allocation dominates the
  per-edge figure.
- **Recovery wall-clock and work** — `# recovery.elapsed`, with the WAL records
  scanned from the checkpoint's redo position (`# recovery.wal_records`), the
  `COMMIT` records among them, the redo blocks applied and skipped, and the
  loser transactions rolled back (`# recovery.losers`).
- **Live heap before vs after the reopen** — `# mem.heap_before`,
  `# mem.heap_after`, `# mem.heap_growth` (each after a forced GC, so they
  reflect reachable bytes). The reopen does not load the graph: its pages are
  read on demand through the off-heap page cache.
- **Atomicity of every acknowledged transaction** — `oracle.tx_whole`,
  `oracle.tx_partial`, `oracle.tx_absent` and `oracle.counts_match`: the
  recovered graph checked against the example's own record of each
  transaction's writes.
- **Atomicity on the abort path** — `rollback.ops_attempted`,
  `wal.markers_within_commits`, `wal.phantom_frames`,
  `rollback.applied_after_reopen`, `state.matches_pre_tx`, and the `survivor.*`
  contrast facts: a correctness/reliability check, not a performance one, that
  the durability path preserves all-or-nothing when a transaction is rolled
  back.
- **WAL retention** — `# wal.commit_markers` (the `COMMIT` records still in the
  retained WAL) and `# wal.retired_segments` (segments a checkpoint retired).
  Both are telemetry: a background checkpoint fires on WAL growth
  (`paged.Options.CheckpointWALBytes`, 256 MiB by default) or on age, and
  retires the segments before its redo position with their `COMMIT` records.
  At `-packages 200000` the WAL outgrows the trigger, so the count of retained
  `COMMIT` records is far below the number of commits; this is why atomicity
  is proved on the recovered data, not by counting WAL records.

When you scale `-packages` up, watch how on-disk bytes grow against the
recovered node/edge counts while recovery wall-clock stays bounded by the WAL
tail after the last checkpoint (`recovery.wal_records`), not by the store's
size. The atomicity facts stay constant (`0`/`1`, `13`, and
`oracle.tx_whole=packages`) at every scale — they are invariants, not
measurements.

## Key APIs

- `store.OpenPaged` (`store.OpenPagedCtx`) — create the paged store in an
  empty directory, or reopen and recover an existing one; `Opened.Store`,
  `Opened.Graph`, `Opened.Paged` and `Opened.PagedRecovery` expose the
  transactional store, the `*lpg.Graph` façade, the store-backed graph and the
  recovery outcome (`IsClean`, `CheckpointFound`, `Stats`, `Losers`).
- `store/txn.Store.Begin` / `Tx.Commit` — buffer a transaction's ops and apply
  them at commit as one storage transaction, durable before `Commit` returns.
- `store/txn.Tx.Rollback` — abort a buffered transaction; it discards the
  buffered ops before any storage transaction begins, so an aborted transaction
  writes neither a page change nor a `COMMIT` record (the atomicity demo relies
  on exactly this).
- `store/txn.Tx.SetNodeLabel` / `AddEdge` + `SetEdgeLabel` / `SetNodeProperty` /
  `SetEdgeProperty` — record labels, typed relationships (the commit folds
  `AddEdge` and `SetEdgeLabel` into one relationship created with its type) and
  typed properties.
- `DB.CloseCtx` (embedded in `store.Opened`) — the store's shutdown: final
  checkpoint, then the WAL.
- `store/wal.OpenLogWithOptions` (`FrameVersion: wal.PagedVersion`) /
  `Log.Frames` + `wal.DecodeRecord` — read the closed, retained WAL back frame
  by frame: no frame may carry the aborted transaction's bytes, and the
  `wal.RecCommit` records must not outnumber the committed transactions.
- `paged.Graph.BeginRead` / `PagedView` / `ReadView.Order` / `Size` /
  `LabelsInUse` / `NodeIDOf` / `RelsBetween`, and `kernel.NodeCursor` with
  `kernel.PropertyCursor` — read the store's shape at one snapshot.
- `lpg.Graph.NodeLabelsCtx` / `NodePropertyCtx` / `EdgePropertyCtx` /
  `HasEdge` — the error-returning readers of the recovered values.

## Further reading

- [`store`](../../store) — the paged store's open, close and format gate
- [`store/wal`](../../store/wal) — write-ahead log package documentation
- [`store/recovery`](../../store/recovery) — WAL-tail recovery of a paged store
- [docs/storage-format-v1.md](../../docs/storage-format-v1.md) — the paged storage format
- [Example 21 — typed recovery](../21_typed_recovery) — a deeper look at typed-property recovery
- [Example 26 — social scale bench](../26_social_scale_bench) — the reference seeded, scale-parametrised example
- [docs/persistence.md](../../docs/persistence.md) — the persistence and recovery design note
- [docs/examples-standard.md](../../docs/examples-standard.md) — the examples standard this example follows
```
