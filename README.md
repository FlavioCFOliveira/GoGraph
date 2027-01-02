# GoGraph

A Go module for graph persistence, manipulation, and fast search. Its paged
storage engine — opened by `store.OpenCtx`, and run by `lpg.New` in a
temporary directory — keeps nodes, relationships, labels, properties and
indexes in 16 KiB pages on disk, behind a page cache whose size is fixed at
open, so a store can be larger than RAM. Single-source and
point-to-point searches can read the store through its cursors; whole-graph
algorithms run over a CSR projection of the store held in RAM, or, for the
semi-external BFS and PageRank of `search/extern`, over a memory-mapped
csrfile export.

## Status

**Current release: `v0.21.0`.** This is the project's **twenty-eighth
release**, published at a pre-1.0 baseline: under Semantic Versioning a
`0.y.z` version signals that the public API is **not yet stable** and may
change without a major bump while the module matures toward `1.0.0`.
`v0.21.0` is a pre-1.0 **MINOR** release of **21 commits**: sprint 390
(*Correct the known problems after v0.20.0*) and weighted Leiden community
detection (pull request #38).

**It breaks neither the API nor the format on disk of `v0.20.0`.** It
corrects `datetime.statement()`, `datetime.transaction()` and their kin,
which gave another instant in each row; values that an earlier version
stored from them can be wrong. It makes joins and patterns through nodes
with many relationships faster. Rows without `ORDER BY` can come in another
order.

**From `v0.19.0` or earlier:** `v0.20.0` replaced the storage engine, so a
store needs an offline conversion with `cmd/gograph-migrate`, and a program
needs changes: see [docs/migration-v1.md](docs/migration-v1.md) and the
[release notes of `v0.20.0`](release-notes/v0.20.0.md). `v0.19.0` can have
damaged data without an error; those notes say what to look for.

The two compliance invariants remain in force: the module is **100 %
openCypher TCK-compliant at the execution level** (**3 897/3 897
scenarios**; `tckExecutionBaseline` is unchanged) and **100 %
ACID-compliant**.

The module uses the conventional Go path
`github.com/FlavioCFOliveira/GoGraph` and is fetchable with
`go get github.com/FlavioCFOliveira/GoGraph@v0.21.0`. See
[CHANGELOG.md](CHANGELOG.md) and
[release-notes/v0.21.0.md](release-notes/v0.21.0.md) for the full release
narrative, the behaviour changes a caller must know about, and what the
release does **not** establish.

### Core graph (`graph/`)

- `github.com/FlavioCFOliveira/GoGraph/graph` — generic node identifiers and the `Graph[N, W]`
  contract.
- `github.com/FlavioCFOliveira/GoGraph/graph/adjlist` — mutable, sharded adjacency-list backend
  with copy-on-write snapshots and lock-free reads. It stores a directed
  multigraph: every edge is one directed relationship, and parallel edges and
  self-loops are kept. Every edge slot carries a stable identity. It has
  no persistence, no transactions and no version history.
- `github.com/FlavioCFOliveira/GoGraph/graph/mvcc` — the concurrency-control substrate: a
  transaction clock and shared commit records, a contiguous commit frontier,
  the reclamation horizon and watermark, `Gate` (a weak/strong admission gate),
  and `ErrSerializationConflict`. New in `v0.11.0`; MVCC is the module's only
  concurrency-control mechanism and is armed by `lpg.New`.
- `github.com/FlavioCFOliveira/GoGraph/graph/csr` — immutable Compressed Sparse Row view for
  read-mostly analytics; `BuildSymmetric` projects it to the undirected view that
  undirected algorithms read.
- `github.com/FlavioCFOliveira/GoGraph/graph/generation` — atomic pointer swap for snapshot
  rotation across readers/writers.
- `github.com/FlavioCFOliveira/GoGraph/graph/lpg` — Labelled Property Graph model (vertex and
  edge labels, typed properties; `PropertyValue` covers string,
  int64, float64, bool, time.Time, []byte, list ([]PropertyValue), temporal (`Temporal`) and point (`Point`)).
- `github.com/FlavioCFOliveira/GoGraph/graph/lpg/schema` — optional type schema with `Validate`.
- `github.com/FlavioCFOliveira/GoGraph/graph/index` — `Manager` coordinating named indexes and
  fanning out `Change` events to subscribers.
- `github.com/FlavioCFOliveira/GoGraph/graph/index/label` — Roaring-bitmap inverted label index.
- `github.com/FlavioCFOliveira/GoGraph/graph/index/hash` — sharded hash exact-match property
  index.
- `github.com/FlavioCFOliveira/GoGraph/graph/index/btree` — order-preserving B+ tree range
  property index (backs the Cypher range-predicate index seek).
- `github.com/FlavioCFOliveira/GoGraph/graph/index/bsi` — bit-sliced index over one integer
  node property: range predicates and `sum`, `min`, `max` and `count` answered by bitmap
  arithmetic (backs `OPTIONS {indexType: 'bsi'}`).
- `github.com/FlavioCFOliveira/GoGraph/graph/index/relprop` — catalogue entries of the
  relationship-property and relationship-type (LOOKUP) indexes, which the store keeps.
- `github.com/FlavioCFOliveira/GoGraph/graph/query` — fluent `MATCH`-style pattern engine.
- `github.com/FlavioCFOliveira/GoGraph/graph/io/csv` · `graph/io/graphml` · `graph/io/dot` ·
  `graph/io/jsonl` — interchange formats for CSV, GraphML, DOT,
  and JSON Lines.
- `github.com/FlavioCFOliveira/GoGraph/ds` — disjoint-set (union-find) primitive.
- `github.com/FlavioCFOliveira/GoGraph/metrics` — the observability seam: `SetBackend` plus
  counters, gauges, latency histograms and `Time`. Every cache, pool and bounded
  queue publishes utilisation through it, as does the MVCC substrate (writers in
  flight, outcomes, conflicts by store, version-chain depth, vacuum latency,
  horizon utilisation). Wire-up in [docs/metrics.md](docs/metrics.md).

### Search and analytics (`search/`)

- `github.com/FlavioCFOliveira/GoGraph/search` — traversal and path-finding algorithms (BFS,
  iterative DFS, Dijkstra, Bellman-Ford, A\*, bidirectional BFS,
  Yen k-shortest, topological sort (Kahn), Tarjan SCC, biconnected
  components, Eulerian path, APSP).
- `github.com/FlavioCFOliveira/GoGraph/search/centrality` — Brandes betweenness, PageRank
  (parallel pull-formulation over a reverse-CSR on large graphs,
  bit-identical to the serial path), personalised PageRank.
- `github.com/FlavioCFOliveira/GoGraph/search/community` — Leiden, weighted Leiden, label propagation.
- `github.com/FlavioCFOliveira/GoGraph/search/flow` — Dinic, Edmonds-Karp, push-relabel,
  Stoer-Wagner, min-cost max-flow.
- `github.com/FlavioCFOliveira/GoGraph/search/extern` — semi-external BFS and PageRank over
  Tier 2 csrfile readers.

### Storage and persistence (`store/`)

- `github.com/FlavioCFOliveira/GoGraph/store/wal` — Write-Ahead Log with CRC32C framing.
- `github.com/FlavioCFOliveira/GoGraph/store/snapshot` — atomic on-disk snapshot directories of
  the legacy format; the storage engine does not use them, the migration
  (`cmd/gograph-migrate`) reads them.
- `github.com/FlavioCFOliveira/GoGraph/store/txn` — transactional API
  (Begin/Commit/Rollback). **Independent write transactions run concurrently**:
  the single-writer semaphore was retired in `v0.11.0`, so a write-write
  collision is *detected* by MVCC first-updater-wins and returned as a retriable
  error wrapping `mvcc.ErrSerializationConflict`, rather than prevented by
  exclusion.
- `github.com/FlavioCFOliveira/GoGraph/store/checkpoint` — fuzzy checkpoints: writes back the dirty
  pages the WAL describes and moves the redo position forward.
- `github.com/FlavioCFOliveira/GoGraph/store/recovery` — on open, redoes the WAL from the last
  checkpoint into the data pages and queues unfinished transactions for rollback
  through their undo records.
- `github.com/FlavioCFOliveira/GoGraph/store/csrfile` — mmap-backed Tier 2 CSR file format,
  writer, reader, `Reinterpret` zero-copy helper, deterministic
  fixture generator.
- `github.com/FlavioCFOliveira/GoGraph/store/bulk` — high-throughput bulk loading that
  bypasses the transactional write path, in two forms: `bulk.Build` creates a
  paged store in an empty directory from streams of nodes (keys, labels,
  properties) and relationships (types, weights, properties), with indexes and
  constraints, and is what `cmd/gograph-import` runs; `bulk.Loader` takes
  adjacency only (no labels, no properties) and produces a Tier 2 csrfile.

### Cypher engine (`cypher/`)

- `github.com/FlavioCFOliveira/GoGraph/cypher` — openCypher-compatible parser, planner, and
  execution engine; WAL-durable writes via `NewEngineWithStore`. An explicit read
  transaction (`BeginReadTx`) is **snapshot isolated across all of its
  statements**; an explicit write transaction (`BeginTx`) holds no lock, so two
  clients can hold open write transactions and both make progress.
  Every statement sees **every commit acknowledged before it began**, to whatever
  caller.
- `github.com/FlavioCFOliveira/GoGraph/cypher/parser` · `cypher/ast` · `cypher/sema` ·
  `cypher/ir` · `cypher/exec` — parser-to-execution
  pipeline with plan-cache, `EXPLAIN` of the **physical** plan, `PROFILE` with
  per-operator rows, time, db-hits, rows-removed-by-filter and the planner's
  estimate beside the measurement — an uncounted db-hits figure renders `?`,
  never `0` — and per-statement write-effect counters (`Result.Counters`).
- `github.com/FlavioCFOliveira/GoGraph/cypher/funcs` · `cypher/procs` — built-in functions and
  procedures.
- `github.com/FlavioCFOliveira/GoGraph/cypher/tck` — openCypher TCK harness (parser 100 %,
  execution 100 % — 3 897/3 897 scenarios; see
  [docs/tck/DIVERGENCES.md](docs/tck/DIVERGENCES.md)).

### Bolt server (`bolt/`)

- `github.com/FlavioCFOliveira/GoGraph/bolt/proto` · `bolt/packstream` — Bolt v5 protocol and
  PackStream encoding (v5.0–v5.6 preferred; v4.4 fallback).
- `github.com/FlavioCFOliveira/GoGraph/bolt/server` — TCP server compatible with
  `neo4j-go-driver` v5 and `cypher-shell`, with TLS certificate
  hot-reload and graceful shutdown. Nodes, relationships and paths are sent as
  Bolt **structures** (so the official driver materialises them as
  `dbtype.Node`/`Relationship`/`Path`), a statement sees every commit acknowledged
  before it over any connection, and open transactions are **operable** — bounded by
  idle time and per-principal count, and listable and terminable through an
  operator API. Engine-wide memory ceilings are bounded by default and derived
  from a container's cap where one exists.

**To run GoGraph in production, start with [docs/production.md](docs/production.md)**: configuration, limits,
monitoring, backup, upgrade and the known limits.

Subsystem references: [docs/persistence.md](docs/persistence.md)
(opening a store, durability, recovery, backup and restore, stopped stores, upgrade) · [docs/tier2.md](docs/tier2.md) (csrfile)
· [docs/io.md](docs/io.md) (interchange formats)
· [docs/algorithms.md](docs/algorithms.md) (algorithms catalogue)
· [docs/cypher.md](docs/cypher.md) (Cypher engine)
· [docs/bolt.md](docs/bolt.md) (Bolt server)
· [docs/migration-v1.md](docs/migration-v1.md) (migrating a previous-engine store)
· [docs/operations-larger-than-ram.md](docs/operations-larger-than-ram.md) (operating a store larger than RAM)
· [docs/semver.md](docs/semver.md) (versioning, format versions,
[supported platforms](docs/semver.md#supported-platforms)).

## Examples

The `examples/` directory and its example programs were removed in `678ffd0e`,
during the switch to the paged storage engine; the module currently ships no
example programs. The runnable `Example` functions in the packages' test files
remain, for example in [`cypher/example_test.go`](cypher/example_test.go).

## Getting Started

The programs below hold their data in memory. For a store on disk, see
[docs/persistence.md](docs/persistence.md#3-opening-a-store); for Cypher,
[docs/cypher.md](docs/cypher.md#quick-start).

```go
package main

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

func main() {
	a := adjlist.New[string, int64](adjlist.Config{})
	a.AddEdge("Lisbon", "Madrid", 624)
	a.AddEdge("Lisbon", "Paris", 1737)
	a.AddEdge("Madrid", "Paris", 1274)
	a.AddEdge("Madrid", "Rome", 1969)
	a.AddEdge("Paris", "Rome", 1422)

	c := csr.BuildFromAdjList(a)
	src, _ := a.Mapper().Lookup("Lisbon")

	d, err := search.Dijkstra(c, src)
	if err != nil {
		panic(err)
	}
	for _, city := range []string{"Madrid", "Paris", "Rome"} {
		id, _ := a.Mapper().Lookup(city)
		dist, _ := d.Distance(id)
		fmt.Printf("Lisbon -> %s : %d km\n", city, dist)
	}
}
```

## Workflow

Development runs as repeated iterations of `Analyse -> write all the
code in bulk -> test those changes`, until the objectives are met. The
work is specified before the first iteration and documented once the
objectives are met, and it stays focused on what is required without
reaching beyond it. Sprint planning lives in the local `rmp` CLI
roadmap.

Each iteration tests the changes just made: the packages under change
and any component whose stability those changes can foreseeably affect.
The full pipeline is reserved for the close of a sprint and for every
push, and runs from the `Makefile` `ci` target:

```
make ci
```

The pipeline runs, in this order, `go mod tidy`, `gofmt`, `go vet`,
`go build`, `govulncheck`,
`golangci-lint run`, and then the three test phases — the
uninstrumented phase, the serial timing phase, and the short test
layer under the race detector (`go test -race` over every package). The order is
deliberate: every check that concludes in seconds runs before any test
phase, so a lint or vet failure costs seconds rather than the whole
suite, and the module suite runs **exactly once**. It must be green
before a sprint is closed and before anything is pushed.

**Coverage is measured, not gated automatically.** The coverage gate
(`cover-gate`) enforces **≥ 85 % aggregate** and **≥ 75 % per-package**
statement coverage, unchanged, but it is no longer a member of
`make ci` — run `make cover-gate` when coverage is the question. It
ran the whole module suite a second time, and a release is gated on
correctness, never on a quality metric.

## Performance

The record of this release is [docs/benchmarks/v0.21.0.md](docs/benchmarks/v0.21.0.md), with the hosts and sources of
every figure. No benchmark campaign was run for the tag.

**`v0.21.0` changes single query shapes.** A join that comes to the same node many times took 32 s instead of 49 s (question Q076 of
Portal BASE over synthetic data, x86-64). The delete of one relationship at a node with 50,000, by an indexed key of the other end, took 18 us
instead of 37 ms (Apple M4).

**The engine of `v0.20.0` against `v0.19.0`** ([record](docs/benchmarks/v0.20.0.md)), measured before sprint 388 and not repeated
(new divided by old, for stores of 10,000 and of 1,000,000 nodes and relationships, on a Raspberry Pi):

| | Factor |
|---|---|
| Point lookup by index | 1.7 and 1.8 |
| Scan with a filter | 5.3 and 2.6 |
| Durable single commits | about 1 |
| Store on disk | 5.0 and 3.5 |
| Open of the larger store | 5.84 s to 21 ms |
| Peak memory of reads, larger store | 0.50 |

**Sprint 388**, also in `v0.20.0`, then cut the time of 14 LDBC reads to 0.21 to 0.36, and that of 93 Portal BASE questions to 0.59 on
average, against the commit before it (Apple M4, data on a RAM drive). A statement whose plan is not in the cache became 12 %
slower: use parameters.

Per-release reports live in [docs/benchmarks/](docs/benchmarks/), one per tag;
per-change tracking is in [docs/benchmarks/history/](docs/benchmarks/history/)
with the narrative ledger at
[history/LEDGER.md](docs/benchmarks/history/LEDGER.md). To measure a change:
`make bench BENCH_PATTERN=. BENCH_COUNT=5`, [docs/profiling.md](docs/profiling.md) and
[docs/benchmark-framework.md](docs/benchmark-framework.md).

## Module Layout

```
graph/                    — core types: NodeID, Graph[N,W] contract, sharded Mapper
graph/adjlist             — mutable copy-on-write adjacency list
graph/csr                 — immutable Compressed Sparse Row snapshot (reader-side)
graph/generation          — refcount-protected Publisher for atomic snapshot rotation
graph/mvcc                — transaction clock, commit records, commit frontier, reclamation
                            horizon/watermark, Gate, ErrSerializationConflict
graph/lpg                 — labelled property graph (labels + typed properties)
graph/lpg/schema          — declarative type schema with Validate
graph/index               — Manager fanning out Change events to subscribers
graph/index/label         — Roaring-bitmap inverted label index
graph/index/hash          — sharded hash exact-match property index
graph/index/btree         — order-preserving range property index
graph/index/bsi           — bit-sliced integer property index (ranges and aggregates)
graph/index/relprop       — catalogue entries of the relationship indexes
graph/query               — fluent MATCH-style pattern engine
graph/io/csv              — edge-list CSV reader and writer
graph/io/graphml          — GraphML XML reader and writer
graph/io/dot              — Graphviz DOT writer
graph/io/jsonl            — JSON Lines reader and writer

search/                   — traversal and path-finding over CSR (BFS, DFS, Dijkstra,
                            Bellman-Ford, A*, BiBFS, Yen, APSP, BCC, Eulerian, ...)
search/centrality         — Brandes betweenness, PageRank, personalised PageRank
search/community          — Leiden, weighted Leiden, label propagation
search/extern             — semi-external BFS/PageRank over a Tier 2 reader
search/flow               — Dinic, Edmonds-Karp, push-relabel, Stoer-Wagner, MCMF

store/wal                 — versioned, CRC32C-checksummed Write-Ahead Log
store/snapshot            — legacy-format snapshot directories, read by the migration only
store/txn                 — transactions (Begin/Commit/Rollback); writers run CONCURRENTLY,
                            collisions detected by MVCC rather than prevented
store/checkpoint          — fuzzy checkpoints: dirty-page write-back, redo position advance
store/recovery            — WAL redo from the last checkpoint on open; unfinished
                            transactions rolled back through their undo records
store/csrfile             — mmap'd Tier 2 CSR file format (versioned, 64-byte aligned)
store/bulk                — bulk loading: bulk.Build → paged store; bulk.Loader → Tier 2 csrfile

cypher/                   — openCypher parser, planner and execution engine; snapshot-isolated
                            read transactions, lock-free write transactions, Session (RYOW)
cypher/parser · ast · sema · ir · exec
                          — parser-to-execution pipeline: plan cache, physical-plan EXPLAIN,
                            PROFILE with per-operator rows/time/db-hits/removed/estimate,
                            write counters
cypher/funcs · procs      — built-in functions and procedures
cypher/tck                — openCypher TCK harness (execution 100 %, 3 897/3 897)

bolt/proto · packstream   — Bolt v5 protocol and PackStream encoding
bolt/server               — TCP server for neo4j-go-driver v5 / cypher-shell; TLS hot-reload,
                            per-connection Session, operable + bounded transactions

ds/                       — supporting data structures (Union-Find, ...)
metrics/                  — public observability seam (SetBackend, counters, gauges, latency)

cmd/gograph-import        — offline CSV → paged store importer (store/bulk.Build)

bench/ldbc                — LDBC SNB SF1 / SF10 benchmark harness
bench/dimacs9             — DIMACS 9 USA-road SSSP benchmark
bench/rmat                — RMAT power-law graph generator
bench/soak                — 4-hour mixed-workload reliability soak harness
bench/comparison          — head-to-head harnesses: three-way vs Neo4j and Memgraph over Bolt
                            (throughput, CPU via cgroup counters, memory, concurrency), plus
                            NetworkX and SuiteSparse:GraphBLAS/LAGraph baselines

internal/metrics          — observability implementation behind the public metrics/ facade;
                            external consumers import metrics/, not this
internal/stress           — concurrency stress test suite (CI under -race)
internal/shapegen         — graph shape generators (trivial, classic, random models, adversarial)
internal/invariants       — graph invariant checkers (connected, DAG, bipartite, distance bound)
internal/testfs           — FS fault-injection wrapper (ENOSPC, partial write, fsync delay)
internal/crashinject      — subprocess crash-injection harness (SIGKILL breakpoints)
internal/subproc          — cross-process test helper (re-exec, mode dispatch)
internal/goldens          — golden-file assertion helper with -update and atomic write

See [docs/test-battery.md](docs/test-battery.md) for the production-readiness
test battery guide and the add-new-shape recipe.

```

## Labelled Property Graph + Query Example

The same code runs as `Example_labelledPropertyGraph` in
[`cypher/example_test.go`](cypher/example_test.go), so `go test ./cypher`
compiles it and checks its output.

```go
package main

import (
	"context"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func main() {
	g, err := lpg.New[string, float64](lpg.Config{}, codec.String(), codec.Float64Weight())
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	defer func() { _ = g.Close() }()

	for _, err := range []error{
		g.SetNodeLabel("alice", "Person"),
		g.SetNodeLabel("alice", "Admin"),
		g.SetNodeProperty("alice", "age", lpg.Int64Value(30)),
		g.SetNodeLabel("bob", "Person"),
		g.AddEdgeLabeled("alice", "bob", 1, "KNOWS"),
	} {
		if err != nil {
			fmt.Println("error:", err)
			return
		}
	}

	eng := cypher.NewEngine(g)
	res, err := eng.Run(context.Background(),
		"MATCH (a:Admin {age: 30})-[:KNOWS]->(b:Person) RETURN a.age AS age, count(b) AS friends", nil)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	defer res.Close()
	for res.Next() {
		rec := res.Record()
		fmt.Println("age:", rec["age"], "friends:", rec["friends"])
	}
	if err := res.Err(); err != nil {
		fmt.Println("error:", err)
	}
	// Output: age: 30 friends: 1
}
```

## Security

Vulnerability reports follow the process documented in
[SECURITY.md](SECURITY.md). **Report privately through GitHub Security
Advisories** —
<https://github.com/FlavioCFOliveira/GoGraph/security/advisories/new>. Please do
not open a public issue for a suspected vulnerability; if you cannot use
Security Advisories, open an issue containing **no vulnerability details**, only
a request for a maintainer to open a private advisory. SECURITY.md states the
response targets (48 h acknowledgement, 5 business days to triage, 30 days to a
fix under embargo, 90-day coordinated disclosure) and the scope.

## License

GoGraph is distributed under the [MIT License](LICENSE).
