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
| `bench/perf/stats` | exact latency sample sets, summaries, allocation samples, peak RSS |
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
  by `micro`. It belongs on `/Volumes/BKUP`, as do the `gograph-bench`
  binaries passed to `compare`.
* The CLI refuses `-out` inside `-data` and refuses two directories on one
  mount (exit 2).
* `data.dir` is set from `-data`; a `-set data.dir=…` override is refused.
* Results measured on the RAM drive describe the code path. They support no
  conclusion about production fsync cost; the durability family writes that
  notice into every run header (`durability.notice`).

## 3. Running

```sh
R=/Volumes/<ram>/bench; O=/Volumes/BKUP/bench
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
| `latency.max` | `10000000` | samples one `>` execution keeps (8 bytes each); one more aborts the run with `ErrLatencyLimit` |
| `spans.max` | `10000000` | disjoint measured intervals (16 bytes each) the run holds at once for exact unions; more aborts the run with `ErrSpanLimit` |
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
| label | `{ "Load" SelfWork }` | names the sequence in records and reports; an unlabelled sequence is named `Seq_<repeat>` or `Par_<repeat>`, with `#2`, `#3`, … appended when a sibling already has that name, so every item has its own record path |
| repeat | `{ SelfWork } : 10` | repeats the children 10 times inside **one** execution and one record |
| repeat from a property | `{ SelfWork } : ${workers}` | the count is an integer property |
| until exhausted | `{ SelfDraw } : *` | repeats until a task returns `perf.ErrExhausted` |
| timed | `{ SelfWork } : 5s` | starts no operation at or after the deadline, which counts from the admission of the sequence and is checked after `Setup`. `WindowNs` runs from the first `Do` to the end of the last and can be shorter or longer than the 5 s; rates divide by `ElapsedNs` |
| paced | `{ SelfWork } : 100 : 20/s` | starts operation k at `t0 + k/R` (`/min` also accepted; no unit means per second) |
| parallel | `[ SelfWork SelfWork ] : 4` | starts `4 × 2` workers; worker i runs child `i mod 2` |
| timed parallel | `[ SelfWork ] : 5s` | k workers repeat their child until the deadline |
| no child records | `{ "Batch" SelfWork > : 100` | the closer `>` suppresses child records and attaches the exact set of its children's latencies to the sequence record |
| disabled count | `-SelfWork`, `-{ … }` | the item runs but its count is zero; its record name keeps the `-` and its record is flagged `disabled` |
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

A task that opens a feed can run again in the same script:

* `CypherQueries` and `FrontendCorpus` with the same parameters keep their feed and bind it to the width again, which a
  sweep over `workers` needs. With other parameters (`width` does not count) they replace the feed: the tasks after
  them draw from the new one, and `ResetInputs` rewinds the new one.
