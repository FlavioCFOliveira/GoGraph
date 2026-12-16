# Metrics Inventory

This document indexes the observability metrics exported by GoGraph's
public blocking APIs. It is the companion to the `internal/metrics`
package and the CLAUDE.md mandate on "latency histograms on every
public blocking API".

> **Correction (2026-09-08): this inventory is partial, and the shortfall
> is one-directional.** It used to claim to enumerate *every* metric, and
> it does not. Counted from the non-test sources of the module proper
> (excluding `bench/`, `examples/` and `cmd/`), the module emits **555
> distinct metric names**, which collapse to **390 families** once the
> paired `.errors` siblings described below are folded in. The tables in
> this document name **211** of those families — 206 before this
> correction, plus the five added by it — so **179 families remain
> undocumented here**. At least 78 of the absent families are latency
> observations taken with `metrics.Time`; the remainder are counters and
> gauges.
>
> Nothing documented here is stale: every table row corresponds to a name
> the current tree still emits. The five rows whose names carry `<…>` or
> `{…}` placeholders are the documented forms of names composed at
> runtime, and they match by expansion rather than literally.
>
> Enumerating the remaining 179 families is out of scope for this
> correction. Treat the tables below as an index of the metrics that have
> been reviewed and described, not as the complete emission surface; read
> the emission surface from the source.

> **Addendum (2026-09-17, `v0.15.0`).** The `cypher.csr_pair_cache` family —
> six counters, two of them added in `v0.15.0` — is now documented below.
> **The four figures in the correction above were NOT re-derived**, and this
> addendum deliberately does not adjust them. A scan of literal metric-name
> arguments over the same file set at this release's commit counts **527
> distinct names collapsing to 362 families**, which does not reproduce the
> 555/390 recorded above; the two counts were taken by different methods and
> the discrepancy has not been attributed. Read the emission surface from the
> source, exactly as the correction says, and treat every count on this page —
> the ones above and this one — as needing re-derivation before it is quoted.

The metrics are emitted through the [`metrics.Backend`][pubmetrics]
interface, exposed by the public `github.com/FlavioCFOliveira/GoGraph/metrics`
package. The default backend is a no-op; the cost of an
unconfigured metric site is two atomic loads and one `time.Now()`
pair (~50ns per call site). Installing a `Backend` via
`metrics.SetBackend` activates dispatch. A Prometheus-compatible
backend lives outside the dependency graph: any consumer that
implements the `Backend` interface can wire GoGraph into its own
`prometheus.Registry` without forcing `prometheus/client_golang`
into the module graph.

[pubmetrics]: https://pkg.go.dev/github.com/FlavioCFOliveira/GoGraph/metrics

## Naming convention

Every metric name follows the schema

    <package-path>.<ExportedSymbol>[.errors]

where:

* `<package-path>` is the dotted module path, all lower-case
  (`search`, `search.centrality`, `search.flow`, `store.wal`,
  `graph.io.csv`, ...). It uses dots — never slashes — so the names
  remain valid as Prometheus / OpenMetrics labels.
* `<ExportedSymbol>` is the exact name of the public Go function or
  method that the metric instruments, preserving its original case
  (`Dijkstra`, `BFSCtx`, `WriteCtx`, `AppendCtx`, ...).
* The optional `.errors` suffix indicates a counter that counts
  occurrences of error-returning paths in that symbol. Latency
  observations (the bare `<package>.<Symbol>` form) double as call
  counters when the backend exposes histogram counts; no separate
  `.calls` counter is exported.

For paired `Foo` / `FooCtx` entry points (where `Foo` delegates to
`FooCtx`), both names fire once per call. This is intentional: the
top-level entry that the caller used is the one that appears in
their request span, and it carries any added overhead unique to
that wrapper. The two latency series remain comparable because the
underlying work is the same.

### Labelled series

