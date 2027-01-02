# Metrics Inventory

This document indexes the observability metrics exported by GoGraph's
public blocking APIs. It is the companion to the `internal/metrics`
package and the CLAUDE.md mandate on "latency histograms on every
public blocking API".

> **Scope.** Every metric name in the non-test sources has a row in the tables
> below, checked in both directions at the commit in the footer (rmp task 2810).
> The descriptions of the storage sections (`store/*`, `graph/lpg/paged`,
> `internal/memtrack`, the MVCC write-side series) and of
> [Further series](#further-series) were checked against the sources; those of
> the other sections were not re-checked.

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
(`bolt.server.HandleMessage.message.<type>`,
`lpg.mvcc.conflicts.total.store.<store>`): renaming a published series is an observable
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

The latency observations are grouped below by package; those not described in
the section of their package are under [Further series](#further-series). Every entry has, in addition, a paired `.errors` counter that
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
| `search.community.WeightedLeiden`            | Leiden with the weights of the edges.                  |
| `search.community.WeightedLeidenCtx`         | Weighted Leiden with context.                          |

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
| `store.wal.segment.preparer.panics` | counter | Source: `store/wal/writer.go`. A panic contained in the segment-preparer goroutine. The preparer exits with no spare segment and the store is not failed; the next rollover creates the segment synchronously (see `store.wal.segment.syncPrepared`). |
| `store.wal.SyncGroup` | timer | Latency of one `wal.Writer.SyncGroup` call on a segmented writer (a paged writer delegates and records no timing). |
| `store.wal.SyncGroup.leader` | counter | Group-commit rounds that issued the fsync. Leaders plus coalesced followers account for every round on either writer kind. |
| `store.wal.SyncGroup.coalesced` | counter | Callers whose target was made durable by another round's fsync, without issuing their own. |
| `store.wal.SyncGroup.errors` | counter | `SyncGroup` calls that returned an error (closed or poisoned writer, failed fsync). |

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

`store/snapshot` reads and writes the legacy snapshot format. Only the legacy
store migration (`internal/migrate`, run by `cmd/gograph-migrate`) and
`cmd/fmtfixture` use it, so these series appear only while a legacy store is
migrated.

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
| `store.snapshot.WriteIndexes.errors`    | Counter: failures to write the `indexes/<name>.bin` files.     |
| `store.snapshot.LoadIndexes`            | Read every `indexes/<name>.bin` referenced by the manifest.    |
| `store.snapshot.indexes.written`         | Counter: number of index payloads a snapshot publish wrote.    |
| `store.snapshot.indexes.corrupted`      | Counter: number of indexes whose file was missing or CRC-bad.  |
| `store.snapshot.VerifyMapperDecodable`  | Verify that every raw mapper key in a snapshot read-back decodes through the caller's codec (`store/snapshot/apply.go:176`). The `.errors` sibling fires on a nil codec and on the first undecodable key. |

### `store/txn`

`store/txn` is the transactional surface of a store opened with `store.Open`:
a transaction buffers its ops and `Commit` hands them to the paged engine
through `store/txn/pagedcommit`, which applies and commits them as one storage
transaction.

| Metric                       | Description                                                           |
| ---------------------------- | --------------------------------------------------------------------- |
| `store.txn.Begin`            | Open a new transaction (synchronous wrapper).                         |
| `store.txn.BeginCtx`         | Open a new transaction with context.                                  |
| `store.txn.Commit`           | Commit the buffered ops through the paged engine; returns once the COMMIT record is durable and the transaction visible. |
| `store.txn.Rollback`         | Discard the buffered ops; no page was touched before `Commit`.        |
| `store.txn.RunUnderCommitLock` | Run a callback while no commit is in flight.                        |
| `store.txn.NewPagedStore`    | Construct the transactional store over the paged engine (`store/txn/paged.go`). |
| `store.txn.enterWriter.blocked` | Counter: `Begin` calls that waited for a `RunUnderCommitLock` quiesce. |
| `store.txn.appendOnly.txnTooLarge` | Counter: commits refused because the transaction holds more ops than the store's `MaxTxnOps` bound (`store/txn/paged.go`). |

### `store`

| Metric       | Description                                                                                         |
| ------------ | --------------------------------------------------------------------------------------------------- |
| `store.Open` | `store.Open` / `store.OpenCtx` of a store directory (`store/open.go`). The `.errors` sibling counts every refused or failed open. |
| `store.OpenPaged` | The paged open behind `store.Open`: format gate, creation of a new store, assembly and recovery (`store/paged_open.go`). The `.errors` sibling counts every refused or failed open. |
| `store.OpenPaged.created` | Counter: opens that created a new, empty store. |
| `store.OpenPaged.unclean` | Counter: opens refused because the WAL did not end cleanly (`store.UncleanPagedError`). |
| `store.DB.Close` | `DB.Close` / `DB.CloseCtx`: the paged engine's shutdown (`store/db.go`). The `.errors` sibling counts failed closes. |

### `store/checkpoint`

The paged engine's fuzzy checkpointer (`store/checkpoint/paged.go`), emitted
once per checkpoint by `Paged.RunOnce` and by the trigger loop.

| Metric                                       | Description                                                              |
| -------------------------------------------- | ------------------------------------------------------------------------ |
| `store.checkpoint.paged`                     | Latency of one checkpoint.                                               |
| `store.checkpoint.paged.errors`              | Counter: failed checkpoints.                                             |
| `store.checkpoint.paged.pages_flushed`       | Counter: frames written back.                                            |
| `store.checkpoint.paged.redo_distance_bytes` | Gauge: WAL bytes past the redo point at completion, the WAL a recovery would replay. |
| `store.checkpoint.paged.panics`              | Counter: panics contained in the trigger-loop goroutine. Counted as a failed checkpoint; the store fail-stops and the goroutine exits. |

### `store/undo`

Source: `store/undo/tx.go` (`undo.pages.allocated`), `store/undo/purge.go`
(`undo.space.live_bytes`, `undo.purge.*`), `store/undo/space.go`
(`undo.space.pace_waits`), `store/undo/retention.go`
(`undo.retention.*`) and `store/undo/rollback.go` (`undo.rollback.*`); task
3472. None is emitted while a page latch is held.

| Metric | Type | Description |
| --- | --- | --- |
| `undo.pages.allocated` | counter | Undo pages linked into a stream. |
| `undo.space.live_bytes` | gauge | Live undo bytes (`Store.LiveUndoBytes`, idle streams' pages excluded, D652), once per purge pass and each time the metrics publisher runs, so it moves although purge does not (rmp #3948). |
| `undo.purge.failing` | gauge | 1 while purge has stopped or repeats a pass that fails, else 0. Set each time the metrics publisher runs. |
| `undo.purge.retries` | counter | Purge passes that ended in a transient error (a failed page read, a full disk, no free page frame or memory) and are repeated, 10 ms to 1 s later; also failed releases of dropped trees, during which purge goes on. |
| `store.record.reclaim.retries` / `.failures` | counter | Passes of the page reclaimer (`store/record/reclaim.go`) that ended in a transient error and are repeated / errors that stopped it. |
| `undo.space.pace_waits` | counter | New writers that waited because live undo exceeded the retention budget or half of `UndoSpaceLimit`, or half of the commit-status entries were in use, and purge was behind its horizon. |
| `undo.purge.pass` | latency | One purge pass. |
| `undo.purge.transactions` / `.records` / `.actions` / `.ids_released` / `.pages_freed` | counter | Transactions purged, undo records visited, `RecordPurger` calls, ids released, undo pages freed. |
| `undo.purge.failures` | counter | Errors that stopped purge, and with it the store. |
| `undo.purge.history` | gauge | Streams whose head transaction has ended and is not yet purged, once per pass. |
| `undo.purge.lag_ts` | gauge | Visible frontier minus the oldest unpurged commit timestamp, 0 when none, once per pass. `PurgeStats.LagTS` is right at any time, also during a long pass. |
| `undo.purge.held_seconds` | gauge | For how long the oldest snapshot has kept purge from history it would free, 0 when none does. Counted from the purge pass that first met it. Set each time the metrics publisher runs. |
| `undo.purge.held_commits` | gauge | Commits after that snapshot. |
| `undo.retention.revocations` | counter | Snapshots revoked with `mvcc.ErrSnapshotTooOld`. |
| `undo.retention.held_by_plain_reader_passes` / `.suspended_passes` | counter | Retention passes held by a plain reader / suspended. |
| `undo.purge.panics` | counter | A panic contained in the purge goroutine. The undo store fail-stops, `Purger.Err` records the cause, and the goroutine exits. |
| `undo.rollback.steps` | counter | Undo records restored by a rollback, inline or on the rollback pool; counted after each restore. |
| `undo.rollback.completed` | counter | Rollbacks that logged END, released their undo stream and recorded the transaction ABORTED. |
| `undo.rollback.handoffs` | counter | Rollbacks that `RollbackPool.Rollback` handed to the background rollback pool after an inline step returned a non-fatal error; the transaction stays ABORTING until the pool ends it. |
| `undo.rollback.failures` | counter | Rollback jobs that failed; each fail-stops the undo store, and the transaction stays ABORTING for the next open to roll back. |
| `undo.rollback.panics` | counter | A panic contained in a rollback-pool goroutine. The job fails, the undo store fail-stops, and the goroutine exits. |

### `store/index`

Source: `store/index/undone.go`.

| Metric | Type | Meaning |
|---|---|---|
| `index.undone.unrecorded` | counter | Index entries that a rollback could not leave to purge because the disk was full and the pages that `undo.bin` keeps for rollbacks were used up (rmp #3972, #4091), among them those that the failed write had recorded itself. Such an entry may stay in the index; every reader rejects it, and `check.Verify` reports it as harmless. |

### `store/pagecache`

Source: `store/pagecache/stats.go`, `store/pagecache/fpi.go` (tasks 3407,
3472). Cache events are counted in atomics, never through the metrics backend
on the hot path; the store's metrics publisher emits them on its interval,
counters as deltas since the previous publication. See
[`page-cache.md`](page-cache.md).

| Metric | Type | Description |
| --- | --- | --- |
| `store.pagecache.hits` | counter | Faults that found the page resident. |
| `store.pagecache.faults` | counter | Faults that read the page from its data file. |
| `store.pagecache.bytes_read` / `.bytes_written` | counter | Data-file bytes read (faults, prefetch and the runs of neighbouring pages that scans and expansions read ahead) / written (pages × 16 KiB). |
| `store.pagecache.flushes` | counter | Page writes completed by `Pager.WriteBack` (write-back workers, rings, checkpoint). |
| `store.pagecache.write.errors` | counter | Page writes that failed (`ENOSPC` included). |
| `store.pagecache.evictions{state}` | counter | Evictions; `state` = `clean` or `dirty` (written back first). |
| `store.pagecache.evictions.cooperative` | counter | Evictions done by a faulting goroutine rather than the background evictor. |
| `store.pagecache.ring.reclaims` / `.ring.writebacks` | counter | Ring frames reused in place (`Evictor.Reclaim`) / dirty ring frames written back by their ring. |
| `store.pagecache.acquire.blocked` | counter | Frame acquisitions that found the free list empty and had to sweep or wait. |
| `store.pagecache.io.blocked` | counter | Data-file I/O that waited for an I/O slot. |
| `store.pagecache.exhausted` | counter | Faults that returned `ErrCacheExhausted`. |
| `store.pagecache.checksum_failures` | counter | Pages read that failed checksum or structural verification; each fail-stopped the Pager. |
| `store.pagecache.writeback.errors` | counter | Background write-backs that failed. |
| `store.pagecache.prefetch.requests` / `.pages` / `.resident` / `.errors` | counter | Hints accepted into the queue, pages read by the prefetcher, hinted pages already resident or being read, failed prefetch reads. |
| `store.pagecache.prefetch.dropped_pages{reason}` | counter | Read-ahead pages dropped; `reason` = `queue_full`, `no_frame` or `no_io_slot`. |
| `store.pagecache.capacity` / `.size` | gauge | Frames / resident frames. |
| `store.pagecache.hit_ratio` | gauge | Hits / (hits + faults) since the Pager was created; 0 before the first fault. |
| `store.pagecache.free` / `.dirty` / `.pinned` | gauge | Free, dirty and pinned frames. |
| `store.pagecache.reserve` | gauge | Free frames the evictor keeps. |
| `store.pagecache.writeback.in_flight` | gauge | Background write-backs in progress. |
| `store.pagecache.io.slots.capacity` / `.in_use` | gauge | I/O slots of the data-file I/O limiter / slots held. |
| `store.pagecache.prefetch.queue.size` / `.capacity` | gauge | Prefetch requests queued / queue bound. |
| `store.pagecache.goroutines{component}` | gauge | Live goroutines; `component` = `evictor` or `prefetch`. |
| `store.pagecache.fpi.images` / `.fpi.bytes` | counter | Full-page images written to the WAL / their bytes (16 KiB minus the elided hole each). |
| `pagecache.writeback.panics` | counter | Source: `store/pagecache/evict.go`. A panic contained in a write-back goroutine. The Pager fail-stops and the goroutine exits. |

### `internal/memtrack` (store memory budget)

Source: `internal/memtrack/budget.go` (`Budget.Publish`, sprint 382 D17a). The
store's metrics publisher emits them on its interval; the counter is the delta
since the previous publication. `consumer` = `page_cache` (the fixed page-cache
reservation), `query` (what open statements hold) or a metadata account name.

| Metric | Type | Description |
| --- | --- | --- |
| `memtrack.budget.total_bytes` | gauge | The whole budget; 0 when the budget only tracks. |
| `memtrack.budget.shared_bytes` | gauge | The remainder shared by query memory and metadata after the page-cache reservation; 0 when the budget only tracks. |
| `memtrack.budget.reserved_bytes{consumer}` | gauge | Bytes each consumer holds. |
| `memtrack.budget.refused{consumer}` | counter | Reservations refused with `ErrPoolExhausted`; `consumer` = `query` or a metadata account name. |

### `graph/lpg/paged`

Source of the `paged.admission.*` series: `graph/lpg/paged/admission.go`.

| Metric | Type | Description |
| --- | --- | --- |
| `paged.admission.capacity` | gauge | Write transactions admitted at once (D617). |
| `paged.admission.in_use` | gauge | Admission slots held. |
| `paged.admission.waiting` | gauge | Writers queued for a slot. |
| `paged.admission.blocked` | counter | Acquisitions that had to queue, counted when they queue. |
| `paged.admission.wait` | latency | Time a queued acquisition waited, admitted, refused or ended by its context. |
| `paged.admission.refused` | counter | Writers refused with `paged.ErrNoWriteSlot`: every slot was held and none given back for `paged.DefaultAdmissionWait`. |
| `paged.inmemory.abandoned.removed` | counter | Source: `graph/lpg/paged/memdir.go`. Directories of killed processes that the creation of an in-memory graph removed. |
| `paged.inmemory.abandoned.errors` | counter | Failures to lock, list or remove an in-memory directory. The creation of the graph continues. |
| `paged.schema.resume.online` | counter | Crash-interrupted index or constraint definitions brought ONLINE after an open. |
| `paged.schema.resume.dropped` | counter | Crash-interrupted definitions whose resumption failed and that were dropped. |
| `paged.schema.leftover.drop_failures` | counter | Source: `graph/lpg/paged/indexbuild.go`. Attempts of a schema statement to drop the definitions that earlier, failed CREATEs could not drop, which failed too. The definitions stay listed for the next schema statement or open. |
| `pagefile.leftover.remove_failures` | counter | Source: `store/pagefile/datafiles.go`. Opens that could not remove the mark `.bulk-build` of a creation or `.unfinished-copy` of a backup from a committed store. The store opens and the next open tries again; remove the directory by hand when the counter keeps rising. |
| `paged.schema.resume.panics` | counter | Source: `graph/lpg/paged/resume.go`. A panic contained in the schema-resumer goroutine. The store fail-stops and the goroutine exits. |

### `internal/metrics`

| Metric | Type | Description |
| --- | --- | --- |
| `metrics.publisher.panics` | counter | Source: `internal/metrics/publisher.go`, `internal/metrics/contain.go`. A panic contained in the publisher goroutine. The publisher stops publishing; store data paths are unaffected. |

### `store/recovery`

Paged recovery (`store/recovery/paged.go`), once per open:

| Metric                                | Description                                                      |
| ------------------------------------- | ---------------------------------------------------------------- |
| `store.recovery.paged.records`        | Counter: WAL v5 records scanned from the redo position.          |
| `store.recovery.paged.images`         | Counter: blocks installed from a full-page image.                |
| `store.recovery.paged.applied`        | Counter: op blocks applied.                                      |
| `store.recovery.paged.skipped`        | Counter: op blocks skipped because the page was already newer.   |
| `store.recovery.paged.losers`         | Counter: transactions found in flight, queued for rollback.      |
| `store.recovery.paged.unclean`        | Counter: recoveries whose WAL holds damaged durable bytes.       |
| `store.recovery.paged.tail_discarded` | Counter: opens that cut an unsynced end off the WAL.             |
| `store.backup`                        | Latency histogram of online backups; `store.backup.errors` counts failures. |
| `store.backup.pages_from_cache`       | Counter: pages a backup read from the page cache because a write of them was going on. |
| `store.open.copy_check`               | Counter: opens that took the directory for a copy.               |
| `store.open.copy_check.pages`         | Counter: pages those opens read before redo.                     |
| `store.open.parent_denied`            | Counter: directories above a store that an open might not read, so that it synced the whole file system (Linux) or nothing (elsewhere). |
| `store.open.parent_fixed`             | Counter: directories above a store that an open did not sync, because their file system is read-only or cannot. |

The `store.recovery.Decode`, `store.recovery.OpenTail`,
`store.recovery.ScanTail.*` and `store.recovery.openCodec.*` series are emitted
only by the legacy-store migration (`internal/migrate/legacylog`), which reads a
legacy WAL.

### `store/bulk`

These series belong to `bulk.Loader`, the adjacency-only loader that writes a
Tier 2 csrfile ([`tier2.md`](tier2.md)); `bulk.Build`, which creates a paged
store, emits none of them.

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
| `cypher.result.leaked`    | Count of `*Result` values collected by the GC without an explicit `Close` call. Small materialised results share one finalizer in groups of up to 64: a dropped one is counted once its whole group is collected. |
| `cypher.result.leaked.panics` | Panics recovered while such a dropped `*Result` was closed. |
| `cypher.parallel.worker.panics` | Panics recovered in the workers of a parallel scan. Each ends its statement with `ErrInternalPanic`, which also counts in the `.panics` series of the call, unless the result was closed first. |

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

Relationship count-store consultations (`cypher/count_metrics.go`,
`cypher/paged_estimate.go`). The counts are the paged store's durable count
store (storage format §12.7, D575); the estimate reads a relationship counter
at the query's snapshot:

| Metric                             | Kind      | Description                                                                                          |
| ---------------------------------- | --------- | ---------------------------------------------------------------------------------------------------- |
| `cypher.countstore.lookup`         | counter   | Relationship estimates by label and type that were requested.                                             |
| `cypher.countstore.lookup.veto`    | counter   | The subset without an answer (a type that no sample can tell of, a counter that declined, a failed read), so the estimate fell back (`estFallback`). |
| `cypher.relsample.drawn`           | counter   | Samples of a relationship type that plannings took (`cypher/rel_sample.go`).                         |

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
The cheap exact count answers *exact or nothing*, because a count has no object to
be re-checked against. The estimator used to read that as `n, _ :=`, so a decline arrived as the number zero and its `n <= 0`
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

Source: `bolt/server/failure_metrics.go` (rmp #2201),
`bolt/server/peerconn.go` and `bolt/server/accept.go`, in addition to the
connection and transaction counters in `bolt/server/metrics.go` and the
per-message latencies in `bolt/server/msgmetrics.go`.

| Metric | Kind | Description |
| --- | --- | --- |
| `bolt.server.failures{classification}` | counter | FAILURE messages written, by the Neo4j status-code classification: `ClientError`, `ClientNotification`, `TransientError`, `DatabaseError`, or `other` for a code outside the `Neo.<Classification>.<Category>.<Title>` grammar. |
| `bolt.server.conn.closures{reason}` | counter | Connections that ended, by reason: `client` (it said `GOODBYE` or closed its side), `handshake` (the TLS or version negotiation failed), `handshaketimeout` (or took longer than 10 s), `authtimeout` (`Options.AuthTimeout`), `conntimeout` (`Options.ConnTimeout`), `readstall` and `writestall` (`Options.StallTimeout`, while receiving a message or sending a response), `protocol` (the server refused a message, its size, or the credentials), `ioerror` (any other network error, a client host that vanished included), `shutdown`, `panic`. |
| `bolt.server.accept.errors` | counter | `Accept` errors after which the server waited and tried again, such as a process without free file descriptors. |
| `bolt.server.conn.slots.capacity` | gauge | `Options.MaxConnections`, published when `Serve` starts. |
| `bolt.server.conn.slots.in_use` | gauge | Occupied connection slots, published on every admission and release. Process-wide: with several servers in one process the most recent writer's value is shown. |

### Bounded-resource utilisation gauges

Every bounded cache, queue and budget listed below publishes its occupancy and its bound as gauges
(rmp #2201). Each is published when the occupancy changes — never on a cache
hit — and is process-wide: with several engines, servers or budgets in one
process, a gauge shows the most recent writer's instance.

| Gauge | Description |
| --- | --- |
| `cypher.plan_cache.size` / `.capacity` | Cached plans across every shard / the configured total bound. Published on install and on clear. |
| `cypher.expr.regex_cache.size` / `.capacity` | Compiled `=~` patterns in the process-wide cache / its bound (1024). Published when a miss stores a pattern. |
| `cypher.parser.prediction_cache.bytes` / `.capacity_bytes` | What the parser remembers of the grammar for all engines of the process, at 16 KiB for each state / its bound (128 MiB). Published after about every tenth short statement that is parsed, not on a plan-cache hit. |
| `bolt.server.tx.quota.in_use` / `.principals` / `.limit` | Explicit-transaction slots held across all principals / principals holding at least one / the per-principal bound (`Options.MaxOpenTxPerPrincipal`). Published on every acquire and release of an enabled quota. |
| `bolt.packstream.inbound_budget.in_use` / `.capacity` | Bytes reserved from the engine-wide inbound-decode budget / its ceiling. `in_use` is published on every reservation and release of an enabled budget; `capacity` once, when the budget is constructed (`NewServer`), so install the backend before constructing the server. |
| `bolt.server.conn.slots.in_use` / `.capacity` | See [`bolt/server`](#boltserver). |
| `search.centrality.pagerank_budget.in_use` / `.capacity` | Worker slots held by running PageRank calls / the budget's capacity. Published on every acquire and release. |

### Pool utilisation counters

The `sync.Pool`s listed below emit utilisation counters so operators can
observe pool activity rate and detect pressure. **This is not every pool in the
module:** only the pools in the two tables below are instrumented.

Every pool counter is named `<area>.pool.<name>.<event>`: `<area>` is the
area prefix the owning package's other metrics use (`search`, `bolt`,
`cypher`, `store`), `<name>` is the pool's name in snake_case,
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
| `cypher.pool.path_arena` | `cypher/exec` `pathArenaPool` | Work arrays of one `allShortestPaths` operator: predecessor links, node levels and search levels. |
| `search.pool.graph_buf_free_list` | `search/community` `graphBufFreeListPool` | Cross-call free list of Leiden's level graph buffers. |
| `search.pool.agg_scratch` | `search/community` `aggScratchPool` | Leiden aggregation scratch. |
| `search.pool.pagerank_scratch` | `search/centrality` `pageRankScratchPools` | One-shot PageRank scratch rank vector; one counter set across every capacity class. |
| `store.pool.edge_handles_encoders` | `store/snapshot` `edgeHandlesEncoders` | zstd encoder of an edge-handles snapshot file. |
| `store.pool.edge_handles_decoders` | `store/snapshot` `edgeHandlesDecoders` | zstd decoder of an edge-handles snapshot file. |

`search.JohnsonAPSP` has no pool of its own: it borrows from the Dijkstra pool
and is counted by `search.pool.dijkstra.*`.

Two pools on per-row or per-write paths deliberately emit **no** counter,
because the counters regressed their benchmark on the no-op backend
(measurements in
[`docs/benchmarks/sync-pool-counters-2026-12-02-3183/`](benchmarks/sync-pool-counters-2026-12-02-3183/README.md)):

| Pool | Benchmark | ns/op without → with counters |
| --- | --- | --- |
| `cypher` `rowCtxPool` (per-row evaluation context) | `BenchmarkRowCtxPool_Width4` | 43.8 → 48.4 (+10.4 %) |
| `graph/index/count` `Store.tokens` (reader-lock slot token, every applied delta) | `BenchmarkApply_HotSerial` | 12.3 → 15.8 (+28.4 %) |

### MVCC write side (`graph/lpg/paged`, `graph/mvcc`)

Multi-version concurrency control is GoGraph's only concurrency-control
mechanism. The paged engine publishes its write-side series on the store's
metrics interval (`graph/lpg/paged/writemetrics.go`, D575); the waits are
counted where they happen (`graph/mvcc/txwait.go`, `graph/mvcc/claim.go`).
Bucketed series carry the bucket in the NAME, not in a label (see
[Labelled series](#labelled-series)); the bucket set is closed and the names are
built once.

`Commits` and `Aborts` partition the transactions that reached an outcome.
`Conflicts` is a cause and a subset of aborts.

| Metric | Kind | Description |
| --- | --- | --- |
| `lpg.mvcc.writers.active` | gauge | Write transactions in flight. |
| `lpg.mvcc.commits` | gauge | Transactions that published a commit timestamp. |
| `lpg.mvcc.aborts` | gauge | Transactions refused publication. |
| `lpg.mvcc.conflicts.total` | gauge | Cumulative conflicts, sampled with the commit count so the two can be divided without racing two scrapes. |
| `lpg.mvcc.conflicts.total.store.<store>` | gauge | Cumulative conflicts per store. |
| `lpg.mvcc.rings.entries` | gauge | Commit-status entries in use: write transactions in flight, and ended ones that are not purged. Source: `store/undo/purge.go`, set each time the metrics publisher runs. |
| `lpg.mvcc.rings.capacity` | gauge | Entries of the streams that writers use: 256 for each. When none is free for a new transaction, writers are refused with `mvcc.ErrNoUndoStream`. |
| `lpg.mvcc.snapshots.active` | gauge | Open snapshots: readers, and transactions of either kind. |
| `lpg.mvcc.conflict_rate` | gauge | `conflicts / (commits + aborts)`. |
| `lpg.mvcc.commit_waits` | counter | Writers that queued behind an in-flight writer of the same object. |
| `lpg.mvcc.commit_wait_timeouts` / `.commit_wait_cancels` | counter | Those waits that ended at the wait budget (`mvcc.DefaultWaitBudget`) / by the caller's context. |
| `lpg.mvcc.unique_commit_waits` | counter | UNIQUE inserts that waited for a committing transaction holding the same value (D651). |
| `lpg.mvcc.unique_commit_wait_cycles` | counter | Those that would have closed a cycle of committing transactions and doomed themselves instead. |
| `lpg.mvcc.unique_commit_wait_timeouts` / `.unique_commit_wait_cancels` | counter | Those waits that ended at the wait budget / by the caller's context. |

`<store>` is one of `node_labels`, `node_properties`, `node_existence`,
`adjacency`, `edge_types`, `edge_types_by_handle`, `edge_types_by_ordinal`,
`edge_props_by_handle`, `edge_props_by_ordinal`, `node_constraint`, `schema`,
`other` (`graph/mvcc/stores.go`). `schema` counts conflicts on index and
constraint definitions (`store/record` schema store).

Commit latency (`graph/lpg/lpg.go`):

| Metric | Description |
| --- | --- |
| `graph.lpg.ApplyVersioned` | `Graph.ApplyVersioned`: one storage write transaction, `fn` to commit or rollback. |
| `graph.lpg.ApplyVersionedCtx` | The same, with a context: `Graph.ApplyVersionedCtx` and `lpg.Session` writes. |
| `graph.lpg.EndVersionedTx` | `Graph.EndVersionedTx`: the commit or rollback of a transaction opened with `BeginVersionedTx`. |

The durable store's commit is also measured by `store.txn.Commit`; the
client-visible one by `cypher.ExplicitTx.Commit` and `cypher.RunInTx`.

### Further series

The rest of the emission surface. A name without a kind is a latency histogram of the
function it names, with the `.errors` counter described under
[Error counters](#error-counters) where the function returns an error.

`search`:

| Metric | Description |
| --- | --- |
| `search.AStarSource` / `search.BellmanFordSource` / `search.BFSSource` / `search.BiBFSSource` / `search.BidirectionalDijkstraSource` / `search.DFSSource` / `search.DijkstraSource` / `search.KShortestPathsLooplessSource` / `search.YenKShortestSource` | The algorithm of the same name over a `storecsr.Source`. |
| `search.CountTrianglesParallel` / `search.CountTrianglesParallelCtx` / `search.FloydWarshallParallel` / `search.FloydWarshallParallelCtx` / `search.JohnsonAPSPParallel` / `search.JohnsonAPSPParallelCtx` / `search.WCCParallel` / `search.WCCParallelCtx` | The parallel form of the algorithm, without and with context. |
| `search.BFSDirectionOptCtx` / `search.KShortestPathsLooplessCtxWithOpts` | The form with context, and with options. |
| `search.NewSSSP` / `search.SSSP.From` | Construction of a reusable single-source solver, and one query on it. |
| `search.centrality.Closeness` / `search.centrality.ClosenessCtx` / `search.centrality.Eigenvector` / `search.centrality.EigenvectorCtx` / `search.centrality.Harmonic` / `search.centrality.HarmonicCtx` / `search.centrality.Katz` / `search.centrality.KatzCtx` / `search.centrality.WeightedBetweennessParallel` / `search.centrality.WeightedBetweennessParallelCtx` / `search.centrality.PersonalisedPushPageRankSource` | The centrality of that name. |
| `search.centrality.PageRanker.Run` / `search.centrality.PageRanker.RunFrom` | One run of a reusable PageRank solver, from the uniform vector or from a given one. |
| `search.centrality.PageRank.budget.exhausted` | Counter: PageRank calls that ran on one worker because the worker budget had fewer than two slots. |
| `search.community.LabelPropagationLabelsCtx` | Label propagation that returns the labels alone. |

`graph/io` and `graph/lpg`. The failures of a function with a context variant are counted
under the name of that variant:

| Metric | Description |
| --- | --- |
| `graph.io.csv.WriteStore` / `graph.io.dot.WriteStore` / `graph.io.graphml.WriteStore` / `graph.io.graphml.WriteStoreWithProps` / `graph.io.jsonl.WriteStore` / `graph.io.jsonl.WriteStoreWithProps` | Export of a store in the format. |
| `graph.io.csv.ImportStore` / `graph.io.graphml.ImportStore` / `graph.io.jsonl.ImportStore` | Import into an open store. |
| `graph.io.csv.BuildStore` / `graph.io.graphml.BuildStore` / `graph.io.jsonl.BuildStore` | Creation of a store from a file. |
| `graph.io.csv.ReadIntoCtx.errors` / `graph.io.csv.WriteCtx.errors` / `graph.io.csv.WriteStoreCtx.errors` / `graph.io.dot.WriteCtx.errors` / `graph.io.dot.WriteStoreCtx.errors` / `graph.io.graphml.ReadIntoCtx.errors` / `graph.io.graphml.ReadWithPropsCtx.errors` / `graph.io.graphml.WriteCtx.errors` / `graph.io.graphml.WriteWithPropsCtx.errors` / `graph.io.graphml.WriteStoreCtx.errors` / `graph.io.graphml.WriteStoreWithPropsCtx.errors` / `graph.io.jsonl.ReadIntoCtx.errors` / `graph.io.jsonl.ReadWithPropsCtx.errors` / `graph.io.jsonl.WriteCtx.errors` / `graph.io.jsonl.WriteWithPropsCtx.errors` / `graph.io.jsonl.WriteStoreCtx.errors` / `graph.io.jsonl.WriteStoreWithPropsCtx.errors` | Counter: calls that returned an error. |
| `graph.lpg.ApplyDurable` | One call of `Graph.ApplyDurable`. |

`cypher`:

| Metric | Description |
| --- | --- |
| `cypher.BeginTx` / `cypher.BeginReadTx` | Opening of an explicit transaction. |
| `cypher.BeginTx.opened` / `cypher.BeginReadTx.opened` | Counter: explicit transactions opened. |
| `cypher.ExplicitTx.Exec` / `cypher.ExplicitTx.Commit` / `cypher.ExplicitTx.Rollback` | One call on an explicit transaction. |
| `cypher.ExplicitTx.committed` / `cypher.ExplicitTx.rolledBack` | Counter: explicit transactions that ended that way. |
| `cypher.ExplicitTx.serializationConflicts` / `cypher.RunInTx.serializationConflicts` | Counter: commits of an explicit transaction, and attempts of an autocommit statement, refused with `ErrSerializationConflict`. |
| `cypher.RunInTx.mergeUniqueRaceRetries` | Counter: autocommit statements run again because a `MERGE` lost the creation of a UNIQUE value to another transaction. |
| `cypher.plan_tree.builds` / `cypher.plan_tree.dropped` | Counter: operator trees built to be used again by later executions of a cached read statement, and such trees given up: after an end that was not clean, or because the indexes changed. An execution that uses a kept tree writes neither. |
| `cypher.kept_rows.stored` / `cypher.kept_rows.replayed` | Counter: nodes whose inner rows a join kept, and outer rows that were answered from them ([when](cypher.md#when-the-rows-of-a-join-are-kept)). Written when the statement ends. |
| `cypher.snapshotTooOld` | Counter: statements that failed because their snapshot was withdrawn. |
| `cypher.Run.panics` / `cypher.RunInTx.panics` / `cypher.Explain.panics` / `cypher.ExplainLogical.panics` / `cypher.ExplainTable.panics` / `cypher.Profile.panics` / `cypher.ProfileTable.panics` / `cypher.ExplicitTx.Exec.panics` / `cypher.ExplicitTx.finish.panics` | Counter: panics turned into an error of the call. `finish` is the commit of an explicit transaction. |
| `cypher.memory.admission.wait` | Latency: time a statement waited for memory before it ran. |
| `cypher.memory.rejected.admission` / `cypher.memory.rejected.pool` / `cypher.memory.rejected.statement` | Counter: statements refused before they ran, because the pool was exhausted while they grew, or because of `MaxStatementMemory`. |
| `cypher.parser.prediction_cache.resets` | Counter: times the parser replaced what it remembers of the grammar by new tables, because it had passed its bound. Ordinary workloads never do it. |
| `cypher.expr.regex_cache.bytes` | Gauge: size of the patterns in the `=~` cache. |
| `cypher.exec.columnar_filter.batch` | Counter: chunks filtered column by column. |
| `cypher.expand_intersect.engaged` | Counter: cyclic patterns closed by an intersection (`EngineOptions.EnableCyclicIntersect`). |
| `cypher.stats.paged.load_errors` | Counter: planner statistics that could not be read; the statement is planned without them. |

`bolt/server`. Open connections are `accepted` - `closed`, open explicit transactions
`opened` - `closed`:

| Metric | Description |
| --- | --- |
| `bolt.server.conn.accepted` / `bolt.server.conn.closed` | Counter: connections admitted, and those of them that ended. |
| `bolt.server.conn.rejected` | Counter: connections refused because `Options.MaxConnections` were open. |
| `bolt.server.conn.panics` | Counter: panics contained in the goroutines of a connection, in the accept loop and at shutdown, a panic of the host's logger included. |
| `bolt.server.tx.opened` / `bolt.server.tx.closed` | Counter: explicit transactions opened, and ended in any way. |
| `bolt.server.tx.abandoned` | Counter: transactions still open when their connection ended. Part of `closed`, as are the next three. |
| `bolt.server.tx.timedout` | Counter: transactions rolled back at their total time limit. |
| `bolt.server.tx.idlereaped` | Counter: transactions rolled back because no message came for `Options.MaxTxIdleTime`. Not part of `timedout`. |
| `bolt.server.tx.terminated` | Counter: transactions ended with `Server.TerminateTransaction`. |
| `bolt.server.tx.quotarejected` | Counter: `BEGIN`s refused because the principal held `Options.MaxOpenTxPerPrincipal` transactions. |
| `bolt.server.HandleMessage.message.<type>` | Latency of one message, by message type. |

`store`:

| Metric | Description |
| --- | --- |
| `store.csrfile.ExportFromStore` | One export of a snapshot to a csrfile. |
| `store.txn.enterWriter.errors` | Counter: `Begin` calls whose context ended while they waited. |
| `store.wal.AppendRun` / `store.wal.SyncBuffered` / `store.wal.DecodePaged` | One append of a run of records, one sync of what is buffered, and the decoding of one frame of a paged log. |
| `store.wal.AppendRecordFPI.errors` / `store.wal.AppendRecordRun.errors` / `store.wal.MarkCheckpoint.errors` / `store.wal.MarkFormatCurrent.errors` / `store.wal.ReclaimSegments.errors` | Counter: failures of the function. |
| `store.wal.ReclaimSegments.segments` | Counter: segments removed below a checkpoint. |
| `store.wal.Open.tornTailDiscarded` | Counter: opens that cut an incomplete end off the last segment. |
| `store.wal.Open.rewrittenBytes` | Counter: bytes at the end of the log that an open wrote again because nothing proved that they were durable. It does not move at an open after a clean close; the first open of a copy writes the last segment again. |
| `store.wal.fill.errors` | Counter: writes of zeros after the last record that failed, for example on a full disk. The commit goes on; the segment gets no more zeros. |
| `store.wal.Decode.tornMasksData` | Counter: damaged frames with a valid frame inside the bytes they claim; reported as corruption, not as a torn end. |
| `store.wal.Decode.embedScanBudgetExceeded` | Counter: searches for such a frame that reached their work limit. |
| `store.wal.segment.prepareErrors` | Counter: segments that could not be created in advance; the writer creates the segment itself. |
| `store.wal.migrate.started` / `store.wal.migrate.sealed` / `store.wal.migrate.legacyStubbed` | Counter: steps of the conversion of a single-file log to segments: begun, old file sealed, old file replaced. |

The legacy snapshot format is read and written by the migration of an old store, and by
nothing else:

| Metric | Description |
| --- | --- |
| `store.snapshot.LoadSnapshotFull` / `store.snapshot.ReadConstraints` / `store.snapshot.ReadEdgeHandles` / `store.snapshot.ReadIndexDefs` / `store.snapshot.ReadLabels` / `store.snapshot.ReadMapperBytes` / `store.snapshot.ReadMapperString` / `store.snapshot.ReadProperties` / `store.snapshot.ReadTombstones` / `store.snapshot.RestoreEdgeHandles` / `store.snapshot.RestoreProperties` | Reading of the whole snapshot, or of one component. |
| `store.snapshot.WriteCapture` / `store.snapshot.WriteConstraints` / `store.snapshot.WriteIndexDefs` / `store.snapshot.WriteMapper` / `store.snapshot.WriteMapperString` / `store.snapshot.WriteTombstones` | Writing of the whole snapshot, or of one component. |
| `store.snapshot.StreamComponent.errors` / `store.snapshot.WriteSnapshotFullCtx.errors` | Counter: failures of the function. |
| `store.snapshot.LoadManifest.unverified` | Counter: manifests without a checksum trailer, accepted as they are. |
| `store.snapshot.ReadLabels.legacyPerPair` | Counter: label files of the version that kept one type for each pair of nodes. |
| `store.snapshot.ApplyProperties.unresolved` | Counter: property records skipped because their key or value cannot be decoded. |
| `store.snapshot.WriteCSR.weightAllZeroElided` / `store.snapshot.WriteCSR.weightNotPersistable` | Counter: weights left out because all are zero, and writes refused because the weights have no codec. |
| `store.snapshot.WriteLabels.skippedEmptyRegistry` / `store.snapshot.WriteProperties.skippedEmptyRegistry` | Counter: writes that visited no node because the graph has no label, or no property key. |
| `internal.migrate.Migrate` / `internal.migrate.ScanTail` / `internal.migrate.ReplayTail` | The migration, the reading of the log after the snapshot, and its replay. |
| `internal.migrate.ReplayTail.txns` / `internal.migrate.ReplayTail.absentHandle` | Counter: transactions replayed, and operations on a relationship that is no longer there. |
| `store.recovery.Decode` / `store.recovery.OpenTail` / `store.recovery.ScanTail` | Decoding of a legacy operation, opening and scan of a legacy log. |
| `store.recovery.ScanTail.commitAnnex` / `store.recovery.ScanTail.committedTxnCorruptOp` / `store.recovery.ScanTail.txnTooLarge` | Counter: scans ended by a commit record that cannot be decoded, by such an operation of a committed transaction, or by a transaction above the size limit. |
| `store.recovery.ScanTail.missingWeightCodec` / `store.recovery.ScanTail.orphanedOps` | Counter: weighted operations read without a codec, and those of transactions that never committed. |
| `store.recovery.openCodec.missingSnapshot` / `store.recovery.openCodec.olderSnapshotThanCheckpoint` / `store.recovery.openCodec.snapshotWALMismatch` | Counter: legacy logs whose start is gone and whose snapshot is absent, those with a snapshot older than the last checkpoint, and those the snapshot does not reach. |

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

func install() { metrics.SetBackend(&myBackend{}) }
```

A panic of the backend loses its event and changes nothing else: the statement, the commit or
the background goroutine that emitted it goes on. It is logged with its stack through
`slog.Default`, at most once a minute.

A backend must not call `runtime.Goexit`, which nothing can stop. When it ends a background goroutine of the
library in that way, the goroutine reports it as a panic, in the log and in its `.panics` counter, and with the same
effect: the store stops where the table of its counter says so. The page reclaimer reports it through `Health`.

**The methods of a backend must return soon and must not call the engine.** They run on the goroutines of the engine,
some of them inside a commit: a commit that a backend makes waits for the commit that called it, and for ever.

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

---

*Last reviewed: 2026-12-31 against commit `405c24af`: the metrics of the planner's estimates and `cypher.pool.path_arena`; at `da50eb08`: the paragraph on `runtime.Goexit`; at `b146f72d` the metric names that the code gained or lost since `b581f3d6`, and the section on the backend; the other names were last checked in both directions at `b581f3d6`, and the other descriptions as the scope note at the top says. This document's freshness is checked by `scripts/check_doc_freshness.sh`, run locally.*