* `BulkLoad` with another `degree` fails: `ResetSystem` comes before another feed.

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
  digest are its children's sum. A sequence whose counted tasks declare
  different units is a mixed-unit sequence: its `Unit` is empty and its record
  carries no count (a sum of different units is not a count), so reports show
  its elapsed time only.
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
| `ElapsedNs` of a task | its `Do`, between two monotonic clock readings taken immediately around the call |
| `ElapsedNs` of a serial sequence | the sum of its children's `ElapsedNs`: exactly the union of the `Do` intervals it contains, since they run one after another on one worker |
| `ElapsedNs` of a parallel block, or of a sequence with background items | the length of the union of the `Do` intervals of every worker it contains, each read on the worker's own clock after the release barrier; time in which no contained worker is inside a `Do` (worker start-up, wake-up lag, every `Setup` and `Teardown`, also between successive `Do`s of one worker) is not counted |
| `ElapsedNs` of a paced sequence | its virtual timeline: operation k starts at max(its slot `t0 + k/R`, the virtual end of the previous operation) and lasts its measured `ElapsedNs` (from its first `Do`'s start reading, so `Setup` is excluded); the timeline closes at the later of the virtual end of its last operation and the end of the last used slot, so `n` operations that keep up span exactly `n/R`; a background item stopped before the end of its last used slot closes at the later of that virtual end and its stop time instead, so the timeline never extends past the time the sequence ran |
| `ElapsedNs` of a paced parallel block | the latest virtual end of its workers minus its start `t0`, measured, never closed at `t0 + n/R` |
| `StartNs`, `WindowNs` | `[OriginNs+StartNs, +WindowNs]` runs from the start of the execution's first measured interval to the end of its last (a paced execution starts at `t0`); `ElapsedNs ≤ WindowNs`, with equality exactly when the measured work is contiguous (always for a task); an execution that measured nothing has its admission reading and a zero window |
| `OriginNs` | the time from the run's start to the last `ResetSystem` before the execution began; `OriginNs+StartNs` is one run-wide timeline |
| `Count`, `Expected`, `Digest` | the counting rules of section 5 (`Count` 0 for a mixed-unit sequence and for a disabled item) |
| `Background` | the part of `Count` done by background items started inside the execution (included in `Count`) |
| `AllocBytes`, `AllocObjects`, `GCCycles` | with `alloc.exact = true` only, and only when `AllocMeasured`: exactly the heap allocation of the `Do` calls the record contains (`runtime.ReadMemStats` `TotalAlloc`, `Mallocs`, `NumGC` deltas read immediately before and after each `Do`, summed) |
| `Overlap` | the records that started on other workers during the window, its own descendants on parallel workers included; records already running when it started are not counted |
| `PaceStarts`, `PaceLateNs`, `PaceLateMaxNs`, `PaceSlackNs`, `PaceLateStarts` | on a paced execution: the paced starts; the sum and maximum of the time by which a start that waited for its slot began after it (the timer's lateness, excluded from `ElapsedNs` and latency); the pacer's slack (the polled part of each wait: a tenth of the step, at most 5 ms); and the starts later than the slack, which did not hold the schedule: a positive count marks the record (`"pace_late": true`) |
| `Latency`, `LatencyEvery` | on a `>` sequence or block: the exact set of its direct children's samples, one per `LatencyEvery` executions (`latency.every`), each the child's `ElapsedNs` plus, when paced, the child's virtual queueing delay behind its slot (response time, free of coordinated omission) |
| `Disabled` | the item was written with a leading `-` |
| `Untimed` | the execution ran while `alloc.exact` was in force: its timings are perturbed by the reads and are not emitted (every timing field zero, `"untimed": true`) |

`Setup`, `SetupWorker`, `Teardown`, `Verify`, controls, report tasks and the
engine's own work lie outside every measured interval by construction, so no
record is ever charged for them: each worker accumulates the intervals of its
`Do` calls, and an enclosing record measures exactly what accumulated during
it.

**Bounded memory.** Neither store grows silently, and neither is ever
approximated:

* A serial sequence keeps only the sum of its `Do` intervals. A parallel block
  or a sequence with background items computes its union while it runs: each
  worker publishes its intervals in batches (1024 intervals or 1 ms, outside
  every measured interval) with its watermark, the end of its last interval,
  before which none of its later intervals can start. Every batch is merged at
  once into the disjoint union of what is still open, and every piece that
  ends before the smallest watermark is closed. The result equals sorting and
  merging every interval. Memory holds only the disjoint pieces after the
  smallest watermark: a worker inside a long `Do`, or not scheduled, holds it
  back, because its `Do` may still cover them. `spans.max` bounds those pieces
  run-wide; a run that would exceed it fails with `ErrSpanLimit`, naming the
  property. A paced timeline streams its contiguous segments the same way.
* Every latency sample is kept. One `>` execution keeps at most `latency.max`
  samples; one more fails the run with `ErrLatencyLimit`, naming
  `latency.max` and `latency.every`. In a `>` parallel block the workers share
  the bound: each adds its count to a shared counter every 4096 samples and
  the merged set is counted exactly, so the run fails if and only if the set
  exceeds the bound, holding at most 4096 samples per worker beyond it. The
  bound applies to each `>` execution; W concurrent executions hold up to W
  times it.

Measured on an Apple M4 (10 cores) with `SelfWork(n: 1)` for 5 s: a width-8
block of 115,960,001 `Do` calls (spans only) peaks at 31,031,296 bytes of
resident memory, where keeping every interval peaked at 6,632,669,184 bytes
for 128,773,392 calls.

Allocation figures are exact or absent. `runtime/metrics` publishes small
allocations only when a cached span is replaced, so it cannot give a
per-record figure; `runtime.ReadMemStats` is exact because it stops the world
and flushes every allocation cache, but each read costs about 19 µs and leaves
the caches empty, which slows the next allocations of the measured code (a Do
allocating 24 small objects measured 1167 ns warm and 2000 ns after a read).
Allocation is therefore measured only with `alloc.exact = true`, and every
record of such a run is untimed. Even then a record carries figures only when
it ran on the main worker and no other benchmark goroutine ran during any of
its `Do` calls: a parallel block and a sequence with background items never
carry figures, because process-wide counters cannot separate their workers'
`Do` allocations from the same workers' concurrent `Setup`, `Teardown` and
`Verify` allocations. The figures are process-wide: while a measured `Do`
runs the framework runs no other allocating goroutine (the command's signal
watcher allocates only on a signal), but allocations made during the `Do` by
goroutines that the tasks or GoGraph components started themselves (a
store's background work, for example) and by the Go runtime on its own behalf
(a GC cycle's mark workers, for example) are included.

The engine hands the records of parallel workers and background items to the
sink after their block or item ends, in worker order, so no worker takes the
sink's lock while others are measured.

The clock's resolution is measured at start-up and recorded in the header
(`clock_resolution_ns`, the smallest positive difference between consecutive
readings, and `clock_read_ns`). A record whose `ElapsedNs` is below
`report.TickLimit` (100) ticks is marked `"tick_limited": true` in
`records.jsonl`: the clock's quantisation is then more than 1 % of the value.
Latency quantiles are exact: every sample is kept, and p50, p99 and p999 are
the nearest-rank values (rank `ceil(q·n)`, computed in integer arithmetic) of
the complete set; `latency_rel_error` is 0.

**Framework overhead.** An enclosing record is exactly the sum, or union, of
its contained `Do` intervals, so the framework adds nothing to it. What the
engine cannot remove is the part of the two clock readings around each `Do`
that falls inside the interval they delimit. Measured on an Apple M4
(go1.27.4) with `{ "N" Nop } : 100000`: a `Do` that does nothing reads 26 to
30 ns (the earlier bracket-subtraction engine left a further 44 to 53 ns per
child in the enclosing record), and each recorded child costs about 250 to
320 ns of wall time outside its `Do`; with `>` a sample costs about 125 ns.
Under a parallel block whose goroutines outnumber the processors, the
framework's per-record work also takes processor time from the other
workers, which no interval accounting can recover: a 64-worker block of
15 ns operations measured 4 to 5 times slower with child records than
without (measured before the interval accounting of rmp #3283, which left
the per-record work unchanged). Use `>` for operations that short.

### 5.2 Timed regions of fixture, Cypher read and contention tasks

A task's `Do` holds exactly the named GoGraph work; inputs are built in
`Setup` or `SetupWorker`, and checks, digests and annotations run in `Verify`
or `Teardown`. Where that boundary is not evident from the task's name, it is
stated here.

* **Fixture rows** (`fixture build` in the catalogue). The run properties a
  fixture row needs (scale, seed, `data.dir`, fsync settings, fault hook) are
  read, and its private directories created, in `Setup`. A task that opens a
  fixture through `fixture.Opener` times the build or open only:
  * a memory fixture: generating and bulk-importing the graph;
  * a store fixture: on a first build, generating the graph, publishing the
    pristine store and hashing its files (the build's file list); then copying
    the pristine store into the process's private directory, every file's
    SHA-256 computed during the copy and the resulting list compared with the
    recorded one (a copy with an integrity hash), and opening the copy with
    `store.OpenCtx`.

  The logical fingerprint is never computed in `Do`: the task's `Verify`
  (`fixture.VerifyRun`) computes it over the opened graph, compares it with
  the recorded one and writes the `fixture/<key>` annotation. On a first
  build the pristine fixture is published with its logical fingerprint
  pending; `Verify` then compares the opened graph with the generated one,
  which the fixture keeps until then, and records the fingerprint with the
  pristine fixture. `InterchangeOpen` times the fixture open, the int64-weight
  copy, the codec input files and the bulk-import record draws; its `Verify`
  computes every reference fingerprint (the full-fidelity check, the node and
  edge fidelities, and the bulk-import reference graph). `RecoveryLog` times
  the store open, its commits and its close; its `Verify` builds the committed
  content through the `lpg` write API and fingerprints it, as the reference
  `Recovery` checks against.
* **Cypher reads** (`CypherQuery`, `CypherQueryCold`, `CypherFunction`,
  `CypherProcedure` and the reads of `CypherMixed`). The timed region holds
  `Engine.Run` (parse, plan and execute; `Run` materialises every row before it
  returns), then iterating every row with `Next` and reading every value with
  `ValueAt` (which boxes a columnar cell at the API boundary) into a reused
  buffer, then `Result.Close`. Reading the rows stays inside the timed region
  because consuming a query's rows through the API is part of executing it;
  rendering and hashing them is `Verify`'s work, and the golden comparison is
  `Teardown`'s. `FluentQuery` times `Match().Vertex(…)`, which evaluates the
  predicates into the result bitmap, and iterating every id of `NodeIDs` into
  a reused buffer.
* **Contention operations** (`ContentionOp`). `SetupWorker` runs the
  workload's `Prepare` (`bench/contention`), which binds the operation's
  inputs (a parameter map's id, an index name, a worker's session); `Do` runs the workload's `Op`
  alone; `Verify` passes its output to the workload's `Check`, which drains and
  closes a read's `Result`. The contention sweep (`bench/contention`, `drive`)
  also runs `Prepare` before every operation, outside the operation's latency
  sample, but inside the window whose wall clock gives the throughput. The
  sweep does not check the operations' outputs; `ContentionOp` is the path
  that checks every output.

## 6. Run outputs

`gograph-bench run` writes into `-out`:

| File | Content |
|---|---|
| `records.jsonl` | every record and metric as streamed, a `clear` line per `ClearStats`, and an `end` line with the status |
| `bench.txt` | Go benchmark lines read by `benchstat`, one per kept record, then one per metric |
| `report.txt` | the views the script's report tasks rendered |
| `header.json` | the self-describing header: script and its SHA-256, effective properties, commit, dirty state and their source, Go version, processor model (`cpu`), CPU counts, effective GOGC at the start and at the close, GOMEMLIMIT, data and out mounts, fsync latency, fixture fingerprints, annotations, load average at the start and at the close, clock resolution, latency error bound (0), status |

A `records.jsonl` record line carries every `Record` field: the timing fields
only when timed (`"untimed": true` replaces them), the allocation fields only
when measured, the pacing fields only on paced executions, the `disabled`
flag on a disabled item, and the latency set complete (`n`, `every`, `min`,
`max`, `sum`, its exact `p50`, `p99` and `p999`, and every value in ascending
order), so a reader rebuilds it exactly (`report.ReadStream`).

A record line in `bench.txt` is
`BenchmarkPerf/<script>/<path>/round=<r>[/<column>=<value>…]`, its
iteration count the record's `Count`, with `ns/op` (`ElapsedNs/Count`),
`<unit>/s` (omitted when `ElapsedNs` is 0), `B/op`, `allocs/op` and `gc/op`
when the allocation was measured, `expected/op` only when the unit is
`execution` (only then is the count a number of executions), and the exact
`p50-ns`, `p99-ns`, `p999-ns` and `max-ns` when the record carries latency
samples (`sampled-p50-ns` and so on when `latency.every` sampled one
execution in several). A record without a count (count 0, a mixed-unit
sequence or a disabled item) has no per-unit value: its line has 0
iterations and its `elapsed-ns`. An untimed record carries no timing value.
Every value is the float64 nearest to its exact quotient, written as its
shortest decimal without an exponent; a metric value is its float64 written
the same way. The configuration lines include `cpu:`, the processor model as `go test` writes
it.

Commit and dirty state come from the binary's VCS build settings or, under
`go run` and `go test`, from read-only `git` in the module's own repository,
located from the source path recorded at build time, never from the working
directory (`commit_source`); `dirty` is `null` when unknown.

**Views.** A view row aggregates the records of one record path (and round,
for the `…Round` views), and is labelled with the path, so two items with
the same name in different places are never merged. `rate` is the median of
the per-record rates (`Count/ElapsedNs`) over the records whose `ElapsedNs`
is above 0; a record at 0 ns (work below the clock's resolution) has no
rate, since `Count/0` is undefined, and is excluded from the median, the
cell then appending `(k of n records at 0 ns excluded)`, where `n` is the
row's records and `k` those at 0 ns (`- (k of n …)` when every record is at
0 ns); `wall rate` is the row's count over the exact union of
its own records' measured work on the run timeline (never a parent's span):
a record's work fills `[start, start+ElapsedNs]` exactly when it is
contiguous, so the union is exact when records whose windows overlap are all
contiguous, and the wall rate is `-` otherwise. Disabled items, mixed-unit
sequences and untimed records show no rate. `lat n` is the number of latency
samples, `N (1/k)` when `latency.every = k` sampled them; `late starts` counts
paced starts later than the slack.

**View formatting.** No view cell uses exponent notation. `rate`, `wall
rate`, `mean`, `B/op`, `allocs/op`, `gc/op` and `overlap` are computed in
exact rational arithmetic (`math/big`) from the records' integers and
printed with `stats.DecimalString`: digit for digit when the decimal
expansion terminates, otherwise as the shortest decimal of the nearest
float64. A duration is shown in h, m, s, ms or µs (`time.Duration`) only
when it is a whole number of nanoseconds, an exact conversion; otherwise it
is printed in ns (`83000000000.33333ns`). `stddev` is irrational in general:
it is the correctly rounded float64 of the exact sample standard deviation,
printed as its shortest decimal in ns. The header's clock read cost and
latency relative error are float64 measurements, printed the same way.

A **metric line** carries a result value that is not a timing
(`report.AddMetric`), for example the modularity of a partition:
`BenchmarkPerf/<script>/metric/<name>/round=<r>[…]` with its own units. The
`quality` family writes its measures this way and in `quality.tsv`.

Task families annotate the header with run facts: fixture fingerprints
(`fixture/<key>`), the cypher plan-cache and CSR pair-cache state
(`cypher/plan_cache`, `cypher/csr_pair_cache`), and durability notices and
disk usage (`durability.*`).

### 6.1 Profiling a run

`run -prof <dir>` profiles the run; without it nothing below happens and the
run is unchanged. `<dir>` must be absent or empty, outside `-data`, and on
another mount than `-data`. The run is cut into slices at every record
emission: slice `i` ends when record `i` is emitted, so for a serial item it
holds the previous execution's Teardown and this execution's Setup, Do and
Verify. Parallel workers and background items emit their records after their
block or item ends, so their slices are not per execution. The last slice,
`(end)`, runs from the last record to the end of the run. Per slice `i`
(four digits, zero-padded):

| File | Content |
|---|---|
| `cpu_<i>.pb.gz` | CPU profile of the slice alone |
| `allocs_<i>.pb.gz`, `mutex_<i>.pb.gz`, `block_<i>.pb.gz` | the process profiles at the end of the slice, **cumulative** since the process started: diff two slices with `go tool pprof -base <earlier> <later>` |
| `slices.tsv` | one row per slice, after a header row |
| `trace_<i>_<k>.out` | with `-trace`: a `runtime/trace` of one execution of the target, started in slice `i`; `k` numbers the traces of the run from 0 (four digits, zero-padded), as one slice can hold many executions |

`slices.tsv` columns: `slice`, `end_s` (seconds since profiling started),
`slice_s` (the slice's wall time), `path`, `task`, `round`, `worker`,
`elapsed_ms` (the record's `ElapsedNs`; 0 when untimed), `untimed`, `count`,
then the cumulative `runtime.MemStats` and goroutine count at the end of the
slice: `heap_inuse`, `heap_sys`, `sys`, `num_gc`, `pause_total_ns`,
`gc_cpu_fraction`, `total_alloc`, `mallocs`, `goroutines`.

| Flag | Effect |
|---|---|
| `-blockrate <ns>` | `runtime.SetBlockProfileRate`; 0 (default) leaves the block profile empty |
| `-mutexfrac <n>` | `runtime.SetMutexProfileFraction`; 0 (default) leaves the mutex profile empty |
| `-trace '<Task(key: value, …)>'` | traces every execution of that task invocation, written as in the record's `task` column (for example `PortalBaseQuestion(id: "Q076")`), from the end of its Setup to the end of its Teardown; the given parameters must match, others are ignored. A run in which no execution matched exits 1. Executions that overlap an active trace are not traced, nor are those after the 100th trace of the run |

The three flags are refused without `-prof`. The header gains a `profile`
annotation (directory, rates, trace target, notice). With `-trace` it also gains
a `profile/trace` annotation at the end of the run: `traced` (executions with a
trace file), `not_traced` (executions of the target without one) and `max`.

**Cost.** Each slice costs about 0.2 s of wall time on the engine goroutine:
`pprof.StopCPUProfile` waits for the runtime's profile writer, which polls
every 100 ms. The cost is outside every record's measured Do, but inside the
measured span of every enclosing sequence; with the profilers running, a
profiled run's timings are diagnostic, never results. The CPU, block and
mutex profilers and the tracer are process-wide: one process profiles one
run at a time. On macOS, pprof overstates `pthread_cond_*`; judge shares
against the remaining samples.

Example, the 2025 Portal BASE questions with a 1 GiB page cache:

```sh
go run ./cmd/gograph-bench run -data $R -out $O/q -prof $O/q-prof -mutexfrac 1 -blockrate 10000 \
  -trace 'PortalBaseQuestion(id: "Q076")' -set portalbase.years=2025 -set portalbase.pagecache=1073741824 \
  bench/perf/scripts/portalbase/questions.bench
```

`portalbase.pagecache` is the page-cache arena in bytes of the store
`PortalBaseOpen` opens: 0 (default) is the engine's 64 MiB; any other value
must be at least `paged.MinPageCacheBytes` (64 pages, 1 MiB) and is rounded down to
whole pages by the engine.

## 7. Commands and exit codes

| Command | Does | Writes into `-out` |
|---|---|---|
| `run -data <dir> -out <dir> [-set k=v]… [-prof <dir> [-blockrate ns] [-mutexfrac n] [-trace <task>]] <script>` | runs one script in this process; `-prof` profiles it (§ 6.1) | `records.jsonl`, `bench.txt`, `report.txt`, `header.json`; profiles into `-prof` |
| `parse [-set k=v]… <script>` | prints the effective properties and the canonical script | nothing |
| `list [-markdown]` | prints every task type and property | nothing |
| `sample [-n K] -data -out [-set]… [-proc-set i:k=v]… [-gomaxprocs N] [-gogc V] [-gomemlimit V] [-benchstat bin] <script>` | runs K `run` children one after another and checks they did identical work | `p<i>/`, `samples.txt`, `summary.txt`, `warmup.tsv`, `processes.tsv` |
| `compare -base <bin> -cand <bin> [-n K] -data -out [-set]… [-base-set]… [-cand-set]… [-threshold P] <script>` | runs K processes per side in ABBA order and checks that both sides did the same work | `base.txt`, `cand.txt`, `compare.txt`, `compare.md`, `order.txt`, `processes.tsv` |
| `micro -pkgs <patterns> [-bench re] [-n K] -data -out [-benchtime d] [-base-src dir -cand-src dir] [-threshold P]` | builds one `go test` binary per package (and tree) and runs each K times as separate processes, round-robin across packages and ABBA across trees | `bin/`, `samples.txt` and `summary.txt` (one tree), or the `compare` files (two trees), and `processes.tsv` |
| `publish -samples <dir> -release vX.Y.Z -out <file.md> [-benchstat bin]` | turns a `sample` directory of `bench/perf/scripts/mixed/loadtest.bench` into the release load-test section | the Markdown file |

* `samples.txt` holds one line per key per process; a key is one record
  path in one round. A key with several records in one process is pooled
  from its raw records: summed counts, elapsed times, allocations and
  expected errors, the rate over the exact union of the records' measured
  work (so concurrent worker records give their combined throughput, and no
  rate is written when that union is not determinable), and the union of
  their latency sample sets; percentiles are never averaged.
* `compare.md` and the `publish` tables print no rounded figure. Medians are
  recomputed exactly in their recorded unit (ns/op, p50-ns, MB/s, bytes),
  never from benchstat's seconds-scaled output, from each process's exact
  value: for a record key, the quotient of its records' integers read from
  `records.jsonl` (for example summed `ElapsedNs` over summed `Count`), never
  the rounded float64 of its `bench.txt` line; for a metric line or a
  `go test` line, the decimal written. The
  median is the middle value, or the exact mean of the middle pair, and the
  delta is (candidate − base)·100/base in exact rational arithmetic. A value
  whose decimal expansion terminates is printed digit for digit; a quotient
  that never terminates (100/3) is printed as the shortest decimal of its
  nearest float64. Durations move to µs, ms or s by shifting the decimal
  point in the text. The p-value of benchstat's Mann-Whitney U test and the
  95 % confidence interval of a median are computed by the project
  (`bench/perf/stats`, a port of the go-moremath code benchstat uses): p is
  an exact ratio of arrangement counts, ties included, wherever benchstat
  uses the exact distribution (no ties and at most 50 values per side, or
  ties and at most 25), and the normal approximation benchstat uses
  otherwise; the interval takes benchstat's order statistics and its
  percentage, max(hi/median − 1, 1 − lo/median)·100, is computed exactly.
  A row is significant when p ≤ 0.05. Every median, p-value, verdict and
  interval is cross-checked against benchstat's to its printed precision
  (median relative difference at most 1e-9, p within 0.0005, interval within
  0.5 percentage points, same verdict), else the command fails.
  `compare.txt` and the sample files keep benchstat's full output.
* `warmup.tsv` holds the median time per operation of every task and round
  across processes, with the round-over-round change in percent, both
  computed exactly from each process's summed `ElapsedNs` and `Count` and
  printed with `stats.DecimalString`; keys without a count (mixed-unit
  sequences, disabled items) and untimed keys have no time per operation and
  no row. It has no sweep column: the rounds of a sweep run different
  parameter values, so a round-to-round change across a sweep step mixes the
  parameter's effect with warm-up and is not warm-up.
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
| `structure` | `structure/structure.bench` | `graph/csr`, `graph/csr/storecsr`, `search`, `search/internal/storeproj` |
| `analytics` | `analytics/analytics.bench` | `graph/csr`, `search/centrality`, `search/community`, `search/flow` |
| `tier2` | `tier2/tier2.bench` | `search/centrality`, `search/extern`, `store/bulk`, `store/csrfile` |
| `lpgmvcc` | `lpgmvcc/*.bench` | `graph/lpg`, `graph/lpg/schema`, `graph/mvcc` |
| `indexes` | `indexes/indexes.bench` | `graph/index`, `graph/index/bsi`, `graph/index/btree`, `graph/index/count`, `graph/index/hash`, `graph/index/label`, `graph/index/relprop`, `graph/index/stats`, `graph/lpg` |
| `interchange` | `interchange/interchange.bench` | `graph/io/csv`, `graph/io/dot`, `graph/io/graphml`, `graph/io/jsonl`, `store/bulk` |
| `durability` | `durability/*.bench` | `graph/csr`, `store`, `store/checkpoint`, `store/recovery`, `store/snapshot`, `store/txn`, `store/wal` |
| `observatory` | `observatory/all.bench` | the `bench/contention` workloads' surface: `bolt/packstream`, `bolt/proto`, `bolt/server`, `cypher`, `cypher/exec`, `graph/adjlist`, `graph/csr`, `graph/generation`, `graph/index`, `graph/index/btree`, `graph/index/count`, `graph/index/hash`, `graph/index/label`, `graph/lpg`, `graph/mvcc`, `search`, `search/centrality`, `store/checkpoint`, `store/txn`, `store/wal` |
| `observability` | `observability/*.bench` | `metrics` |
| `wire` | `wire/*.bench` | `bolt/packstream`, `bolt/proto`, `bolt/server`, `cypher`, `graph/lpg` |
| `quality` | `quality/*.bench` | `cypher`, `graph/csr`, `search`, `search/centrality`, `search/community` |
| `selftest` | `selftest.bench` | `store`, `store/bulk` (framework self-test) |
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
| `BSIAggregate` | query |  | cypher, graph/index/bsi, store/index |
| `BSIBuild` | entry |  | cypher, graph/index/bsi, store/index |
| `BellmanFord` | node | graph: string = negdag | search, graph/csr |
| `Betweenness` | node | graph: string = rmat | search/centrality, graph/csr |
| `BetweennessParallel` | node | workers: int = 4, graph: string = rmat | search/centrality, graph/csr |
| `BiBFS` | query | graph: string = rmat | search, graph/csr |
| `BidirectionalDijkstra` | query | graph: string = rmat | search, graph/csr |
| `BoltRoundTrip` | row | transport: string = tcp, query: string = MATCH (n:N) WHERE n.v < 64 RETURN n.v AS v, n.name AS name, n.v * 0.5 AS half | bolt/server, bolt/proto, bolt/packstream |
| `BoltServer` | node (fixture build) | nodes: int = 0 | cypher, graph/lpg |
| `BulkImport` | record |  | store/bulk |
| `BulkLoad` | edge | degree: int = 8 | store/bulk, store/csrfile |
| `CSRBuild` | arc |  | graph/adjlist, graph/csr |
| `CSRBuildSymmetric` | arc | onepass: bool = true | graph/adjlist, graph/csr |
| `CSRFileOpen` | open | keep: bool = false | store/csrfile |
| `CSRFileScan` | edge |  | store/csrfile |
| `CSVRead` | record |  | graph/io/csv, store/bulk, graph/io/internal/storeio, graph/codec |
| `CSVWrite` | record |  | graph/io/csv, store/kernel, graph/io/internal/storeio, graph/codec, store/record |
| `Checkpoint` | checkpoint |  | store/checkpoint, store/pagecache, store/wal |
| `Closeness` | node | graph: string = rmat | search/centrality, graph/csr |
| `CommitAbortMix` | tx | keys: string = disjoint | graph/lpg, graph/mvcc, store/record, store/undo |
| `ContentionFixture` | fixture (fixture build) | workload: string (required) | bolt/packstream, bolt/server, cypher, graph/adjlist, graph/csr, graph/generation, graph/index, graph/index/btree, graph/index/count, graph/index/hash, graph/index/label, graph/lpg, graph/mvcc, internal/metrics, internal/metrics/prometheus, search, search/centrality, store/checkpoint, store/pagecache, store/txn, store/wal |
| `ContentionOp` | ops |  | bolt/packstream, bolt/proto, bolt/server, cypher, cypher/exec, graph/csr, graph/generation, graph/index, graph/index/btree, graph/index/count, graph/index/hash, graph/index/label, graph/lpg, graph/mvcc, internal/metrics, internal/metrics/prometheus, search, search/centrality, store/pagecache, store/wal |
| `CoreEdges` | arc (fixture build) | degree: int = 8, width: int = 0 | graph, bench/perf/feed, graph/adjlist |
| `CountLookup` | query |  | store/kernel, graph/index/count |
| `CountTriangles` | triangle | graph: string = simple | search, graph/csr |
| `CountTrianglesParallel` | triangle | workers: int = 4, graph: string = simple | search, graph/csr |
| `CypherEngine` | node (fixture build) | plancache: string = warm, target: string = store | cypher, bench/perf/fixture, store, graph/lpg/paged |
| `CypherExplain` | plan | golden: string = bench/perf/scripts/execution/builtins.golden | cypher, cypher/ir |
| `CypherExplicitTx` | tx | stmt: string (required), n: int = 2 | cypher, cypher/exec, graph/lpg, graph/mvcc |
| `CypherFunction` | rows | fn: string (required), n: int = 1000, golden: string = bench/perf/scripts/execution/builtins.golden | cypher, cypher/funcs |
| `CypherMixed` | op | op: string (required), reads: int = 9 | cypher, cypher/exec, graph/lpg, graph/mvcc, store/wal, store/checkpoint |
| `CypherMixedEngine` | block (fixture build) | dir: string = bench/perf/scripts/execution/ldbc, files: string = ic1,ic11,ic13,ic14, golden: string = bench/perf/scripts/mixed/loadtest.golden, blocks: int = 1024 | cypher, store |
| `CypherProcedure` | rows | proc: string (required), golden: string = bench/perf/scripts/execution/builtins.golden | cypher, cypher/procs |
| `CypherProfile` | plan | golden: string = bench/perf/scripts/execution/builtins.golden | cypher, cypher/exec |
| `CypherQueries` | query (fixture build) | dir: string = bench/perf/scripts/execution/ldbc, files: string = ic1,ic2,ic3,ic4,ic5,ic6,ic7,ic8,ic9,ic10,ic11,ic12,ic13,ic14, golden: string = bench/perf/scripts/execution/ldbc-read.golden, reps: int = 10, width: int = 0 | bench/perf/feed |
| `CypherQuery` | rows |  | cypher, cypher/exec, cypher/expr, graph/lpg, graph/index, graph/lpg/value, store/record, store/pagefile |
| `CypherQueryCold` | rows |  | cypher, cypher/exec, cypher/expr, graph/lpg, graph/index, graph/lpg/value, store/record, store/pagefile |
| `CypherVerifyWrites` | check |  | cypher |
| `CypherWrite` | stmt | stmt: string (required) | cypher, cypher/exec, graph/lpg, graph/mvcc |
| `DFS` | node | graph: string = rmat | search, graph/csr |
| `DOTWrite` | record |  | graph/io/dot, graph/io/internal/storeio, graph/codec, store/record |
| `Diameter` | node | graph: string = rmat | search, graph/csr |
| `Dijkstra` | node | graph: string = rmat | search, graph/csr |
| `DiskBytes` | byte |  |  |
| `DiskUsage` | probe |  |  |
| `EdgeCreate` | edge | keys: string = disjoint | graph/lpg, graph/mvcc, store/record |
| `EdmondsKarp` | query | graph: string = flow | search/flow |
| `Eigenvector` | node | tolerance: float = 1e-6, graph: string = simple | search/centrality, graph/csr |
| `ExternBFS` | node |  | search/extern, store/csrfile |
| `ExternPageRank` | node | tolerance: float = 1e-6 | search/extern, store/csrfile |
| `FluentQuery` | rows | shape: string (required) | graph/query, graph/lpg/paged, store/kernel |
| `FrontendCorpus` | stmt | corpus: string = cypher/parser/testdata/examples-corpus.json, golden: string = bench/perf/scripts/frontend/corpus.golden, width: int = 0 | bench/perf/feed, cypher/parser |
| `GenerationAcquire` | acquire | wait: bool = false | graph/generation |
| `GenerationOpen` | csr (fixture build) |  | graph/csr, graph/generation |
| `GenerationPublish` | publish | count: int = 0, interval: duration = 100us | graph/generation |
| `GraphMLRead` | record |  | graph/io/graphml, store/bulk, graph/io/internal/storeio, graph/codec, graph/lpg/value, graph/io/internal/jsontext |
| `GraphMLWrite` | record |  | graph/io/graphml, store/kernel, graph/io/internal/storeio, graph/codec, store/record, graph/lpg/value |
| `GraphalyticsCheck` | node | algorithm: string (required), graph: string (required) | search, search/centrality, search/community, graph/csr |
| `GraphalyticsGraph` | arc (fixture build) | dataset: string (required), name: string | internal/shapegen, graph/csr |
| `GroupCommit` | tx | ops: int = 2 | store/txn, store/wal, store/txn/pagedcommit, store/record, store/undo, store/pagefile |
| `Harmonic` | node | graph: string = rmat | search/centrality, graph/csr |
| `Hierholzer` | arc | graph: string = euler | search, graph/csr |
| `HierholzerUndirected` | edge | graph: string = euler | search, graph/csr |
| `Hungarian` | row |  | search |
| `IndexBuild` | entry | kind: string (required) | store/index, store/btree, graph/lpg/paged, store/kernel |
| `IndexOpen` | node (fixture build) | degree: int = 4 | store/bulk, graph/lpg/paged, bench/perf/fixture |
| `IndexVerify` | check |  | store/index, store/btree, graph/lpg/paged, store/kernel |
| `IndexedWrite` | write | indexes: bool = true | graph/lpg/paged, store/index |
| `InterchangeOpen` | record (fixture build) | degree: int = 4 | bench/perf/fixture, store/bulk, graph/io/csv, graph/io/graphml, graph/io/jsonl |
| `JSONLRead` | record |  | graph/io/jsonl, store/bulk, graph/io/internal/storeio, graph/codec, graph/lpg/value, graph/io/internal/jsontext |
| `JSONLWrite` | record |  | graph/io/jsonl, store/kernel, graph/io/internal/storeio, graph/codec, store/record, graph/lpg/value |
| `KCore` | node | graph: string = simple | search, graph/csr |
| `Katz` | node | tolerance: float = 1e-6, graph: string = rmat | search/centrality, graph/csr |
| `LabelAddRemove` | write | keys: string = disjoint | graph/lpg, graph/mvcc, store/record, store/undo |
| `LabelPropagation` | node | graph: string = simple | search/community, graph/csr |
| `LabelScan` | node |  | store/kernel, store/index |
| `Leiden` | node | graph: string = simple | search/community, graph/csr |
| `MVCCChurn` | write | n: int = 256 | graph/lpg, graph/mvcc |
| `MVCCOpen` | node (fixture build) | hot: int = 4, schema: bool = false | graph/lpg, graph/lpg/paged, store/index |
| `MVCCVerify` | check |  | graph/lpg, graph/mvcc |
| `MaxFlow` | query | graph: string = flow | search/flow |
| `MetricsBackend` | backend (fixture build) |  | metrics, internal/metrics, internal/metrics/prometheus |
| `MetricsCheck` | execution | counters: string (required), task: string (required) | internal/metrics/prometheus |
| `MetricsEmitFixture` | fixture (fixture build) |  | bench/contention, metrics, internal/metrics, internal/metrics/prometheus |
| `MetricsEmitOp` | ops |  | bench/contention, internal/metrics, internal/metrics/prometheus |
| `MetricsMark` | mark | counters: string (required), task: string (required) | internal/metrics/prometheus |
| `MetricsScrape` | scrape |  | internal/metrics/prometheus |
| `MinCostMaxFlow` | query | graph: string = flow | search/flow |
| `Modularity` | node | algorithm: string = leiden, graph: string = cliques | search/community, graph/csr |
| `NodeCreate` | node | keys: string = disjoint | graph/lpg, graph/mvcc, store/record |
| `PackStreamDecode` | value | values: int = 0 | bolt/packstream |
| `PackStreamEncode` | value | values: int = 0 | bolt/packstream |
| `PageRank` | node | tolerance: float = 1e-6, damping: float = 0.85, graph: string = rmat | search/centrality, graph/csr |
| `PageRankError` | node | graph: string = rmat, tolerance: float = 1e-6, damping: float = 0.85 | search/centrality, graph/csr |
| `Parse` | stmt |  | cypher/parser, cypher/parser/gen, cypher/ast |
| `PathsGraph` | arc (fixture build) | gen: string = rmat, name: string, nodes: int = 0, degree: int = 8 | graph/csr, internal/shapegen |
| `PathsSources` | feed (fixture build) | width: int = 0 |  |
| `PersonalisedPushPageRank` | query | epsilon: float = 1e-6, graph: string = rmat | search/centrality, graph/csr |
| `PlannerQError` | query | dir: string = bench/perf/scripts/quality/qerror, queries: string = qe1,qe2,qe3,qe4,qe5,qe6,qe7,qe8,qe9,qe10 | cypher, cypher/explain, graph/index/stats |
| `PortalBaseFetch` | byte (fixture build) |  | bench/perf/tasks/portalbase |
| `PortalBaseIngest` | element (fixture build) | path: string = bulk, batch: int = 200000 | store/bulk, store, store/txn, store/checkpoint, graph/lpg/paged |
| `PortalBaseOpen` | element (fixture build) |  | store, store/recovery, graph/lpg/paged, cypher |
| `PortalBaseParse` | record |  | bench/perf/tasks/portalbase |
| `PortalBaseQuestion` | question | id: string (required) | cypher, cypher/exec, cypher/expr, graph/lpg, graph/index, graph/csr, search, search/centrality, search/community |
| `PortalBaseQuestions` | row (fixture build) |  | cypher, graph/adjlist, graph/csr |
| `PortalBaseSchema` | object |  | cypher, cypher/exec, graph/index, graph/index/relprop |
| `PortalBaseWrite` | question | id: string (required) | cypher, cypher/exec, graph/lpg, graph/mvcc, store/wal |
| `PrepareCold` | stmt |  | cypher, cypher/parser, cypher/sema, cypher/ir |
| `PrepareWarm` | stmt |  | cypher, cypher/parser, cypher/ir |
| `PrimMST` | node | graph: string = simple | search, graph/csr |
| `PropGet` | read | keys: string = disjoint | graph/lpg, graph/mvcc, store/record |
| `PropSet` | write | keys: string = disjoint | graph/lpg, graph/mvcc, store/record |
| `ProtoChunk` | message | values: int = 0, big: int = 1 | bolt/proto |
| `ProtoDechunk` | message | values: int = 0, big: int = 1 | bolt/proto |
| `PushRelabelMaxFlow` | query | graph: string = flow | search/flow |
| `QualityGraph` | arc (fixture build) | gen: string = cliques, name: string, k: int = 4, size: int = 16, pin: int = 50, pout: int = 2, n: int = 300, mu: int = 20, nodes: int = 0, degree: int = 8 | internal/shapegen, graph/csr |
| `QualityReport` | view |  | bench/perf/report |
| `Recovery` | tx |  | store, store/recovery, store/wal, graph/lpg/paged |
| `RecoveryLog` | tx (fixture build) | txs: int = 0, ops: int = 4 | store, store/txn, store/wal, graph/lpg/paged |
| `RepAll` | view |  | bench/perf/report |
| `RepSelectByPref` | view | prefix: string (required) | bench/perf/report |
| `RepSumByName` | view |  | bench/perf/report |
| `RepSumByNameRound` | view |  | bench/perf/report |
| `RepSumByPref` | view | prefix: string (required) | bench/perf/report |
| `RepSumByPrefRound` | view | prefix: string (required) | bench/perf/report |
| `SchemaValidatedWrite` | write | keys: string = disjoint | graph/lpg, graph/lpg/paged, store/index, graph/mvcc |
| `SeekEq` | query |  | store/index, store/btree, store/kernel |
| `SeekRange` | query | kind: string = node | store/index, store/btree, store/kernel |
| `SelfDraw` | item |  | bench/perf/feed |
| `SelfFixture` | node (fixture build) | nodes: int = 200, degree: int = 4, target: string = store | bench/perf/fixture, store, store/bulk |
| `SelfOpenFeed` | feed (fixture build) | width: int (required), count: int (required) | bench/perf/feed |
| `SelfWork` | iter | n: int = 1000 |  |
| `Sema` | stmt |  | cypher/sema |
| `SnapshotCheck` | check | wait: duration = 10s | graph/lpg, graph/mvcc |
| `SnapshotPin` | node | n: int = 256 | graph/lpg, graph/mvcc |
| `SnapshotRead` | node | n: int = 256, pinned: bool = false | graph/lpg, graph/mvcc |
| `SnapshotRelease` | node |  | graph/lpg, graph/mvcc |
| `StoreDB` | node (fixture build) | nodes: int = 0, degree: int = 0 | store, bench/perf/fixture |
| `StoreOpen` | open |  | store, store/recovery, graph/lpg/paged, store/wal, store/pagefile, store/record, store/undo, graph/codec |
| `StoreVerify` | page |  | store/check |
| `StructureGraph` | arc (fixture build) | gen: string = rmat, name: string, nodes: int = 0, degree: int = 8 | graph/csr, internal/shapegen |
| `StructureSources` | feed (fixture build) | width: int = 0 |  |
| `StructureStore` | arc (fixture build) | graph: string = rmat | store/bulk, graph/lpg/paged, bench/perf/fixture |
| `TarjanSCC` | node | graph: string = rmat | search, graph/csr |
| `Tier2Sources` | feed (fixture build) | width: int = 0 |  |
| `TopologicalSort` | node | graph: string = dag | search, graph/csr |
| `TxCommit` | tx | ops: int = 8 | store/txn, store/wal, store/txn/pagedcommit, store/record, store/undo, store/pagefile |
| `UnionFind` | arc | impl: string = slice | ds |
| `WALAppend` | frame | bytes: int = 256, sync: bool = true | store/wal |
| `WALOpen` | log (fixture build) |  | store/wal |
| `WCC` | node | graph: string = rmat | search, graph/csr |
| `WCCParallel` | node | workers: int = 4, graph: string = rmat | search, graph/csr |
| `WCCStore` | node |  | search, graph/csr, graph/csr/storecsr, search/internal/storeproj, store/kernel |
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
| `latency.max` | int | 10000000 | maximum latency samples one '>' execution keeps; more aborts the run |
| `lpgmvcc.fail.round` | int | -1 | round in which write tasks fail (-1: never) |
| `metrics.backend` | string | noop | process metrics backend, header only, one per run: noop or prometheus |
| `parallel.max` | int | 4096 | maximum width of a parallel block |
| `paths.iters` | int | 1 | per-worker repetitions of the paths kernels, written ': ${paths.iters}' |
| `portalbase.cache` | string | /Volumes/BKUP/datasets/portalbase/raw | download cache of the real Portal BASE snapshot (outside the repository) |
| `portalbase.decoders` | int | 4 | goroutines decoding the source files ahead of the normaliser, plus one graph writer (0: the sequential load) |
| `portalbase.pagecache` | int | 0 | page-cache bytes of the store PortalBaseOpen opens (0: the store-sized default of store.Options.PageCacheBytes) |
| `portalbase.years` | string |  | years of the real snapshot to load: empty for the scale's selection, or a comma-separated list such as 2025 |
| `records.max` | int | 1000000 | maximum records between ClearStats controls |
| `scale` | string | small | workload size: tiny, small or large |
| `seed` | string |  | run seed, a decimal uint64 |
| `selftest.fail.round` | int | -1 | round in which SelfWork fails (-1: never) |
| `selftest.fail.worker` | int | -1 | worker on which SelfWork fails (-1: any) |
| `spans.max` | int | 10000000 | maximum measured intervals held for exact union merging; more aborts the run |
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