A bounded dimension of one event is carried as a **label**, not in the name
(rmp #2201): `cypher.query.completed{api="run"}`, not
`cypher.query.completed.run`. Label sets are built once at package
initialisation from closed value sets fixed in code, so a labelled emission
allocates nothing and the number of series a family can produce is bounded by
construction; no label value is ever taken from request data.

A backend opts into labelled series by implementing `metrics.LabelledBackend`
(`IncCounterLabelled`, `ObserveLatencyLabelled`, `SetGaugeLabelled`); the
bundled Prometheus registry does. A backend that implements only `Backend`
receives every labelled emission under the bare family name: counter deltas and
latency samples aggregate across label values, and a labelled gauge is
last-writer-wins.

Series published before labels existed keep their name-encoded dimensions
(`bolt.server.HandleMessage.message.<type>`, `lpg.mvcc.conflicts.store.<store>`,
`lpg.mvcc.chain_depth.bucket.<n>`): renaming a published series is an observable
change and has not been made.

## Latency overhead

Every wired call site pays a constant per-call cost determined by
the active backend:

* **No-op backend (default)**: two atomic-pointer loads + one
  `time.Now` pair, ~50ns on Apple M4 — the
  `bench/comparison.BenchmarkComparison_Dijkstra` headline benchmark
  shows <1% regression versus the pre-wire baseline.
* **Counting backend (testing, see `internal/metrics/wireup_test.go`)**:
  one mutex acquire + one map insertion or counter add per event.
  Used by the smoke test to assert metric names; not intended for
  production use.
* **Prometheus backend (in-tree, `metrics.NewPrometheusRegistry`)**:
  measured against the no-op default on the same operation mix
  (a counter every operation, a latency observation on one in four,
  a gauge on one in sixteen), Apple M4, Go 1.27.1, by
  `BenchmarkEmit` / `BenchmarkEmitParallel` in
  `internal/metrics/emit_backend_bench_test.go`:

  | goroutines | no-op | Prometheus | enabled cost |
  |---|---|---|---|
  | 1 | 4.28 ns/op | 16.5 ns/op | +12.2 ns/op (3.9x) |
  | 8 | 0.83 ns/op | 4.34 ns/op | +3.5 ns/op (5.2x) |
  | 64 | 0.70 ns/op | 4.13 ns/op | +3.4 ns/op (5.9x) |

  Enabling the backend therefore costs roughly 12 ns per emission on
  one goroutine, and the cost per emission FALLS as goroutines are
  added because emission scales with the cores. Reproduce with:

  ```
  go test -run='^$' -bench=BenchmarkEmit -benchmem -cpu=1,8,64 -count=6 ./internal/metrics/
  ```

  A consumer that wires its own backend instead pays whatever that
  implementation costs; the numbers above describe the in-tree one.

### Emission under concurrency

A counter is one atomic word, so several goroutines incrementing the
same series would serialise on one cache line — and did: before
rmp #2698 the in-tree registry ran 47.6 ns/op at 8 goroutines against
8.35 ns/op at one, a SCALING of 0.18x, meaning adding cores made
emission slower in absolute terms. That is a defect against the
extreme-concurrency mandate rather than a tuning opportunity.

A series now grows per-core accumulators the first time two goroutines
are observed emitting to it concurrently, and is summed at scrape time.
The measured effect on `BenchmarkIncCounterParallel` is 47.6 -> 1.70 ns/op
at 8 goroutines and 50.2 -> 1.76 ns/op at 64, against a cost of
+13% on the uncontended single-goroutine path (8.35 -> 9.46 ns/op).

Nothing about the exposition changes: the same names, labels, types and
values are produced whether or not a series has been promoted, which
`TestExposition_IdenticalWhetherPromoted` asserts byte-for-byte.

The memory is paid only by series that are actually contended. Each
promoted series costs 4 KiB; the unconditional cost is one pointer per
series, 3,920 bytes across the module's full cardinality of 268 counters
and 222 histograms. See `internal/metrics/prometheus/striped.go` for the
design and `footprint_test.go` for the measurement.

The instrumentation is intentionally confined to the public entry
point of each blocking operation. Inner hot loops (heap-pop, BFS
neighbour scan, CSR edge walk) are NOT instrumented: a per-edge or
per-pop call to `metrics.Time` would dominate the algorithm's own
work and is explicitly forbidden by the wire-up guidelines.

## Metric inventory

The reviewed latency observations are grouped below by package; see the
correction at the top of this document for what the grouping does **not**
cover. Every entry has, in addition, a paired `.errors` counter that
increments once per failing path (a returned non-nil `error` or a
cancellation-driven return). The `.errors` counter is omitted for
functions whose only outcome is non-error (e.g. `search.BFS` with no
return value).

### `search`

| Metric                                     | Description                                                          |
| ------------------------------------------ | -------------------------------------------------------------------- |
| `search.AStar`                             | A* shortest-path entry without context.                              |
| `search.AStarCtx`                          | A* shortest-path entry with context.                                 |
| `search.AStarInto`                         | Zero-allocation A* primitive into caller-provided scratch.           |
| `search.BellmanFord`                       | Bellman-Ford single-source shortest paths.                           |
| `search.BellmanFordCtx`                    | Bellman-Ford with context (SPFA inside).                             |
| `search.BellmanFordInto`                   | Zero-allocation Bellman-Ford primitive.                              |
| `search.BFS`                               | Breadth-first traversal entry without context.                       |
| `search.BFSCtx`                            | Breadth-first traversal with context.                                |
| `search.BFSDirectionOpt`                   | Direction-optimising BFS (Beamer 2012).                              |
| `search.BiBFS`                             | Bidirectional BFS shortest-path entry.                               |
| `search.BiBFSCtx`                          | Bidirectional BFS with context.                                      |
| `search.BiBFSOn`                           | BiBFS with caller-provided reverse CSR.                              |
| `search.BiBFSOnCtx`                        | BiBFS with reverse CSR and context.                                  |
| `search.BidirectionalDijkstra`             | Bidirectional Dijkstra point-to-point query.                         |
| `search.BidirectionalDijkstraOn`           | Bidirectional Dijkstra with caller-provided reverse CSR.             |
| `search.BidirectionalDijkstraOnCtx`        | Bidirectional Dijkstra core with reverse CSR and context.            |
| `search.CountTriangles`                    | Total and per-node triangle count.                                   |
| `search.CountTrianglesCtx`                 | Triangle count with context.                                         |
| `search.DFS`                               | Depth-first traversal entry without context.                         |
| `search.DFSCtx`                            | Depth-first traversal with context.                                  |
| `search.Diameter`                          | 2-sweep + iFUB diameter estimate.                                    |
| `search.DiameterCtx`                       | Diameter estimate with context.                                      |
| `search.Dijkstra`                          | Single-source Dijkstra entry without context.                        |
| `search.DijkstraCtx`                       | Single-source Dijkstra with context.                                 |
| `search.DijkstraInto`                      | Zero-allocation Dijkstra primitive.                                  |
| `search.DijkstraAPSP`                      | All-pairs Dijkstra (V * Dijkstra).                                   |
| `search.DijkstraAPSPCtx`                   | All-pairs Dijkstra with context.                                     |
| `search.JohnsonAPSP`                       | Johnson APSP (Bellman-Ford reweight + per-source Dijkstra).          |
| `search.JohnsonAPSPCtx`                    | Johnson APSP with context.                                           |
| `search.KShortestPathsLoopless`            | Best-first loopless k-shortest paths.                                |
| `search.KShortestPathsLooplessCtx`         | Best-first loopless k-shortest paths with context.                   |
| `search.EppsteinKShortest`                 | Deprecated alias for `search.KShortestPathsLoopless`.                |
| `search.EppsteinKShortestCtx`              | Deprecated alias for `search.KShortestPathsLooplessCtx`.             |
| `search.FloydWarshall`                     | All-pairs shortest paths (O(V^3)).                                   |
| `search.FloydWarshallCtx`                  | Floyd-Warshall with context.                                         |
| `search.Hierholzer`                        | Directed Eulerian circuit/path.                                      |
| `search.HierholzerCtx`                     | Directed Eulerian circuit/path with context.                         |
| `search.HierholzerUndirected`              | Undirected Eulerian circuit/path.                                    |
| `search.HierholzerUndirectedCtx`           | Undirected Eulerian circuit/path with context.                       |
| `search.HopcroftKarp`                      | Bipartite maximum-cardinality matching.                              |
| `search.HopcroftKarpCtx`                   | Bipartite matching with context.                                     |
| `search.HopcroftTarjanBCC`                 | Biconnected components + bridges + articulation points.              |
| `search.HopcroftTarjanBCCCtx`              | Hopcroft-Tarjan BCC with context.                                    |
| `search.Hungarian`                         | Rectangular assignment (Jonker-Volgenant).                           |
| `search.HungarianCtx`                      | Hungarian assignment with context.                                   |
| `search.KCore`                             | Coreness number per vertex.                                          |
| `search.KCoreCtx`                          | K-core decomposition with context.                                   |
| `search.KruskalMST`                        | Kruskal minimum spanning tree.                                       |
| `search.KruskalMSTCtx`                     | Kruskal MST with context.                                            |
| `search.PrimMST`                           | Prim minimum spanning tree.                                          |
| `search.PrimMSTCtx`                        | Prim MST with context.                                               |
| `search.TarjanSCC`                         | Tarjan strongly connected components.                                |
| `search.TarjanSCCCtx`                      | Tarjan SCC with context.                                             |
| `search.TopologicalSort`                   | Kahn topological sort.                                               |
| `search.TopologicalSortCtx`                | Topological sort with context.                                       |
| `search.TransitiveClosure`                 | Warshall bitset transitive closure.                                  |
| `search.TransitiveClosureCtx`              | Transitive closure with context.                                     |
| `search.WCC`                               | Weakly connected components (Union-Find).                            |
| `search.WCCCtx`                            | WCC with context.                                                    |
| `search.YenKShortest`                      | Yen k-shortest loopless paths.                                       |
| `search.YenKShortestCtx`                   | Yen k-shortest paths with context.                                   |

### `search/centrality`

| Metric                                                | Description                                                 |
| ----------------------------------------------------- | ----------------------------------------------------------- |
| `search.centrality.Betweenness`                       | Brandes betweenness centrality (unweighted).                |
| `search.centrality.BetweennessCtx`                    | Brandes betweenness with context.                           |
| `search.centrality.BetweennessParallel`               | Brandes betweenness parallelised across sources.            |
| `search.centrality.BetweennessParallelCtx`            | Parallel Brandes with context.                              |
| `search.centrality.WeightedBetweenness`               | Brandes betweenness with weighted shortest paths.           |
| `search.centrality.WeightedBetweennessCtx`            | Weighted Brandes with context.                              |
| `search.centrality.PageRank`                          | PageRank power iteration.                                   |
| `search.centrality.PageRankCtx`                       | PageRank with context.                                      |
| `search.centrality.PersonalisedPushPageRank`          | Andersen-Chung-Lang push PPR.                               |
| `search.centrality.PersonalisedPushPageRankCtx`       | Push PPR with context.                                      |

### `search/community`

| Metric                                       | Description                                            |
| -------------------------------------------- | ------------------------------------------------------ |
| `search.community.LabelPropagation`          | Raghavan-Albert-Kumara label propagation.              |
| `search.community.LabelPropagationCtx`       | Label propagation with context.                        |
| `search.community.Leiden`                    | Traag-Waltman-van Eck Leiden community detection.      |
| `search.community.LeidenCtx`                 | Leiden with context.                                   |

### `search/extern`

| Metric                              | Description                                                                  |
| ----------------------------------- | ---------------------------------------------------------------------------- |
| `search.extern.BFS`                 | Semi-external BFS over a Tier 2 csrfile.Reader.                              |
| `search.extern.BFSCtx`              | Semi-external BFS with context.                                              |
| `search.extern.PageRank`            | Semi-external PageRank against an mmap-backed csrfile.                       |
| `search.extern.PageRankCtx`         | Semi-external PageRank with context.                                         |

### `search/flow`

| Metric                                     | Description                                              |
| ------------------------------------------ | -------------------------------------------------------- |
| `search.flow.MaxFlow`                      | Dinic max-flow.                                          |
| `search.flow.MaxFlowCtx`                   | Dinic max-flow with context.                             |
| `search.flow.EdmondsKarp`                  | Edmonds-Karp max-flow (BFS-augmenting Ford-Fulkerson).   |
| `search.flow.EdmondsKarpCtx`               | Edmonds-Karp with context.                               |
| `search.flow.PushRelabelMaxFlow`           | FIFO push-relabel with the gap heuristic.                |
| `search.flow.PushRelabelMaxFlowCtx`        | Push-relabel max-flow with context.                      |
| `search.flow.MinCostMaxFlow`               | Successive shortest paths min-cost max-flow.             |
| `search.flow.MinCostMaxFlowCtx`            | Min-cost max-flow with context.                          |
| `search.flow.StoerWagner`                  | Stoer-Wagner global minimum cut.                         |
| `search.flow.StoerWagnerCtx`               | Stoer-Wagner with context.                               |

### `graph/io`

Each logical IO operation records exactly one latency sample, under its
base operation name. The context-aware variant (e.g. `WriteCtx`,
`ReadIntoCappedCtx`) owns the timer; the convenience wrapper that
supplies `context.Background()` delegates to it without timing again, so
a call records a single sample regardless of entry point (rmp #1524).

| Metric                              | Description                                                        |
| ----------------------------------- | ------------------------------------------------------------------ |
| `graph.io.csv.ReadInto`             | CSV edge-list reader.                                              |
| `graph.io.csv.Write`                | CSV edge-list writer.                                              |
| `graph.io.dot.Write`                | Graphviz DOT writer.                                               |
| `graph.io.graphml.ReadInto`         | GraphML reader.                                                    |
| `graph.io.graphml.ReadWithProps`    | GraphML property-graph reader.                                    |
| `graph.io.graphml.Write`            | GraphML writer.                                                    |
| `graph.io.graphml.WriteWithProps`   | GraphML property-graph writer.                                    |
| `graph.io.jsonl.ReadInto`           | JSON Lines reader.                                                 |
| `graph.io.jsonl.ReadWithProps`      | JSON Lines property-graph reader.                                 |
| `graph.io.jsonl.Write`              | JSON Lines writer.                                                 |
| `graph.io.jsonl.WriteWithProps`     | JSON Lines property-graph writer.                                 |

### `store/wal`

| Metric                              | Description                                                        |
| ----------------------------------- | ------------------------------------------------------------------ |
| `store.wal.Open`                    | Open the WAL writer for append-only writes.                        |
| `store.wal.OpenReader`              | Open a WAL reader for iteration.                                   |
| `store.wal.Append`                  | Append one frame (synchronous wrapper).                            |
| `store.wal.AppendCtx`               | Append one frame with context.                                     |
| `store.wal.Sync`                    | fsync the WAL (synchronous wrapper).                               |
| `store.wal.SyncCtx`                 | fsync the WAL with context.                                        |
| `store.wal.Truncate`                | Truncate the WAL to zero length.                                   |
| `store.wal.Close`                   | Flush + Sync + close the WAL.                                      |
| `store.wal.Replay`                  | Iterate every frame applying a caller-supplied function.           |
| `store.wal.Encode`                  | Encode one frame to a writer.                                      |
| `store.wal.Decode`                  | Decode one frame from a reader.                                    |

Counters of the paged writer's append path (sprint 382 D658). The append path
runs under the callers' page latches, so it calls no metrics backend: each event
is counted in an atomic and reported by `wal.Writer.PublishAppendCounters`, which
the store's metrics publisher runs on every tick and once at Close, and which
`wal.Writer.Close` runs once more. A series therefore lags its events by up to
one publication interval (`metrics.DefaultPublishInterval` unless configured).
A writer of an older frame version still reports them at once.

| Metric | Type | Description |
| --- | --- | --- |
| `store.wal.AppendRecordFPI.reassembled` | counter | Page-change records assembled again because a checkpoint moved the full-page-image horizon before their reservation. |
| `store.wal.paged.directFrames` | counter | Frames larger than half of the WAL buffer, written directly instead of through the buffer. |
| `store.wal.Encode.errors` | counter | Frames refused because their payload exceeds the frame size limit. |
| `store.wal.segment.rollover` | counter | Switches to a new WAL segment. |
| `store.wal.segment.syncPrepared` | counter | Rollovers that found no prepared spare segment and created it synchronously. |
| `store.wal.segment.created` | counter | WAL segment files created. |
| `store.wal.segment.preparer.panics` | counter | Source: `store/wal/writer.go`. A metrics-backend panic contained in the segment-preparer goroutine. The preparer exits with no spare segment and the store is not failed; the next rollover creates the segment synchronously (see `store.wal.segment.syncPrepared`). |

### `store/csrfile`

Source: `store/csrfile/metrics.go` (rmp #2532). `WriteToFileWith` records under
`WriteToFile`, and `OpenWith` under `Open`: each is the same operation over a
different filesystem seam. Nothing is counted on the read accessors (`Read`,
`Vertices`, `Edges`, `WeightsRaw`, the `Weights*` views), which run inside a
consumer's traversal loop.

| Metric | Kind | Description |
| --- | --- | --- |
| `store.csrfile.WriteToFile` | histogram | One publish, entry to return. |
| `store.csrfile.WriteToFile.errors` | counter | Publishes that returned an error. |
| `store.csrfile.WriteToFile.failures{step}` | counter | The step a failed publish stopped at: `weight_kind`, `layout`, `create`, `truncate`, `write`, `sync`, `close`, `rename`, `parent_fsync`. Only `parent_fsync` is after the rename (`ErrPublishedNotDurable`: the new generation is visible). |
| `store.csrfile.Open` | histogram | One open, entry to return. |
| `store.csrfile.Open.errors` | counter | Opens that returned an error. |
| `store.csrfile.Open.rejected{class}` | counter | Images refused by validation, by sentinel class: `header_too_short`, `bad_magic`, `unsupported_version`, `unsupported_byte_order`, `unknown_weight_kind`, `header_inconsistent`, `checksum`, `semantic`. |
| `store.csrfile.Open.mmap_refused` | counter | Files the OS refused to map. |
| `store.csrfile.SetHint{pattern}` | counter | Access hints requested: `default`, `sequential`, `random`, `will_need`, `dont_need`, `other`. |
| `store.csrfile.SetHint.skipped` | counter | Hints on a byte-backed reader (the in-memory simulation backend), which has no mapping to advise. |
| `store.csrfile.SetHint.errors` | counter | Hints that returned an error (a closed reader). |

### `store/snapshot`

| Metric                                  | Description                                                    |
| --------------------------------------- | -------------------------------------------------------------- |
| `store.snapshot.WriteCSR`               | Serialise a CSR to a snapshot writer.                          |
| `store.snapshot.ReadCSR`                | Parse a CSR from a snapshot reader.                            |
| `store.snapshot.WriteSnapshotCSR`       | Atomic snapshot publish (without context).                     |
| `store.snapshot.WriteSnapshotCSRCtx`    | Atomic snapshot publish with context.                          |
| `store.snapshot.Open`                   | Verify and load a snapshot directory.                          |
| `store.snapshot.WriteManifest`          | Write a snapshot manifest to an `io.Writer`.                   |
| `store.snapshot.LoadManifest`           | Parse a snapshot manifest from an `io.Reader`.                 |
| `store.snapshot.ReadManifestFile`       | Open + parse a manifest from disk.                             |
| `store.snapshot.WriteIndexes`           | Serialise every registered index under `indexes/<name>.bin`.   |
| `store.snapshot.LoadIndexes`            | Read every `indexes/<name>.bin` referenced by the manifest.    |
| `store.snapshot.indexes.written`         | Counter: number of index payloads a snapshot publish wrote.    |
| `store.snapshot.indexes.corrupted`      | Counter: number of indexes whose file was missing or CRC-bad.  |
| `store.snapshot.VerifyMapperDecodable`  | Verify that every raw mapper key in a snapshot read-back decodes through the caller's codec (`store/snapshot/apply.go:176`). The `.errors` sibling fires on a nil codec and on the first undecodable key. |

### `store/txn`

| Metric                       | Description                                                           |
| ---------------------------- | --------------------------------------------------------------------- |
| `store.txn.Begin`            | Open a new transaction (synchronous wrapper).                         |
| `store.txn.BeginCtx`         | Open a new transaction with context.                                  |
| `store.txn.Commit`           | fsync-append every buffered op then apply to the graph.               |
| `store.txn.Rollback`         | Discard buffered ops without touching WAL or graph.                   |
| `store.txn.NewReadOnlyStore` | Construct a store with no WAL that refuses every commit that would write (`store/txn/txn.go`). |
| `store.txn.appendOnly.handleRecordTooLarge` | Counter: commits refused **before** a sequence was minted because an edge handle would carry more labels or properties than `store/snapshot` can capture, which would commit a record that then blocks every checkpoint for ever (`store/txn/txn.go:2025`). |

### `store`

| Metric       | Description                                                                                         |
| ------------ | --------------------------------------------------------------------------------------------------- |
| `store.Open` | Composed open of a store directory: recovery, the clean gate, the WAL open, and the store built from the recovery result (`store/open.go`). The `.errors` sibling counts every refused or failed open, including an unclean recovery. |
| `store.Open.readOnly` | Counter: unclean recoveries opened read-only because `Options.AllowUnclean` was set (`store/open.go`). |

### `store/checkpoint`

| Metric                                       | Description                                                              |
| -------------------------------------------- | ------------------------------------------------------------------------ |
| `store.checkpoint.Trigger`                   | Request a checkpoint (synchronous wrapper).                              |
| `store.checkpoint.TriggerCtx`                | Request a checkpoint with context.                                       |
| `store.checkpoint.wal_truncated_bytes`       | Counter: bytes reclaimed from the WAL prefix on each successful checkpoint. Emitted post-snapshot, post-truncate; the lifetime aggregate is also surfaced as `Stats.WALTruncBytes`. |
| `store.checkpoint.snapshot_unreadable`       | Counter: published snapshots that `VerifySnapshotReadable` rejected. The checkpoint then fails stop and **retains** the WAL rather than truncating it (`store/checkpoint/checkpoint.go:1111`). |
| `store.checkpoint.paged.panics`              | Counter: metrics-backend panics contained in the paged checkpointer's trigger-loop goroutine (`store/checkpoint/paged.go`). Counted as a failed checkpoint; the store fail-stops and the goroutine exits. |

### `store/undo`

| Metric | Type | Description |
| --- | --- | --- |
| `undo.purge.panics` | counter | Source: `store/undo/purge.go`. A metrics-backend panic contained in the purge goroutine. The undo store fail-stops, `Purger.Err` records the cause, and the goroutine exits. |
| `undo.rollback.panics` | counter | Source: `store/undo/rollback.go`. A metrics-backend panic contained in a rollback-pool goroutine. The job fails, the undo store fail-stops, and the goroutine exits. |

### `store/pagecache`

| Metric | Type | Description |
| --- | --- | --- |
| `pagecache.writeback.panics` | counter | Source: `store/pagecache/evict.go`. A metrics-backend panic contained in a write-back goroutine. The Pager fail-stops and the goroutine exits. |

### `graph/lpg/paged`

| Metric | Type | Description |
| --- | --- | --- |
| `paged.schema.resume.panics` | counter | Source: `graph/lpg/paged/resume.go`. A metrics-backend panic contained in the schema-resumer goroutine. The store fail-stops and the goroutine exits. |

### `internal/metrics`

| Metric | Type | Description |
| --- | --- | --- |
| `metrics.publisher.panics` | counter | Source: `internal/metrics/publisher.go`, `internal/metrics/contain.go`. A metrics-backend panic contained in the publisher goroutine. The publisher stops publishing; store data paths are unaffected. |

### `store/recovery`

| Metric                                | Description                                                      |
| ------------------------------------- | ---------------------------------------------------------------- |
| `store.recovery.Decode`               | Decode one transactional WAL payload.                            |
| `store.recovery.Open`                 | Snapshot+WAL recovery into a fresh graph (any key type).         |
| `store.recovery.OpenCtx`              | Context-aware recovery; honours cancellation and deadlines.      |
| `store.recovery.NewStoreCapped.producerCapClamped` | Counter: reopens where the requested producer transaction op cap exceeded this recovery's replay cap and was ratcheted down to it, so a committed transaction cannot become unreplayable (`store/recovery/recovery.go:401`). |
| `store.recovery.openCodec.committedTxnCorruptOp`   | Counter: committed transactions whose op body could not be decoded. That transaction and every later one are discarded, the result is classified **not** clean, and `ErrCommittedTxnCorruptOp` is reported through `Result.TailErr` (`store/recovery/recovery.go:2033`). |

The counters below are emitted by the **engine** (`cypher`) as it re-registers
each recovered secondary index, not by `store/recovery` itself, which loads none.
They name the recovery event rather than the emitting package so an operator can
read a reopen's index work as one group. See "Recovery semantics" in
[`persistence.md`](persistence.md).

| Metric                                       | Description                                                                    |
| -------------------------------------------- | ------------------------------------------------------------------------------ |
| `store.recovery.indexes.hydrated`            | Counter: indexes populated from a snapshot `indexes/<name>.bin` payload.        |
| `store.recovery.indexes.rebuilt`             | Counter: indexes populated by scanning the recovered graph instead.             |
| `store.recovery.indexes.backfill_nodes`      | Counter: node references those rebuilds materialised (the work hydration saves).|
| `store.recovery.indexes.payload_unreadable`  | Counter: payloads recovery reported unreadable (missing file or CRC mismatch).  |
| `store.recovery.indexes.payload_corrupted`   | Counter: CRC-valid payloads whose own `Deserialize` rejected them.              |

### `store/bulk`

| Metric                       | Description                                                           |
| ---------------------------- | --------------------------------------------------------------------- |
| `store.bulk.Add`             | Ingest one edge into the bulk loader.                                 |
| `store.bulk.AddBatch`        | Ingest a contiguous batch of edges.                                   |
| `store.bulk.Drain`           | Drain a channel of edges into the loader.                             |
| `store.bulk.Finalise`        | Build the CSR and write the csrfile.                                  |

### `cypher`

| Metric                    | Description                                                                     |
| ------------------------- | ------------------------------------------------------------------------------- |
| `cypher.Run`              | Full latency of `Engine.Run` (parse + plan + materialise) per query.            |
| `cypher.RunInTx`          | Full latency of `Engine.RunInTx` (parse + plan + write-tx materialise).         |
| `cypher.result.leaked`    | Count of `*Result` values collected by the GC without an explicit `Close` call. |

Query-level series (`cypher/query_metrics.go`, rmp #2201), each labelled
`api="run" | "run_in_tx" | "explicit_tx"` by the entry point the statement
entered through. A statement is counted once: `Engine.Run`, `Session.Run` and
the read route of `RunAny` count as `run`; `Engine.RunInTx`, `Session.RunInTx`
and the write routes of `RunAny` / `RunInTxAny` as `run_in_tx`;
`ExplicitTx.Exec` / `ExecAny` as `explicit_tx`. `Explain` and `Profile` are not
queries. A parameter that `BindParams` refuses never reaches an entry point and
is not counted.

| Metric | Kind | Description |
| --- | --- | --- |
| `cypher.query.started{api}` | counter | Statements entered. |
| `cypher.query.completed{api}` | counter | Statements that returned a `Result` whose `Err()` is nil. |
| `cypher.query.failed{api}` | counter | Statements that returned an error, or a `Result` whose `Err()` is non-nil. `started = completed + failed` once nothing is in flight. |
| `cypher.query.latency{api}` | histogram | Entry to return: parse, plan, execute and materialise. |
| `cypher.query.rows{api}` | counter | Rows materialised by completed statements. |

Operator engagement counters (`cypher/exec/engage_metrics.go`, rmp #2123). Each
moves once per operator execution that took the path it names — never per row
or batch — mirroring `cypher.exec.columnar_filter.batch`. A parallel operator
over an empty input dispatches nothing and is not counted; each `.serial`
counter is a subset of its `.engage` counter.

| Counter | Description |
| --- | --- |
| `cypher.exec.columnar_agg.engage` | `EagerAggregation` drained its child column-major. |
| `cypher.exec.columnar_expand.engage` | `Expand` ran its column-major (`FillChunk`) path. |
| `cypher.exec.columnar_hashjoin.engage` | `ColumnarHashJoin` built its table column-major. |
| `cypher.exec.columnar_project.engage` | `ColumnarProject` filled its first chunk (column-major output). |
| `cypher.exec.columnar_limit.engage` | `ColumnarLimit` filled its first chunk (the LIMIT kept the chunk chain unbroken). |
| `cypher.exec.parallel_aggregate.engage` / `.serial` | `ParallelAggregateScan` dispatched its morsels / with a budget of one worker, run inline. |
| `cypher.exec.parallel_scan_project.engage` / `.serial` | `ParallelScanProject` dispatched its morsels / with a budget of one worker. |

Plan-cache event counters (no latency dimension; incremented as raw counters):

| Counter                             | Description                                     |
| ----------------------------------- | ----------------------------------------------- |
| `cypher.plan_cache.hits`            | Cached plan returned without re-planning.        |
| `cypher.plan_cache.misses`          | Cache miss — plan compiled from scratch.         |
| `cypher.plan_cache.evictions`       | Entry evicted from the bounded plan cache (S3-FIFO per shard; one per install at capacity). |
| `cypher.plan_cache.invalidations`   | Entry invalidated by a schema change (DDL).      |

CSR pair-cache events (`cypher/csr_pair_cache.go`). The cache holds derived
adjacency pairs keyed by the snapshot they were built at, so a consultation
either reaches the map or is **bypassed** before the map is read.

**The first four counters partition every consultation exactly.** `hits` and
`misses` are incremented inside the map lookup; the two `bypasses_*` counters
cover the paths that never reach it. That partition is what makes a measured hit
rate readable at all — without it, a workload in which every consultation was
bypassed reads 100 %. The identity
`misses + bypasses == Δ csrPairUncachedBuildCount` holds over any drive and is
pinned by `TestCSRPairCache_ConsultationsPartitionExactly`. The two `bypasses_*`
counters were added in `v0.15.0` (rmp #2866).

The last two counters are on the **put** path and are not part of that
partition.

| Counter                                      | Description                                                                                                                       |
| -------------------------------------------- | ----------------------------------------------------------------------------------------------------------------------------------- |
| `cypher.csr_pair_cache.hits`                 | Consultation that reached the map and found a usable entry.                                                                        |
| `cypher.csr_pair_cache.misses`               | Consultation that reached the map and found none.                                                                                  |
| `cypher.csr_pair_cache.bypasses_no_cache`    | Consultation short-circuited because there was no cache to consult (`cache == nil`).                                               |
| `cypher.csr_pair_cache.bypasses_own_writes`  | Consultation short-circuited because the view resolves through a write transaction and therefore sees its own uncommitted writes, which must neither be served from nor stored into a cache shared across transactions (rmp #2446). |
| `cypher.csr_pair_cache.replacements`         | Entry replaced at a superseded state — the equivalent of an eviction, and the signal that the graph is being written often enough that the cache is not paying for itself. |
| `cypher.csr_pair_cache.stale_puts_dropped`   | Put discarded because the cache already holds a key newer than the one offered.                                                     |

**The guard has three conditions and only two buckets, deliberately.** It is
`cache == nil || g == nil || viewCarriesOwnWrites(g)`, but a nil view falls
through to a dereference and panics before any reader could observe its bucket.
A third bucket was written, found impossible to move in a surviving process, and
removed rather than shipped as a counter that cannot increment.

Measured bypass behaviour at `v0.15.0` (rmp #2866): a read-only workload hits
**99.98 %**; a topology-mutating workload hits **19.5 %** at `-spokes 400` and
**8.5 %** at 4 000, because the snapshot in the key moves under it. **No new key
was implemented** — see
[`docs/campaign-whole-surface-2026-09-16.md`](campaign-whole-surface-2026-09-16.md).

Relationship count-store events (`cypher/count_metrics.go`, task #2087, design
`docs/count-store-design.md`). The store is derived and non-durable; it is
maintained from the write path and read by the exact-count estimate providers:

| Metric                             | Kind      | Description                                                                                          |
| ---------------------------------- | --------- | ---------------------------------------------------------------------------------------------------- |
| `cypher.countstore.recompute`      | histogram | One O(V+E) reopen recompute, start to finish.                                                          |
| `cypher.countstore.delta.applied`  | counter   | Individual E/D/T cell increments applied on a write transaction's commit fan-out.                       |
| `cypher.countstore.lookup`         | counter   | Provider consultations that reached a present store.                                                   |
| `cypher.countstore.lookup.veto`    | counter   | The subset a dirty X-scoped family forced to `estFallback`.                                            |
| `cypher.countstore.relabel.dirtied`| counter   | Node relabels that marked count cells non-exact.                                                        |

Planner-statistics events (`cypher/stats_metrics.go` and `cypher/plan_qerror.go`,
tasks #2102 and #2767, design `docs/statistics-design.md`). Statistics are
best-effort, maintained OFF the write path, and rebuilt only when a caller invokes
`Engine.RefreshStatistics`; an engine that never refreshed emits none of the first
four.

**The two q-error series are the exception, and fire without any refresh.** Their
gate is the estimate's PROVENANCE, not the presence of a statistics collector
(`qErrorQualifies`, `cypher/plan_qerror.go`): a `NodeByLabelScan`'s estimate is
tagged exact because it is a LIVE LABEL COUNT, which no collector maintains and no
refresh rebuilds. So `PROFILE MATCH (n:Person) RETURN n` emits `cypher.stats.qerror`
on a stats-free engine. That is deliberate — a label count is still a prediction the
planner acted on — but it means a non-zero `qerror.high` does not by itself imply a
stale statistic, and `Engine.StatsMisestimatedPairs` (which names one) can stay at
zero while the histogram fires.

| Metric                                      | Kind      | Description                                                                                                          |
| ------------------------------------------- | --------- | -------------------------------------------------------------------------------------------------------------------- |
| `cypher.stats.refresh`                      | counter   | Successful `RefreshStatistics` runs that published a fresh snapshot. A cancelled or failed rebuild is not counted.   |
| `cypher.stats.refresh.latency`              | histogram | Wall-clock duration of one successful `RefreshStatistics` run.                                                       |
| `cypher.stats.lookup`                       | counter   | Statistics-provider consultations that reached a present collector.                                                  |
| `cypher.stats.lookup.fallback`              | counter   | The subset yielding `estFallback`. It is the TOTAL; the four reason counters below partition it exactly.             |
| `cypher.stats.lookup.fallback.no_statistic` | counter   | Demoted because no usable statistic exists for the (label, property, value-domain) the predicate asks about.         |
| `cypher.stats.lookup.fallback.empty_label`  | counter   | Demoted because the label is KNOWN to hold zero live nodes, so there is no population to be selective over.          |
| `cypher.stats.lookup.fallback.no_count`     | counter   | Demoted because the live label count `N` was not obtainable at all. See the note below.                              |
| `cypher.stats.lookup.fallback.stale`        | counter   | Demoted because the statistic has drifted past the firing region, or its deletes exceed the rebuild tolerance.       |
| `cypher.stats.label_count.declined`         | counter   | The zero-allocation exact live label count declined and `N` had to be resolved another way. Not a demotion.          |
| `cypher.stats.qerror`                       | histogram | Per-operator **q-error** of a PROFILEd plan: `max(est, act) / min(est, act)`, both clamped at 1. See the note below. |
| `cypher.stats.qerror.high`                  | counter   | The subset of q-error samples at or above 3.0 — the factor the planner itself demands before acting on a statistic.  |

**Why a declined label count is counted separately.** `N`, the live-node count for
a label, is the denominator of every selectivity and of the staleness fraction.
`lpg.Graph.LabelCountExact` answers *exact or nothing* and declines whenever any
MVCC history is unreclaimed — which under a concurrent writer is the normal state
— because a count has no object to be re-checked against. The estimator used to
read that as `n, _ :=`, so a decline arrived as the number zero and its `n <= 0`
guard demoted the estimate; a decline and an empty label were indistinguishable.
They are now separate facts with separate counters (rmp #2771). A rising
`cypher.stats.label_count.declined` with a flat `…fallback.no_count` is the healthy
shape: the cheap count is unavailable, and the estimate survived by resolving `N`
from the label bitmap instead. `…fallback.no_count` rising means `N` could not be
obtained at all, which only a resolver supplying neither a count nor a bitmap can
produce.

**`cypher.stats.qerror` is not a latency.** It is a distribution of a
dimensionless ratio, carried through the latency primitive because the `Backend`
interface has no float-distribution one. The carrier is **one millisecond per unit
of q-error**, so a Prometheus scrape reads the mean q-error as
`1000 × (cypher_stats_qerror_sum / cypher_stats_qerror_count)`, and the standard
bucket ladder (100 µs … 5 s) resolves q ∈ [0.1, 5000]. A q-error is ≥ 1 by
construction; 1 means the estimate was exactly right.

A sample is emitted only for an operator that carries **both** a trustworthy
estimate and a comparable measurement, which is narrower than "every operator":

* the estimate's provenance must be `exact` or `stats` — the two the planner is
  permitted to act on. A `heuristic` estimate (the `1/NDV × N` uniformity
  assumption) and an absent one contribute nothing, so the series is *the error of
  estimates the planner may act on*, not the error of all estimates;
* the operator must have been initialised exactly once and driven to end-of-stream.
  An operator on the inner side of an `Apply` has a row count summed over
  invocations, and one under a `LIMIT` has a lower bound; scoring either would
  report the join or the limit as a planner error.

Both series are emitted from the **PROFILE path only** — `Engine.Profile`,
`Engine.ProfileTable`, and the `PROFILE` statement prefix. `Engine.Run`,
`Engine.RunInTx` and every `EXPLAIN` surface emit nothing, and that is a property
of the call graph rather than a runtime check: the comparison is not reachable from
them at all.

Three size indicators cannot be expressed through the `Backend` and are exported
as accessors instead: `Engine.CountStoreCells` (live count-store cells),
`Engine.StatsTrackedPairs` (tracked `(label, property)` pairs) and
`Engine.StatsMisestimatedPairs` (tracked pairs a PROFILE has caught predicting
badly by ≥ 3×; cleared by a successful `RefreshStatistics`).

### `bolt/server`

Source: `bolt/server/failure_metrics.go` (rmp #2201), in addition to the
connection and transaction counters in `bolt/server/metrics.go` and the
per-message latencies in `bolt/server/msgmetrics.go`.

| Metric | Kind | Description |
| --- | --- | --- |
| `bolt.server.failures{classification}` | counter | FAILURE messages written, by the Neo4j status-code classification: `ClientError`, `ClientNotification`, `TransientError`, `DatabaseError`, or `other` for a code outside the `Neo.<Classification>.<Category>.<Title>` grammar. |
| `bolt.server.conn.slots.capacity` | gauge | `Options.MaxConnections`, published when `Serve` starts. |
| `bolt.server.conn.slots.in_use` | gauge | Occupied connection slots, published on every admission and release. Process-wide: with several servers in one process the most recent writer's value is shown. |

### Bounded-resource utilisation gauges

Every bounded cache, queue and budget outside `graph/lpg` (whose MVCC gauges are
listed in their own section) publishes its occupancy and its bound as gauges
(rmp #2201). Each is published when the occupancy changes — never on a cache
hit — and is process-wide: with several engines, servers or budgets in one
process, a gauge shows the most recent writer's instance.

| Gauge | Description |
| --- | --- |
| `cypher.plan_cache.size` / `.capacity` | Cached plans across every shard / the configured total bound. Published on install and on clear. |
| `cypher.expr.regex_cache.size` / `.capacity` | Compiled `=~` patterns in the process-wide cache / its bound (1024). Published when a miss stores a pattern. |
| `cypher.csr_pair_cache.entries` / `.capacity` / `.bytes` | The single-entry CSR pair cache: occupancy (0 or 1), bound (1), and the resident bytes of the cached pair's arrays. Published when a pair is installed. |
| `bolt.server.tx.quota.in_use` / `.principals` / `.limit` | Explicit-transaction slots held across all principals / principals holding at least one / the per-principal bound (`Options.MaxOpenTxPerPrincipal`). Published on every acquire and release of an enabled quota. |
| `bolt.packstream.inbound_budget.in_use` / `.capacity` | Bytes reserved from the engine-wide inbound-decode budget / its ceiling. `in_use` is published on every reservation and release of an enabled budget; `capacity` once, when the budget is constructed (`NewServer`), so install the backend before constructing the server. |
| `bolt.server.conn.slots.in_use` / `.capacity` | See [`bolt/server`](#boltserver). |
| `store.checkpoint.trigger_queue.depth` / `.capacity` | Manual `Trigger` requests buffered and not yet taken by the checkpoint loop / the queue bound (4). Published on every submission and take. |
| `search.centrality.pagerank_budget.in_use` / `.capacity` | Worker slots held by running PageRank calls / the budget's capacity. Published on every acquire and release. |

### Pool utilisation counters

The `sync.Pool`s listed below emit utilisation counters so operators can
observe pool activity rate and detect pressure. **This is not every pool in the
module:** only the pools in the two tables below are instrumented.

Every pool counter is named `<area>.pool.<name>.<event>`: `<area>` is the
area prefix the owning package's other metrics use (`search`, `bolt`,
`cypher`, `lpg`, `graph`, `store`), `<name>` is the pool's name in snake_case,
and `<event>` is `get`, `put` or `new`.

The first table holds the original pools, which emit a `get` and a `put`
counter (a high get/put ratio indicates the pool is not retaining objects
between calls).

| Counter | Description |
| --- | --- |
| `search.pool.bfs.get` / `.put` | `bfsPool` acquire / release (BFS, bidirectional BFS, A*). |
| `search.pool.dfs.get` / `.put` | `dfsPool` acquire / release (iterative DFS). |
| `search.pool.bfs_do.get` / `.put` | `bfsDoScratchPool` acquire / release (direction-optimising BFS). |
| `search.pool.dijkstra.get` / `.put` | `dijkstraPool[W]` acquire / release (all Dijkstra variants). |
| `bolt.pool.encoder.get` / `.put` | `packstream.EncodePool` acquire / release (Bolt PackStream encoder). |
| `bolt.pool.decoder.get` / `.put` | `packstream.DecodePool` acquire / release (Bolt PackStream decoder). |

The two `bolt.pool.*` pairs are emitted only by callers of the exported
`packstream.EncodePool` and `packstream.DecodePool`. The Bolt server
(`bolt/server`) uses neither: each connection owns one response encoder
(`respBuf`) and one request decoder (`reqDecoder`), created with the connection
and dropped with it, so it emits no `bolt.pool.*` counter. These per-connection
buffers have no metric of their own; their bound is one of each per live
connection, at most `Options.MaxConnections`.

The second table holds the pools instrumented by rmp #3183. Each emits three
counters:

* `.get` — the pool was consulted. An acquire that bypasses the pool (a
  node-id chunk of non-default capacity) counts nothing.
* `.put` — an object was handed back to the pool. An object dropped instead
  (it outgrew the pool's size bound, or has the wrong shape) counts nothing.
* `.new` — the pool supplied nothing usable, so a fresh object was built: the
  pool's `New` function ran, or the pool returned nothing or a buffer too
  small for the request.

`new / get` is the miss ratio; `get - put` over an interval counts objects that
left the pool and were not returned.

| Counter prefix | Pool | Acquire site |
| --- | --- | --- |
| `cypher.pool.node_id_chunk` | `cypher/exec` `nodeIDChunkPool` | Default-capacity node-id chunk handed out by the node scans. |
| `cypher.pool.transpose_cursor` | `cypher/exec` `transposeCursorPool` | Per-vertex cursor of the transpose replay in a CSR pair build. |
| `lpg.pool.commit_apply_snaps` | `graph/lpg` `Graph.commitApplySnaps` | Snapshot of a commit whose `CommitApplier` holds no shard lock. |
| `graph.pool.node_ref` | `graph/io/graphml` `nodeRefPool` | `(name, id)` pair buffer of a GraphML export. |
| `search.pool.graph_buf_free_list` | `search/community` `graphBufFreeListPool` | Cross-call free list of Leiden's level graph buffers. |
| `search.pool.agg_scratch` | `search/community` `aggScratchPool` | Leiden aggregation scratch. |
| `search.pool.pagerank_scratch` | `search/centrality` `pageRankScratchPools` | One-shot PageRank scratch rank vector; one counter set across every capacity class. |
| `store.pool.edge_handles_encoders` | `store/snapshot` `edgeHandlesEncoders` | zstd encoder of an edge-handles snapshot file. |
| `store.pool.edge_handles_decoders` | `store/snapshot` `edgeHandlesDecoders` | zstd decoder of an edge-handles snapshot file. |
| `store.pool.encode_scratch` | `store/txn` `encodeScratchPool` | WAL frame encode scratch of a commit. |
| `store.pool.op_frames` | `store/txn` `opFramesPool` | Run list of a commit that coalesces ops into frames. |
| `store.pool.annex_id` | `store/txn` `annexIDPool` | Created-node id buffer of a commit's id annex. |
| `store.pool.apply_slot` | `store/txn` `applySlotPool` | Apply-gate parking slot of a committer that waits its turn. |

`search.JohnsonAPSP` has no pool of its own: it borrows from the Dijkstra pool
and is counted by `search.pool.dijkstra.*`.

Four pools on per-row or per-write paths deliberately emit **no** counter,
because the counters regressed their benchmark on the no-op backend
(measurements in
[`docs/benchmarks/sync-pool-counters-2026-12-02-3183/`](benchmarks/sync-pool-counters-2026-12-02-3183/README.md)):

| Pool | Benchmark | ns/op without → with counters |
| --- | --- | --- |
| `cypher` `rowCtxPool` (per-row evaluation context) | `BenchmarkRowCtxPool_Width4` | 43.8 → 48.4 (+10.4 %) |
| `cypher` `walkIDPool` (mutator node-id walk buffer) | `BenchmarkPoolSite_WalkMutatorNodeIDs` | 1089 → 1112 (+2.1 %) |
| `graph/lpg` `Graph.implicitCtx` (implicit-transaction state of a direct write) | `BenchmarkDirectWriteUncontended/set-property` | 162.2 → 166.1 (+2.4 %) |
| `graph/index/count` `Store.tokens` (reader-lock slot token, every applied delta) | `BenchmarkApply_HotSerial` | 12.3 → 15.8 (+28.4 %) |

`graph/lpg`'s per-transaction write state (`Graph.writeCtxFree`) is a one-slot
atomic cache, not a `sync.Pool`, and has no counter.

### `graph/lpg` — the MVCC substrate

Multi-version concurrency control is GoGraph's **only** concurrency-control
mechanism, so the health of the MVCC substrate is the health of the module. These
series are what makes it observable.

Two naming shapes appear here, and the difference is deliberate:

* the **latency** series follow the module-wide
  `<package-path>.<ExportedSymbol>` convention, because they instrument public
  blocking APIs exactly as every other entry in this document does;
* the **substrate** series are named `lpg.mvcc.<quantity>`, because they describe a
  mechanism rather than a call. They are gauges and counters published from the
  background vacuum, not from any request path, so the workload they describe does
  not pay for them.

Bucketed series carry the bucket in the NAME (`…store.node_labels`,
`…bucket.4_7`) rather than in a Prometheus label: they were published before
`metrics.LabelledBackend` existed and keep their names (see
[Labelled series](#labelled-series)). Every such name is drawn from a closed set
and built once at init, so cardinality is bounded by construction and publication
allocates nothing.

#### Commit latency

| Metric | Description |
| --- | --- |
| `graph.lpg.ApplyVersioned` | One autocommit write transaction, open to publish. |
| `graph.lpg.ApplyVersionedCtx` | As above, with a context-bounded barrier acquisition. |
| `graph.lpg.EndVersionedTx` | The publish of a multi-statement transaction. |
| `lpg.mvcc.vacuum.pass` | One reclamation pass, start to finish. |

The durable commit is measured a layer up, by `store.txn.Commit` and
`store.txn.CommitWALOnly`; the client-visible one by `cypher.ExplicitTx.Commit` and
`cypher.RunInTx`.

#### Write outcomes

`Commits` and `Aborts` are the two outcomes and partition the transactions that
reached one. `Conflicts` is a CAUSE and is a **subset of aborts**, not a third
bucket — the same relationship `pg_stat_database` has between `xact_rollback` and
its conflict counters. A transaction that versioned nothing and hit no conflict is
in neither: there was no decision to record.

| Metric | Kind | Description |
| --- | --- | --- |
| `lpg.mvcc.writers.active` | gauge | Write transactions in flight. |
| `lpg.mvcc.commits` | gauge | Transactions that published an instant. |
| `lpg.mvcc.aborts` | gauge | Transactions refused publication. |
| `lpg.mvcc.conflicts` | counter | One per DOOMED TRANSACTION, at the detection site. |
| `lpg.mvcc.conflicts.store.<store>` | counter | The same, attributed to the store that refused it. |
| `lpg.mvcc.conflicts.total` | gauge | Cumulative conflicts, sampled with the commit count so the two can be divided without racing two scrapes. |
| `lpg.mvcc.conflicts.total.store.<store>` | gauge | Cumulative conflicts per store. |
| `lpg.mvcc.conflict_rate` | gauge | `conflicts / (commits + aborts)`. |

`<store>` is one of `node_labels`, `node_properties`, `node_existence`,
`adjacency`, `edge_types`, `edge_types_by_handle`, `edge_types_by_ordinal`,
`edge_props_by_handle`, `edge_props_by_ordinal`, `other`.

#### Retention and the reclamation horizon

| Metric | Kind | Description |
| --- | --- | --- |
| `lpg.mvcc.versions.{label,property,adjacency,edge_side,node_life}` | gauge | Live version records per store. |
| `lpg.mvcc.versions.total` | gauge | Their sum: the memory the substrate is responsible for. |
| `lpg.mvcc.versions.bound` | gauge | The churn bound the settled state returns to. |
| `lpg.mvcc.versions.ceiling` | gauge | The instantaneous bound a committer waits at. |
| `lpg.mvcc.index_removal_backlog` | gauge | Label-index removals waiting for the watermark. |
| `lpg.mvcc.adjacency_conflict_stamps` | gauge | Nodes carrying an adjacency conflict stamp. |
| `lpg.mvcc.watermark` | gauge | The oldest start timestamp any active snapshot holds. |
| `lpg.mvcc.oldest_snapshot_age` | gauge | `now - watermark`. This IS the watermark age; it is published once, under one name. |
| `lpg.mvcc.in_flight_commits` | gauge | Timestamps allocated but not yet published. |
| `lpg.mvcc.sessions.waiting` | gauge | Sessions blocked waiting for the frontier to reach their own last commit. Read with `in_flight_commits`: those commits are what is holding the frontier back. |
| `lpg.mvcc.snapshots.active` | gauge | Snapshots registered with the horizon — readers AND writers. |
| `lpg.mvcc.readers.active` | gauge | `snapshots.active - writers.active`. |
| `lpg.mvcc.snapshots.unregistered` | gauge | Snapshots that could not get a slot. **While this is non-zero reclamation is SUSPENDED** and version memory has no bound. |
| `lpg.mvcc.snapshots.capacity` | gauge | The slot capacity the two above should be read against. |
| `lpg.mvcc.horizon.capacity` | gauge | The same constant, published beside the vacuum's series. |

#### Version-chain depth

Chain depth is read cost: a read steps back through each record newer than its own
instant. The distribution is what matters, because one object with a chain of 200 is
a latency spike that a mean over a million short chains reports as 1.0002. The
buckets hold **retained** depth — what a read arriving now would walk — measured by
the reclaimer during the walk it already performs.

Each store's contribution describes that store's most recent complete sweep.

| Metric | Kind | Description |
| --- | --- | --- |
| `lpg.mvcc.chain_depth.bucket.<b>` | gauge | Chains whose retained depth is in bucket `<b>`: `1`, `2_3`, `4_7`, `8_15`, `16_31`, `32_63`, `64_127`, `128_inf`. |
| `lpg.mvcc.chain_depth.chains` | gauge | Chains counted, over every store. |
| `lpg.mvcc.chain_depth.deepest` | gauge | The exact deepest retained chain — the last bucket is unbounded above, so without this a chain of 130 and one of 5000 read alike. |
| `lpg.mvcc.chain_depth.{chains,deepest}.store.<s>` | gauge | The same, per store: `node_labels`, `node_properties`, `edge_sides`, `adjacency`. |

Node existence has no entry: it is versioned, but at most one birth and one death
per node, so it keeps no chain. Its retention is `lpg.mvcc.versions.node_life`.

#### The background vacuum

| Metric | Kind | Description |
| --- | --- | --- |
| `lpg.mvcc.vacuum.running` | gauge | 1 while a sweeper goroutine is alive. |
| `lpg.mvcc.vacuum.starts` / `.exits` | gauge | Sweeper lifecycle. They differ by at most one. |
| `lpg.mvcc.vacuum.passes` | gauge | Completed passes. |
| `lpg.mvcc.vacuum.reclaimed` | gauge | Records released in total. |
| `lpg.mvcc.vacuum.capped_passes` | gauge | Passes that stopped at the per-pass record bound. |
| `lpg.mvcc.vacuum.backlog` | gauge | Versions created since the last pass began. |
| `lpg.mvcc.vacuum.records_per_pass` | gauge | The per-pass upper bound on work. |
| `lpg.mvcc.vacuum.pass_mean_ns` | gauge | Mean pass duration, for a consumer with no histogram backend. |
| `lpg.mvcc.vacuum.pressure_unrelieved` | counter | A committer waited at the ceiling and the sweep freed nothing. |

The measured cost of all of the above is recorded in
[`benchmarks/mvcc-observability-2026-08-05.md`](benchmarks/mvcc-observability-2026-08-05.md):
the read path is unchanged, and a write transaction pays two atomic increments —
1.42 ns on an otherwise empty bracket, unmeasurable on one that writes.

## Error counters

Every metric listed above that can return a non-nil `error` has a
companion `<metric>.errors` counter incremented once per failing
return. The counter does not carry the cause; consumers that need
to distinguish errno-style breakdowns can pair the metric with
structured logs through `log/slog`.

The smoke test in `internal/metrics/wireup_test.go` exercises a
representative sample of both the latency and the error paths and
fails loudly when a wired symbol stops emitting its expected name.

## Backend integration

The default backend is a stateless no-op. The module ships a
ready-to-use Prometheus text-exposition-format backend through the
public `github.com/FlavioCFOliveira/GoGraph/metrics` package with no
external dependencies:

```go
import (
    "net/http"
    "github.com/FlavioCFOliveira/GoGraph/metrics"
)

reg := metrics.NewPrometheusRegistry()
metrics.SetBackend(reg)

// Expose /metrics endpoint:
http.Handle("/metrics", reg.Handler())
http.ListenAndServe(":9090", nil)
```

`reg.WriteText(w)` outputs all counters, gauges and latency histograms in
Prometheus text format (standard latency buckets: 100 µs to 5 s).
Metric names follow the convention `<package>_<symbol>` with dots
and slashes converted to underscores. A labelled family shares one
`# TYPE` line with the unlabelled series of the same name; label names are
sanitized and label values escaped.

To integrate with `prometheus/client_golang` or OpenTelemetry instead,
implement the `Backend` interface directly and install it via
`metrics.SetBackend`:

```go
import (
    "time"
    "github.com/FlavioCFOliveira/GoGraph/metrics"
)

type myBackend struct{}

func (b *myBackend) IncCounter(name string, delta uint64)        { /* ... */ }
func (b *myBackend) ObserveLatency(name string, d time.Duration) { /* ... */ }
func (b *myBackend) SetGauge(name string, v float64)             { /* ... */ }

metrics.SetBackend(&myBackend{})
```

`metrics.SetBackend(nil)` restores the no-op default. Backend swaps are
lock-free (`atomic.Pointer`), so a single global swap is safe even
under concurrent load.

## See also

* `docs/profiling.md` — when to use `pprof` versus the metrics
  inventory.
* `docs/benchmarks/` — long-running benchmark reports; metric
  overhead is included in every published `benchstat` run.
* CLAUDE.md, section "Observability" — the project-wide policy
  this inventory implements.
