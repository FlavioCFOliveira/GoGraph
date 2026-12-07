# The GoGraph benchmark framework

This guide describes the macro benchmark framework under `bench/perf` and its
command, `cmd/gograph-bench`. The task catalogue at the end is generated from
the code, and two gates in `cmd/gograph-bench` keep this guide and the code
consistent (see [Gates](#gates)). The design decisions, the Lucene principle
map and the weakness map are in
[`design-benchmark-framework.md`](design-benchmark-framework.md).

## 1. Purpose

The framework measures the performance of every GoGraph component with one
generic engine:

* a benchmark is a **workload script** (`.bench`), parsed by
  `bench/perf/script` and bound by `perf.Bind` against an explicit
  `perf.Registry` of task types;
* the engine (`perf.Engine.Run`) runs the bound plan and streams **one record
  per measured execution** to a sink;
* reports (`bench/perf/report`) are **views over those records**;
* sampling and comparison run **separate processes**
  (`bench/perf/sample`), and the statistics come from the external
  `benchstat` binary.

It is the macro layer. The `go test` benchmarks of the module are the micro
layer; `gograph-bench micro` runs them across separate processes.

| Package | Responsibility |
|---|---|
| `bench/perf` | task contract, registry, bind, engine |
| `bench/perf/script` | `.bench` grammar, AST, canonical printer |
| `bench/perf/stats` | latency histogram, summaries, allocation samples, peak RSS |
| `bench/perf/feed` | seeded, rewindable inputs partitioned by worker |
| `bench/perf/fixture` | deterministic graph fixtures and their fingerprints |
| `bench/perf/report` | sink, views, `bench.txt`, run header |
| `bench/perf/sample` | `sample`, `compare` and `micro` across processes |
| `bench/perf/publish` | release load-test section from a sample directory |
| `bench/perf/cli` | the command line, the full registry, exit codes |
| `bench/perf/perftest` | test helper: runs a script in-process |
| `bench/perf/tasks/*` | the task families |
| `internal/benchseed` | gate against unseeded randomness in `go test` benchmarks |

## 2. Storage rules

* **`-data`** holds the graph data files: fixtures, store directories, WAL
  files. It belongs on the RAM drive.
* **`-out`** holds the outputs: records, reports, samples, test binaries built
  by `micro`. It belongs on `/Volumes/DataAUX`, as do the `gograph-bench`
  binaries passed to `compare`.
* The CLI refuses `-out` inside `-data` and refuses two directories on one
  mount (exit 2).
* `data.dir` is set from `-data`; a `-set data.dir=…` override is refused.
* Results measured on the RAM drive describe the code path. They support no
  conclusion about production fsync cost; the durability family writes that
  notice into every run header (`durability.notice`).

## 3. Running

```sh
R=/Volumes/<ram>/bench; O=/Volumes/DataAUX/bench
go run ./cmd/gograph-bench list                       # task types and properties
go run ./cmd/gograph-bench parse bench/perf/scripts/selftest.bench
go run ./cmd/gograph-bench run -data $R -out $O/run1 bench/perf/scripts/selftest.bench
```

The Makefile wraps the three sampling commands. Each target fails with a
message when a required variable is missing; `N` is optional (the tool's
default is 6).

| Target | Runs |
|---|---|
| `make bench-perf SCRIPT=<file.bench> DATA=<dir> OUT=<dir> [N=K]` | `gograph-bench sample` |
| `make bench-perf-compare BASE=<bin> CAND=<bin> SCRIPT=<file.bench> DATA=<dir> OUT=<dir> [N=K]` | `gograph-bench compare` |
| `make bench-micro PKGS=<patterns> DATA=<dir> OUT=<dir> [MICRO_BENCH=<re>] [N=K]` | `gograph-bench micro` |

The targets run the tool with `go run ./cmd/gograph-bench` (`BENCH_TOOL`), so
the binary is built under `GOTMPDIR`.

## 4. Script language

A script is a property header, a line holding only `---`, and a body. A file
without `---` is all body. `#` starts a comment. Every error carries
`name:line:col`. Scripts are at most 1 MiB, and sequences nest at most 64
deep.

### 4.1 Header

```
# Every script sets its seed: a run never invents one.
seed = 20261207
scale = tiny
workers = sweep(w: 1, 8, 64)
---
```

* `key = value` sets a property; the value is typed by the property's
  declaration (int, float, duration, string, bool).
* `key = sweep(column: v1, v2, …)` gives round `r` the value
  `v[r % len(v)]`; `column` names the report and `bench.txt` column.
* Unknown properties fail the bind. `-set key=value` on the command line
  replaces or adds a header line and accepts `sweep(…)`.
* `seed` is mandatory (a decimal `uint64`); the CLI refuses a script without
  it.

Engine properties:

| Property | Default | Meaning |
|---|---|---|
| `seed` | none | run seed, read by `RunContext.Seed` |
| `scale` | `small` | workload size, `tiny`, `small` or `large`; each family maps it to its sizes |
| `workers` | `1` | conventional parallel width, written `[ … ] : ${workers}` |
| `parallel.max` | `4096` | bound on every parallel width, checked at bind time |
| `records.max` | `1000000` | bound on records between `ClearStats` controls |
| `latency.every` | `1` | inside `>`, time one direct-child execution in N |
| `alloc.exact` | `false` | exact per-record allocation figures (section 5.1); the reads perturb timings |

A family may declare a property with three options that only properties
accept: `Check` (validates every value at bind time), `NoSweep` (a sweep of it
fails the bind) and `RequiresTask` (setting it fails the bind unless the
script runs the named task). `metrics.backend` uses all three.

### 4.2 Body

| Construct | Example | Meaning |
|---|---|---|
| task | `SelfWork` | runs one task with default parameters |
| parameters | `SelfWork(n: 500)` | `key: value`; int `42`, float `0.5`, duration `2ms`, string `"x"`, bool `true` |
| serial sequence | `{ SelfWork SelfWork }` | runs the children in order |
| label | `{ "Load" SelfWork }` | names the sequence in records and reports |
| repeat | `{ SelfWork } : 10` | repeats the children 10 times inside **one** execution and one record |
| repeat from a property | `{ SelfWork } : ${workers}` | the count is an integer property |
| until exhausted | `{ SelfDraw } : *` | repeats until a task returns `perf.ErrExhausted` |
| timed | `{ SelfWork } : 5s` | starts no operation at or after the deadline |
| paced | `{ SelfWork } : 100 : 20/s` | starts operation k at `t0 + k/R` (`/min` also accepted; no unit means per second) |
| parallel | `[ SelfWork SelfWork ] : 4` | starts `4 × 2` workers; worker i runs child `i mod 2` |
| timed parallel | `[ SelfWork ] : 5s` | k workers repeat their child until the deadline |
| no child records | `{ "Batch" SelfWork > : 100` | the closer `>` suppresses child records and attaches a latency histogram to the sequence record |
| disabled count | `-SelfWork`, `-{ … }` | the item runs but its count is zero |
| background | `SelfWork &` | runs while the enclosing sequence's other children run; stopped and joined when they finish |
| controls | `NewRound`, `ResetInputs`, `ResetSystem(erase: true)`, `ClearStats` | never recorded or counted |
| report views | `RepSumByName`, `RepSumByPref(prefix: "Load")` | render a view; never recorded or counted |

Rules enforced by the parser and the bind:

* `[ … ] : *` is refused; nest `{ … } : *` inside the block instead.
* `&` is refused directly inside a parallel block.
* Controls, report tasks and task types marked `Serial` are refused inside a
  parallel block or a background item.
* `: *` needs a foreground task or sequence to exhaust.
* A parallel width above `parallel.max` is refused.
* A task type's `Check` validates its bound parameters once per item.

Controls:

* `NewRound` advances the round; swept properties take their next value.
* `ResetInputs` rewinds every registered input.
* `ResetSystem(erase: bool)` closes run states in reverse open order, erases
  `Eraser` states when `erase` is true, runs `runtime.GC` and
  `debug.FreeOSMemory`, and resets the record clock origin.
* `ClearStats` discards the records kept so far (for example a warm-up).

## 5. Execution model and determinism contract

* Every execution runs `Setup` (or `SetupWorker`), the timed `Do`, an
  optional unmeasured `Verify`, and `Teardown`. `Do` returns
  `Result{Count, Digest}`: its work units (`TaskType.Unit`) and a digest of
  the data it produced. `Do` holds the named GoGraph work only: input
  preparation belongs in `Setup`/`SetupWorker`, digests and checks in
  `Verify`.
* A task that implements `perf.WorkerSetup`
  (`SetupWorker(ctx, rc, w Worker) error`) is prepared with exactly the
  `Worker` (index, width, iteration) its following `Do` receives, in place of
  `Setup`, so an input drawn by worker (a feed item, a parameter map, a batch)
  is prepared outside the measured region. `ErrExhausted` from `SetupWorker`
  ends the nearest `: *` sequence, as from `Do`.
* A task that implements `perf.Verifier`
  (`Verify(ctx, rc, w, res) (digest uint64, err error)`) checks or digests its
  result outside the measured region: `Verify` runs after Do's end readings
  and before `Teardown`, its digest replaces `Result.Digest`, an error fails
  the run in phase `verify`, and its time and allocation are excluded from the
  record and from every enclosing record. Digest and golden checks belong in
  `Verify`, never in `Do`.
* A sequence adds no count of its own: its count, expected-error count and
  digest are its children's sum.
* A parallel block starts every worker behind a barrier, gives each worker a
  stable `Worker{Index, Width, Iter}`, folds the workers' digests in worker
  order, and fails the run with the first worker's `TaskError` after joining
  every worker.
* `ErrExhausted` ends the nearest `: *` sequence; anywhere else it aborts the
  run.
* **Determinism contract.** Two runs of one script with one seed record the
  same executions with **identical counts and digests**
  (`perftest.RequireIdenticalWork`). Timings are not part of the contract:
  they are sampled across separate processes by `sample`, `compare` and
  `micro`.
* **Variable-work records.** A background item, a timed sequence, everything
  beneath them, and every sequence whose outcome sums them do work that
  depends on scheduling and the clock. The engine marks their records
  `Variable` (`"variable": true` in `records.jsonl`); `sample` and `compare`
  report them and exclude them from the identical-work check.

### 5.1 What each record measures

Every field of a `perf.Record` states one quantity of the work that ran:

| Field | Measures |
|---|---|
| `ElapsedNs` of a task | its `Do`, between two monotonic clock readings |
| `ElapsedNs` of a serial sequence | its window minus the framework's own work inside it, which the engine brackets with clock readings and subtracts: record emission, allocation reads, latency bookkeeping, parallel-block setup, background starts and the hand-over of buffered records, and every `Verify` |
| `ElapsedNs` of a parallel block | the longest worker timeline from the release barrier to the worker's end, each minus that worker's framework work |
| `ElapsedNs` of a paced sequence or block | its virtual timeline: operation k starts at max(its slot `t0 + k/R`, the virtual end of the previous operation on its worker) and lasts its measured span minus framework work; the window closes no earlier than the end of the last used slot, so `n` operations that keep up span exactly `n/R` |
| `WindowNs` | the time between the execution's start and end clock readings: `[OriginNs+StartNs, +WindowNs]` is when it actually ran |
| `OriginNs`, `StartNs` | the start: `OriginNs` is the time from the run's start to the last `ResetSystem` before the execution began, `StartNs` the time after it; their sum is one run-wide timeline |
| `Count`, `Expected`, `Digest` | the counting rules of section 5 |
| `Background` | the part of `Count` done by background items started inside the execution (included in `Count`) |
| `AllocBytes`, `AllocObjects`, `GCCycles` | with `alloc.exact = true` only, and only when `AllocMeasured`: the exact heap allocation (`runtime.ReadMemStats` `TotalAlloc`, `Mallocs`, `NumGC` deltas) of the process during the measured region, framework work excluded |
| `Overlap` | the records that started on other workers during the window, its own descendants on parallel workers included; records already running when it started are not counted |
| `PaceStarts`, `PaceLateNs`, `PaceLateMaxNs` | on a paced execution: the paced starts, and the sum and maximum of the time by which a start that waited for its slot began after it (the scheduler's lateness, excluded from `ElapsedNs` and latency) |
| `Latency` | on a `>` sequence or block: one sample per direct child (per `latency.every`), the child's `ElapsedNs`, plus, when paced, the child's virtual queueing delay behind its slot (response time, free of coordinated omission) |

Allocation figures are exact or absent. `runtime/metrics` publishes small
allocations only when a cached span is replaced, so it cannot give a
per-record figure; `runtime.ReadMemStats` is exact because it stops the world
and flushes every allocation cache, but each read costs about 19 µs and leaves
the caches empty, which slows the next allocations of the measured code (a Do
allocating 24 small objects measured 1167 ns warm and 2000 ns after a read).
Allocation is therefore measured only with `alloc.exact = true`, and timings
of such a run include those cache refills. Even then a record carries figures
only when it ran on the main worker, no other benchmark goroutine ran during
its window (no parallel worker beside it, no background item outside it), and
no framework allocation inside its window escaped exact exclusion; a parallel
block's own record qualifies when its workers' records fit in buffers sized
before the release. The figures are process-wide: a GC cycle that runs during
the window makes the runtime allocate on its own behalf (sudogs of its mark
workers), and those allocations are included.

The engine hands the records of parallel workers and background items to the
sink after their block or item ends, in worker order, so no worker takes the
sink's lock while others are measured.

The clock's resolution is measured at start-up and recorded in the header
(`clock_resolution_ns`, the smallest positive difference between consecutive
readings, and `clock_read_ns`). A record whose `ElapsedNs` is below
`report.TickLimit` (100) ticks is marked `"tick_limited": true` in
`records.jsonl`: the clock's quantisation is then more than 1 % of the value.
Latency quantiles are within `latency_rel_error` (0.78125 %) of the exact
nearest-rank value; a value above about 36.6 minutes is kept in an overflow
bucket and reported as the maximum.

**Framework overhead.** The engine removes every bracketed interval of its own
work from the enclosing records. What it cannot remove is the loop that runs
the children and the part of each clock reading that falls outside the
interval it delimits. Measured on an Apple M4 (go1.27.4) with `{ "N" Nop } :
100000`: the residue is about 44 ns per recorded child (it was about 640 ns
before the brackets), and each recorded child costs about 300 ns of wall time
(`WindowNs` per child); with `alloc.exact` the residue is about 125 ns and the
wall cost about 59 µs per child. Under a parallel block whose goroutines
outnumber the processors, the framework's per-record work also takes
processor time from the other workers, which no timeline subtraction can
recover: a 64-worker block of 15 ns operations measured 4 to 5 times slower
with child records than without (it was 30 to 80 times before records were
buffered per worker). Use `>` for operations that short.

## 6. Run outputs

`gograph-bench run` writes into `-out`:

| File | Content |
|---|---|
| `records.jsonl` | every record and metric as streamed, a `clear` line per `ClearStats`, and an `end` line with the status |
| `bench.txt` | Go benchmark lines read by `benchstat`, one per kept record, then one per metric |
| `report.txt` | the views the script's report tasks rendered |
| `header.json` | the self-describing header: script and its SHA-256, effective properties, commit, dirty state and their source, Go version, CPU, effective GOGC at the start and at the close, GOMEMLIMIT, data and out mounts, fsync latency, fixture fingerprints, annotations, load average at the start and at the close, clock resolution, latency error bound, status |

A `records.jsonl` record line carries every `Record` field: the allocation
fields only when measured, the pacing fields only on paced executions, and
the latency histogram complete (`n`, `min`, `max`, `sum`, its quantiles and
its non-empty buckets as `[index, count]` pairs), so a reader rebuilds it
exactly (`report.ReadStream`).

A record line in `bench.txt` is
`BenchmarkPerf/<script>/<path>/round=<r>[/<column>=<value>…]`, its
iteration count the record's `Count`, with `ns/op` (`ElapsedNs/Count`),
`<unit>/s` (omitted when `ElapsedNs` is 0), `B/op`, `allocs/op` and `gc/op`
when the allocation was measured, `expected/op`, and `p50-ns`, `p99-ns`,
`p999-ns` and `max-ns` when the record carries a latency histogram. A record
with count 0 has no per-unit value: its line has 0 iterations and its
`elapsed-ns`. Every value is the exact float64 of its quotient in shortest
form.

Commit and dirty state come from the binary's VCS build settings or, under
`go run`, from read-only `git` in the working directory (`commit_source`);
`dirty` is `null` when unknown.

A **metric line** carries a result value that is not a timing
(`report.AddMetric`), for example the modularity of a partition:
`BenchmarkPerf/<script>/metric/<name>/round=<r>[…]` with its own units. The
`quality` family writes its measures this way and in `quality.tsv`.

Task families annotate the header with run facts: fixture fingerprints
(`fixture/<key>`), the cypher plan-cache and CSR pair-cache state
(`cypher/plan_cache`, `cypher/csr_pair_cache`), and durability notices and
disk usage (`durability.*`).

## 7. Commands and exit codes

| Command | Does | Writes into `-out` |
|---|---|---|
| `run -data <dir> -out <dir> [-set k=v]… <script>` | runs one script in this process | `records.jsonl`, `bench.txt`, `report.txt`, `header.json` |
| `parse [-set k=v]… <script>` | prints the effective properties and the canonical script | nothing |
| `list [-markdown]` | prints every task type and property | nothing |
| `sample [-n K] -data -out [-set]… [-proc-set i:k=v]… [-gomaxprocs N] [-gogc V] [-gomemlimit V] [-benchstat bin] <script>` | runs K `run` children one after another and checks they did identical work | `p<i>/`, `samples.txt`, `summary.txt`, `warmup.tsv`, `processes.tsv` |
| `compare -base <bin> -cand <bin> [-n K] -data -out [-set]… [-base-set]… [-cand-set]… [-threshold P] <script>` | runs K processes per side in ABBA order and checks that both sides did the same work | `base.txt`, `cand.txt`, `compare.txt`, `compare.md`, `order.txt`, `processes.tsv` |
| `micro -pkgs <patterns> [-bench re] [-n K] -data -out [-benchtime d] [-base-src dir -cand-src dir] [-threshold P]` | builds one `go test` binary per package (and tree) and runs each K times as separate processes, round-robin across packages and ABBA across trees | `bin/`, `samples.txt` and `summary.txt` (one tree), or the `compare` files (two trees), and `processes.tsv` |
| `publish -samples <dir> -release vX.Y.Z -out <file.md> [-benchstat bin]` | turns a `sample` directory of `bench/perf/scripts/mixed/loadtest.bench` into the release load-test section | the Markdown file |

* `samples.txt` holds one line per key per process. A key with several
  records in one process is pooled from its raw records: summed counts,
  elapsed times, allocations and expected errors, and merged latency
  histograms; percentiles are never averaged.
* `warmup.tsv` holds the median time per operation of every task and round
  across processes, with the round-over-round change.
* `processes.tsv` holds one row per child: exit code, wall time in seconds,
  peak RSS, load average before and after, written exactly.
* `compare`, and `micro` with two trees, refuse `-n` below 4: with 3
  processes per side benchstat's smallest p-value is 0.1, so no change could
  be reported. Below 6, `compare.md` notes that benchstat gives no confidence
  interval.
* `-threshold` marks rows of `compare.md`; it never changes the exit code.
* `micro` children run with `GOGRAPH_FSYNC_LATENCY=off` and `TMPDIR` and
  `GOTMPDIR` under `-data`.

| Exit | Meaning |
|---|---|
| 0 | success |
| 1 | run failure: a task error, a verification mismatch, a failed child process, processes of one side that did different work, or a sample directory `publish` cannot report (for example one missing a concurrency level) |
| 2 | usage, script or bind error |
| 3 | base and candidate did different work (`compare`, `micro`) |
| 130 | interrupted: records so far are flushed and the stream ends with status `cancelled` |

## 8. Component coverage map

Every package of the module with non-test Go files, outside `internal/`,
`cmd/`, `bench/` and `examples/`, except the root package and `cypher/tck`, is
named by at least one task type's `Packages`. `TestEveryComponentCovered`
enforces it. Three more gates in `cmd/gograph-bench` keep the declarations
and the scripts honest:

* `TestEveryTaskTypeIsScripted`: every registered task type, report views
  included, is invoked by at least one shipped script.
* `TestDeclaredPackagesAreCalled` (soak layer: it runs every shipped script
  under coverage, which takes minutes): every package a task type declares has
  non-zero statement coverage in that task type's own measured `Do`
  executions. `cmd/gograph-bench/internal/covattr`, built with
  `-cover -covermode=atomic`, clears the coverage counters before the first
  `Do` of each task instance and writes them after it, one directory per task
  type; a goroutine running beside that `Do` can only add coverage, never hide
  a call.

Per family:

| Family | Scripts | Component packages |
|---|---|---|
| `execution` | `execution/*.bench`, `mixed/loadtest.bench` | `cypher`, `cypher/exec`, `cypher/explain`, `cypher/expr`, `cypher/funcs`, `cypher/ir`, `cypher/procs`, `graph/csr`, `graph/index`, `graph/lpg`, `graph/mvcc`, `graph/query`, `store`, `store/checkpoint`, `store/txn`, `store/wal` |
| `frontend` | `frontend/corpus.bench` | `cypher`, `cypher/ast`, `cypher/ir`, `cypher/parser`, `cypher/parser/gen`, `cypher/sema` |
| `graphcore` | `graphcore/core.bench` | `ds`, `graph`, `graph/adjlist`, `graph/csr`, `graph/generation` |
| `paths` | `paths/*.bench` | `graph/csr`, `search` |
| `structure` | `structure/structure.bench` | `graph/csr`, `search` |
| `analytics` | `analytics/analytics.bench` | `graph/csr`, `search/centrality`, `search/community`, `search/flow` |
| `tier2` | `tier2/tier2.bench` | `search/centrality`, `search/extern`, `store/bulk`, `store/csrfile` |
| `lpgmvcc` | `lpgmvcc/*.bench` | `graph/lpg`, `graph/lpg/schema`, `graph/mvcc` |
| `indexes` | `indexes/indexes.bench` | `graph/index`, `graph/index/bsi`, `graph/index/btree`, `graph/index/count`, `graph/index/hash`, `graph/index/label`, `graph/index/relprop`, `graph/index/stats`, `graph/lpg` |
| `interchange` | `interchange/interchange.bench` | `graph/io/csv`, `graph/io/dot`, `graph/io/graphml`, `graph/io/jsonl`, `store/bulkimport` |
| `durability` | `durability/*.bench` | `graph/csr`, `store`, `store/checkpoint`, `store/recovery`, `store/snapshot`, `store/txn`, `store/wal` |
| `observatory` | `observatory/all.bench` | the `bench/contention` workloads' surface: `bolt/packstream`, `bolt/proto`, `bolt/server`, `cypher`, `cypher/exec`, `graph/adjlist`, `graph/csr`, `graph/generation`, `graph/index`, `graph/index/btree`, `graph/index/count`, `graph/index/hash`, `graph/index/label`, `graph/lpg`, `graph/mvcc`, `search`, `search/centrality`, `store/checkpoint`, `store/txn`, `store/wal` |
| `observability` | `observability/*.bench` | `metrics` |
| `wire` | `wire/*.bench` | `bolt/packstream`, `bolt/proto`, `bolt/server`, `cypher`, `graph/lpg` |
| `quality` | `quality/*.bench` | `cypher`, `graph/csr`, `search`, `search/centrality`, `search/community` |
| `selftest` | `selftest.bench` | `store`, `store/bulkimport` (framework self-test) |
| `report` | (in every script) | none: the view tasks |

`graph/io` holds only test files and is not a component. Verification inside
the families:

* Kernel tasks built on `csrfix.Kernel` that declare a `Check` verify their
  output against a reference in the unmeasured teardown; a mismatch fails the
  run.
* Every run that opens a durable store verifies durability before it ends:
  `StoreOpen` reopens the store and fails the run unless every acknowledged
  commit is recovered, no unacknowledged one is, and the logical fingerprint
  is unchanged. Code outside the durability family that commits through the
  same store registers its own ledger with `StoreDB.AddExternal`; the
  mixed load test does so for its Cypher writes.
* `quality` measures result quality apart from speed (modularity, NMI,
  PageRank error, planner q-error) and checks kernels against the LDBC
  Graphalytics reference outputs (`GraphalyticsCheck`). Label propagation
  runs with the run's seed.

## 9. Gates

| Gate | Package | Fails when |
|---|---|---|
| `TestCatalogueFresh` | `cmd/gograph-bench` | the catalogue below differs from `gograph-bench list -markdown` |
| `TestEveryComponentCovered` | `cmd/gograph-bench` | a component package (section 8) is named by no task type |
| `TestShippedScriptsBind` | `bench/perf/perftest` | a script under `bench/perf/scripts` does not parse and bind against the full registry |
| `TestUnseededRatchet` | `internal/benchseed` | `go test` benchmark code gains a use of unseeded randomness |

After registering, renaming or changing a task type or property, regenerate
the catalogue:

```sh
go test ./cmd/gograph-bench -run TestCatalogueFresh -update
```

## 10. Task catalogue

<!-- BEGIN CATALOGUE: generated by `gograph-bench list -markdown`; do not edit by hand -->

| Task | Unit | Parameters | Packages |
|---|---|---|---|
| `APSP` | pair | impl: string = dijkstra, workers: int = 4, graph: string = apsp | search, graph/csr |
| `AStar` | query | graph: string = grid | search, graph/csr |
| `AdjAddEdges` | arc | batch: int = 64 | graph, graph/adjlist |
| `AdjNeighbours` | arc |  | graph, graph/adjlist |
| `AnalyticsGraph` | arc (fixture build) | gen: string = rmat, name: string, nodes: int = 0, degree: int = 8 | graph/csr, internal/shapegen |
| `AnalyticsSources` | feed (fixture build) | width: int = 0 |  |
| `BCC` | node | graph: string = simple | search, graph/csr |
| `BFS` | node | graph: string = rmat | search, graph/csr |
| `BFSDirectionOpt` | node | graph: string = rmat | search, graph/csr |
| `BSISum` | query |  | graph/index/bsi |
| `BellmanFord` | node | graph: string = negdag | search, graph/csr |
| `Betweenness` | node | graph: string = rmat | search/centrality, graph/csr |
| `BetweennessParallel` | node | workers: int = 4, graph: string = rmat | search/centrality, graph/csr |
| `BiBFS` | query | graph: string = rmat | search, graph/csr |
| `BidirectionalDijkstra` | query | graph: string = rmat | search, graph/csr |
| `BoltRoundTrip` | row | transport: string = sim, query: string = MATCH (n:N) WHERE n.v < 64 RETURN n.v AS v, n.name AS name, n.v * 0.5 AS half | bolt/server, bolt/proto, bolt/packstream |
| `BoltServer` | node (fixture build) | nodes: int = 0 | cypher, graph/lpg |
| `BulkImport` | record |  | store/bulkimport |
| `BulkLoad` | edge | degree: int = 8 | store/bulk, store/csrfile |
| `CSRBuild` | arc |  | graph/adjlist, graph/csr |
| `CSRBuildSymmetric` | arc | onepass: bool = true | graph/adjlist, graph/csr |
| `CSRFileOpen` | open | keep: bool = false | store/csrfile |
| `CSRFileScan` | edge |  | store/csrfile |
| `CSVRead` | record |  | graph/io/csv |
| `CSVWrite` | record |  | graph/io/csv |
| `Checkpoint` | fold |  | store/checkpoint, store/snapshot, store/wal |
| `Closeness` | node | graph: string = rmat | search/centrality, graph/csr |
| `CommitAbortMix` | tx | keys: string = disjoint | graph/lpg, graph/mvcc |
| `ContentionFixture` | fixture | workload: string (required) | bolt/packstream, bolt/proto, bolt/server, cypher, cypher/exec, graph/adjlist, graph/csr, graph/generation, graph/index, graph/index/btree, graph/index/count, graph/index/hash, graph/index/label, graph/lpg, graph/mvcc, internal/metrics, internal/metrics/prometheus, internal/sim, search, search/centrality, store/checkpoint, store/txn, store/wal |
| `ContentionOp` | ops |  | bolt/packstream, bolt/proto, bolt/server, cypher, cypher/exec, graph/adjlist, graph/csr, graph/generation, graph/index, graph/index/btree, graph/index/count, graph/index/hash, graph/index/label, graph/lpg, graph/mvcc, internal/metrics, internal/metrics/prometheus, internal/sim, search, search/centrality, store/checkpoint, store/txn, store/wal |
| `CoreEdges` | arc (fixture build) | degree: int = 8, width: int = 0 | graph, bench/perf/feed, graph/adjlist |
| `CountLookup` | query |  | graph/index/count |
| `CountTriangles` | triangle | graph: string = simple | search, graph/csr |
| `CountTrianglesParallel` | triangle | workers: int = 4, graph: string = simple | search, graph/csr |
| `CypherEngine` | node (fixture build) | plancache: string = warm, csrpaircache: string = on, target: string = store | cypher, bench/perf/fixture, store |
| `CypherExplain` | plan | golden: string = bench/perf/scripts/execution/builtins.golden | cypher, cypher/ir |
| `CypherExplicitTx` | tx | stmt: string (required), n: int = 2 | cypher, cypher/exec, graph/lpg, graph/mvcc |
| `CypherFunction` | rows | fn: string (required), n: int = 1000, golden: string = bench/perf/scripts/execution/builtins.golden | cypher, cypher/funcs |
| `CypherMixed` | op | op: string (required), reads: int = 9 | cypher, cypher/exec, graph/lpg, graph/mvcc, store/txn, store/wal, store/checkpoint |
| `CypherMixedEngine` | block (fixture build) | dir: string = bench/perf/scripts/execution/ldbc, files: string = ic1,ic11,ic13,ic14, golden: string = bench/perf/scripts/mixed/loadtest.golden, blocks: int = 1024 | cypher, store |
| `CypherProcedure` | rows | proc: string (required), golden: string = bench/perf/scripts/execution/builtins.golden | cypher, cypher/procs |
| `CypherProfile` | plan | golden: string = bench/perf/scripts/execution/builtins.golden | cypher, cypher/exec |
| `CypherQueries` | query (fixture build) | dir: string = bench/perf/scripts/execution/ldbc, files: string = ic1,ic2,ic3,ic4,ic5,ic6,ic7,ic8,ic9,ic10,ic11,ic12,ic13,ic14, golden: string = bench/perf/scripts/execution/ldbc-read.golden, reps: int = 10, width: int = 0 | bench/perf/feed |
| `CypherQuery` | rows |  | cypher, cypher/exec, cypher/expr, graph/lpg, graph/index |
| `CypherQueryCold` | rows |  | cypher, cypher/exec, cypher/expr, graph/lpg, graph/index |
| `CypherVerifyWrites` | check |  | cypher |
| `CypherWrite` | stmt | stmt: string (required) | cypher, cypher/exec, graph/lpg, graph/mvcc |
| `DFS` | node | graph: string = rmat | search, graph/csr |
| `DOTWrite` | record |  | graph/io/dot |
| `Diameter` | node | graph: string = rmat | search, graph/csr |
| `Dijkstra` | node | graph: string = rmat | search, graph/csr |
| `DiskBytes` | byte |  |  |
| `DiskUsage` | probe |  |  |
| `EdgeCreate` | edge | keys: string = disjoint | graph/lpg, graph/mvcc |
| `EdmondsKarp` | query | graph: string = flow | search/flow |
| `Eigenvector` | node | tolerance: float = 1e-6, graph: string = simple | search/centrality, graph/csr |
| `ExternBFS` | node |  | search/extern, store/csrfile |
| `ExternPageRank` | node | tolerance: float = 1e-6 | search/extern, store/csrfile |
| `FluentQuery` | rows | shape: string (required) | graph/query, graph/lpg |
| `FrontendCorpus` | stmt | corpus: string = cypher/parser/testdata/examples-corpus.json, golden: string = bench/perf/scripts/frontend/corpus.golden, width: int = 0 | bench/perf/feed, cypher/parser |
| `GenerationAcquire` | acquire | wait: bool = false | graph/generation |
| `GenerationOpen` | csr (fixture build) |  | graph/csr, graph/generation |
| `GenerationPublish` | publish | count: int = 0, interval: duration = 100us | graph/generation |
| `GraphMLRead` | record |  | graph/io/graphml |
| `GraphMLWrite` | record |  | graph/io/graphml |
| `GraphalyticsCheck` | node | algorithm: string (required), graph: string (required) | search, search/centrality, search/community, graph/csr |
| `GraphalyticsGraph` | arc (fixture build) | dataset: string (required), name: string | internal/shapegen, graph/csr |
| `GroupCommit` | tx | ops: int = 2 | store/txn, store/wal |
| `Harmonic` | node | graph: string = rmat | search/centrality, graph/csr |
| `Hierholzer` | arc | graph: string = euler | search, graph/csr |
| `HierholzerUndirected` | edge | graph: string = euler | search, graph/csr |
| `Hungarian` | row |  | search |
| `IndexBuild` | entry | kind: string (required) | graph/index, graph/index/bsi, graph/index/btree, graph/index/count, graph/index/hash, graph/index/label, graph/index/relprop, graph/index/stats |
| `IndexOpen` | node (fixture build) | degree: int = 4 | graph/lpg, graph/index |
| `IndexVerify` | check |  | graph/index, graph/index/bsi, graph/index/btree, graph/index/count, graph/index/hash, graph/index/label, graph/index/relprop, graph/index/stats |
| `IndexedWrite` | write | indexes: bool = true | graph/index, graph/lpg |
| `InterchangeOpen` | record (fixture build) | degree: int = 4 | bench/perf/fixture, graph/io/csv, graph/io/graphml, graph/io/jsonl |
| `JSONLRead` | record |  | graph/io/jsonl |
| `JSONLWrite` | record |  | graph/io/jsonl |
| `KCore` | node | graph: string = simple | search, graph/csr |
| `Katz` | node | tolerance: float = 1e-6, graph: string = rmat | search/centrality, graph/csr |
| `LabelAddRemove` | write | keys: string = disjoint | graph/lpg, graph/mvcc |
| `LabelPropagation` | node | graph: string = simple | search/community, graph/csr |
| `LabelScan` | node |  | graph/index/label |
| `Leiden` | node | graph: string = simple | search/community, graph/csr |
| `MVCCChurn` | write | n: int = 256 | graph/lpg, graph/mvcc |
| `MVCCOpen` | node (fixture build) | hot: int = 4, schema: bool = false | graph/lpg, graph/lpg/schema |
| `MVCCVerify` | check |  | graph/lpg, graph/mvcc |
| `MaxFlow` | query | graph: string = flow | search/flow |
| `MetricsBackend` | backend |  | metrics, internal/metrics, internal/metrics/prometheus |
| `MetricsCheck` | execution | counters: string (required), task: string (required) | metrics, internal/metrics, internal/metrics/prometheus |
| `MetricsEmitFixture` | fixture |  | bench/contention, metrics, internal/metrics, internal/metrics/prometheus |
| `MetricsEmitOp` | ops |  | bench/contention, metrics, internal/metrics, internal/metrics/prometheus |
| `MetricsMark` | mark | counters: string (required), task: string (required) | metrics, internal/metrics, internal/metrics/prometheus |
| `MetricsScrape` | scrape |  | metrics, internal/metrics, internal/metrics/prometheus |
| `MinCostMaxFlow` | query | graph: string = flow | search/flow |
| `Modularity` | node | algorithm: string = leiden, graph: string = cliques | search/community, graph/csr |
| `NodeCreate` | node | keys: string = disjoint | graph/lpg, graph/mvcc |
| `PackStreamDecode` | value | values: int = 0 | bolt/packstream |
| `PackStreamEncode` | value | values: int = 0 | bolt/packstream |
| `PageRank` | node | tolerance: float = 1e-6, damping: float = 0.85, graph: string = rmat | search/centrality, graph/csr |
| `PageRankError` | node | graph: string = rmat, tolerance: float = 1e-6, damping: float = 0.85 | search/centrality, graph/csr |
| `Parse` | stmt |  | cypher/parser, cypher/parser/gen, cypher/ast |
| `PathsGraph` | arc (fixture build) | gen: string = rmat, name: string, nodes: int = 0, degree: int = 8 | graph/csr, internal/shapegen |
| `PathsSources` | feed (fixture build) | width: int = 0 |  |
| `PersonalisedPushPageRank` | query | epsilon: float = 1e-6, graph: string = rmat | search/centrality, graph/csr |
| `PlannerQError` | query | dir: string = bench/perf/scripts/quality/qerror, queries: string = qe1,qe2,qe3,qe4,qe5,qe6,qe7,qe8,qe9,qe10 | cypher, cypher/explain |
| `PrepareCold` | stmt |  | cypher, cypher/parser, cypher/sema, cypher/ir |
| `PrepareWarm` | stmt |  | cypher, cypher/parser, cypher/ir |
| `PrimMST` | node | graph: string = simple | search, graph/csr |
| `PropGet` | read | keys: string = disjoint | graph/lpg, graph/mvcc |
| `PropSet` | write | keys: string = disjoint | graph/lpg, graph/mvcc |
| `ProtoChunk` | message | values: int = 0, big: int = 1 | bolt/proto |
| `ProtoDechunk` | message | values: int = 0, big: int = 1 | bolt/proto |
| `PushRelabelMaxFlow` | query | graph: string = flow | search/flow |
| `QualityGraph` | arc (fixture build) | gen: string = cliques, name: string, k: int = 4, size: int = 16, pin: int = 50, pout: int = 2, n: int = 300, mu: int = 20, nodes: int = 0, degree: int = 8 | internal/shapegen, graph/csr |
| `QualityReport` | view |  | bench/perf/report |
| `Recovery` | op |  | store/recovery, store/wal |
| `RecoveryLog` | tx | txs: int = 0, ops: int = 4 | store, store/txn, store/wal |
| `RelPropSeek` | query |  | graph/index/relprop |
| `RepAll` | view |  | bench/perf/report |
| `RepSelectByPref` | view | prefix: string (required) | bench/perf/report |
| `RepSumByName` | view |  | bench/perf/report |
| `RepSumByNameRound` | view |  | bench/perf/report |
| `RepSumByPref` | view | prefix: string (required) | bench/perf/report |
| `RepSumByPrefRound` | view | prefix: string (required) | bench/perf/report |
| `SchemaValidatedWrite` | write | keys: string = disjoint | graph/lpg, graph/lpg/schema, graph/mvcc |
| `SeekEq` | query | kind: string = hash | graph/index/hash, graph/index/btree |
| `SeekRange` | query | kind: string = btree | graph/index/btree, graph/index/bsi |
| `SelfDraw` | item |  | bench/perf/feed |
| `SelfFixture` | node (fixture build) | nodes: int = 200, degree: int = 4, target: string = store | bench/perf/fixture, store, store/bulkimport |
| `SelfOpenFeed` | feed (fixture build) | width: int (required), count: int (required) | bench/perf/feed |
| `SelfWork` | iter | n: int = 1000 | bench/perf |
| `Sema` | stmt |  | cypher/sema |
| `SnapshotCheck` | check | wait: duration = 10s | graph/lpg, graph/mvcc |
| `SnapshotPin` | node | n: int = 256 | graph/lpg, graph/mvcc |
| `SnapshotRead` | node | n: int = 256, pinned: bool = false | graph/lpg, graph/mvcc |
| `SnapshotRelease` | node |  | graph/lpg, graph/mvcc |
| `StatsEstimate` | query |  | graph/index/stats |
| `StoreDB` | node (fixture build) | nodes: int = 0, degree: int = 0 | store, bench/perf/fixture |
| `StoreOpen` | open |  | store, store/recovery, store/snapshot, store/wal |
| `StoreSnapshotRead` | node |  | store/snapshot |
| `StoreSnapshotWrite` | node |  | store/snapshot, graph/csr |
| `StructureGraph` | arc (fixture build) | gen: string = rmat, name: string, nodes: int = 0, degree: int = 8 | graph/csr, internal/shapegen |
| `StructureSources` | feed (fixture build) | width: int = 0 |  |
| `TarjanSCC` | node | graph: string = rmat | search, graph/csr |
| `Tier2Sources` | feed (fixture build) | width: int = 0 |  |
| `TopologicalSort` | node | graph: string = dag | search, graph/csr |
| `TxCommit` | tx | ops: int = 8 | store/txn, store/wal |
| `UnionFind` | arc | impl: string = slice | ds |
| `Vacuum` | pass |  | graph/lpg, graph/mvcc |
| `WALAppend` | frame | bytes: int = 256, sync: bool = true | store/wal |
| `WALOpen` | log (fixture build) |  | store/wal |
| `WCC` | node | graph: string = rmat | search, graph/csr |
| `WCCParallel` | node | workers: int = 4, graph: string = rmat | search, graph/csr |
| `WeightedBetweenness` | node | graph: string = rmat | search/centrality, graph/csr |
| `YenK` | path | k: int = 4, impl: string = yen, graph: string = grid | search, graph/csr |

| Property | Kind | Default | Description |
|---|---|---|---|
| `alloc.exact` | bool | false | exact per-record allocation figures; perturbs timings |
| `analytics.iters` | int | 1 | per-worker repetitions of the analytics kernels, written ': ${analytics.iters}' |
| `cypher.keys` | string | disjoint | Cypher write keys: disjoint or hot |
| `data.dir` | string |  | directory for graph data files (the RAM drive) |
| `durability.fault.drop` | int | -1 | TEST ONLY: roll back the commit with this sequence number but count it acknowledged (-1: never) |
| `fsync.latency` | bool | false | seeded fsync latency on store fixtures |
| `fsync.seed` | int | 0 | seed of the fsync latency |
| `graphalytics.dir` | string |  | Graphalytics dataset cache root (empty: $GOGRAPH_GRAPHALYTICS_DIR, else the user cache) |
| `latency.every` | int | 1 | time one direct-child execution in N inside a '>' sequence |
| `lpgmvcc.fail.round` | int | -1 | round in which write tasks fail (-1: never) |
| `metrics.backend` | string | noop | process metrics backend, header only, one per run: noop or prometheus |
| `parallel.max` | int | 4096 | maximum width of a parallel block |
| `paths.iters` | int | 1 | per-worker repetitions of the paths kernels, written ': ${paths.iters}' |
| `records.max` | int | 1000000 | maximum records between ClearStats controls |
| `scale` | string | small | workload size: tiny, small or large |
| `seed` | string |  | run seed, a decimal uint64 |
| `selftest.fail.round` | int | -1 | round in which SelfWork fails (-1: never) |
| `selftest.fail.worker` | int | -1 | worker on which SelfWork fails (-1: any) |
| `structure.iters` | int | 1 | per-worker repetitions of the structure kernels, written ': ${structure.iters}' |
| `tier2.iters` | int | 1 | per-worker repetitions of the tier2 kernels, written ': ${tier2.iters}' |
| `workers` | int | 1 | width of parallel blocks written '[ … ] : ${workers}' |

<!-- END CATALOGUE -->

## 11. Attribution

The framework ports the concepts of the Apache Lucene benchmark module:
release `releases/lucene/10.6.0`, commit `4ae946e5`, licensed under the Apache
License 2.0, directory
`lucene/benchmark/src/java/org/apache/lucene/benchmark/byTask`. Concepts and
test scenarios are reimplemented in Go; no Lucene source code is copied. The
source study is `/Volumes/DataAUX/refs/lucene-benchmark-study.md`.
