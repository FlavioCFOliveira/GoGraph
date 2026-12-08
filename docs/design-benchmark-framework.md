# Design: the benchmark framework and its Lucene principle map

**Task rmp #3231** · sprint 377 "Lucene Inspired Benchmark Framework" · 2026-12-07

Status: **design record, implemented.** Every row below names the sprint task
that delivered it; the record was reconciled with the code by #3262. The user
guide, with the generated task catalogue, is
[`benchmark-framework.md`](benchmark-framework.md); sections 10 to 15 record
what the sprint added after the first design.

Sources:

* **BT** = `lucene/benchmark/src/java/org/apache/lucene/benchmark/byTask` in
  Apache Lucene `releases/lucene/10.6.0` (commit `4ae946e5`), cloned at
  `/Volumes/DataAUX/refs/lucene`.
* **Study** = `/Volumes/DataAUX/refs/lucene-benchmark-study.md`, the cited
  source study and empirical run of that release. Section numbers below (§N)
  refer to it.

---

## 1. Objective

Measure, deterministically and by the same principles as Lucene's benchmark
module, the performance of every GoGraph component. A benchmark is a workload
script run by one generic engine; every measured execution yields one record;
reports are views over those records; and the framework fixes the weaknesses
the study found in Lucene (§12) instead of inheriting them.

This record is written once so that no later task of sprint 377 re-derives a
decision or a mapping (CLAUDE.md, The inspiration protocol, steps 3 and 8).

## 2. Decisions taken

The user took six architecture decisions on 2026-12-06 (sprint 377 log, entry
385), each as recommended.

| # | Question | Chosen | Rejected |
|---|---|---|---|
| 1 | Location | `bench/perf/…` — outside the public API (`docs/semver.md`); may import `internal/*` | `internal/perf`; a nested module under `tools/` |
| 2 | Workload format | Lucene-style text scripts (`.bench`), with the parser defects of §3.2 fixed | strict JSON; Go-literal specs |
| 3 | Runner | `cmd/gograph-bench` CLI (`run`, `parse`, `list`, `sample`, `compare`, `micro`, `publish`), sampling across separate processes | `go test` harness only; both |
| 4 | Committed results | summaries only, under `docs/benchmarks/`; raw records stay on `/Volumes/DataAUX` | raw record files; a release report only |
| 5 | Micro layer and `bench/contention` | the 727 existing `go test` benchmarks stay unchanged as the micro layer, run across processes by `micro`; `bench/contention` workloads join through an adapter | migrating them; macro layer only |
| 6 | Significance test | the external `benchstat` binary | a `golang.org/x/perf` dependency; an own implementation |

Synergy decision in the same entry: backlog task #2069 (stale
`docs/benchmarks` baselines) joins the sprint, after the micro runner (#3259).

## 3. Principle map (study §11, essential principles #1–#21)

| Lucene §11 | Lucene source | Go mechanism | Task |
|---|---|---|---|
| #1 Workload as data | `BT/Benchmark.java`, `BT/utils/Config.java`, `BT/utils/Algorithm.java` | `.bench` text parsed by `script.Parse`, resolved by `perf.Bind` against an explicit `perf.Registry`, run by `perf.Engine.Run`; the CLI only loads and runs | #3233, #3234, #3239 |
| #2 Uniform task contract | `BT/tasks/PerfTask.java` (`runAndMaybeStats`) | `perf.Task`: `Setup` and `Teardown` around every execution, outside the timed region; measured `Do` returns `Result{Count, Digest}` | #3234 |
| #3 Shape by composition | `Algorithm.java`, `BT/tasks/TaskSequence.java` | grammar `{ }`, `[ ]`, `: N`, `: *`, `: 5s`, `: N : R/s`, `: ${prop}`, `&`; serial execution in the engine core, the others in the concurrency layer | #3233, #3234, #3235 |
| #4 One record per measured execution | `BT/stats/TaskStats.java`, `Points.markTaskStart/markTaskEnd` | `perf.Record` streamed to a `perf.Sink`: path, round, run number, worker, monotonic start and elapsed ns, count, expected errors, digest, allocation delta, overlap, exact latency sample set | #3232, #3234 |
| #5 Explicit measurement granularity | `TaskSequence.setNoChildReport`, `Algorithm` case `-`, `shouldNotRecordStats` | `>` suppresses child records and attaches the exact latency sample set instead; `-` zeroes a task's **or a sequence's** count; controls never record; `latency.every` sampling | #3233, #3234 |
| #6 Task-defined work units | `BT/package-info.java`, `ReadTask.withTopDocs` | `TaskType.Unit` (required at registration) and `Result.Count`; a task is compared only with itself | #3234 |
| #7 Reproducible inputs | `BM/build.gradle`, `BT/feeds/SingleDocSource.java`, `DocMaker` (`Random(179)`), `AbstractQueryMaker.nextQnum` | seeded feeds consumed round-robin; generated fixtures from `internal/shapegen`; a gate against unseeded randomness | #3236, #3237, #3260 |
| #8 Explicit rewind and reset | `ResetInputsTask`, `PerfRunData.resetInputs/reinit` | controls `ResetInputs` (rewinds every registered `perf.Input`) and `ResetSystem(erase: bool)` (closes states in reverse open order, erases `Eraser` states, `runtime.GC()`, `debug.FreeOSMemory()`, resets the clock) | #3234, #3236 |
| #9 Rounds as repetition and sweep | `Config.newRound`, `Config.get*`, `ReportTask.tableTitle` | `NewRound` control; `key = sweep(col: v1, v2)` cycles by round; `Record.Round`; sweep columns in reports | #3233, #3234, #3238 |
| #10 Interleaved in-process A/B | `conf/shingle.alg`, `conf/english-porter-comparison.alg` | variants alternate inside each round after `ResetInputs`; across processes, counterbalanced baseline/candidate order | #3234, #3258 |
| #11 Scripted warm-up | `conf/highlighters-postings.alg`, `ClearStatsTask` | warm-up as named sequences or early rounds, excluded by `ClearStats` or report selection; the warm-up curve is measured | #3234, #3238, #3241 |
| #12 Hidden caches off by default | `PerfRunData.setIndexReader` (`setQueryCache(null)`) | **declared and recorded, not disabled** (§6): the plan cache and the CSR pair cache are production behaviour; `CypherEngine` records their state in the run header | #3238, #3240 |
| #13 Static, explicit concurrency | `TaskSequence.doParallelTasks`, `Constants.PARALLEL_TASK_THREAD_NAME_PREFIX` | `[ … ] : N` starts exactly N × children workers; each gets `perf.Worker{Index, Width}`, stable for the block | #3235 |
| #14 Input partitioned by worker index | `ReutersContentSource.getNextDocData` | feeds stride by `Worker.Index` and `Width`, never by scheduling order or goroutine identity | #3236 |
| #15 Reports are views over raw records | `BT/tasks/Rep*Task.java` | the engine only streams `Record`s; views (all, by name, by name+round, by prefix, by prefix+round) are computed from them | #3238 |
| #16 Self-describing runs | `Config.printProps`, `Benchmark.exec` | `script.Print` canonical form plus effective properties in a run header; `gograph-bench parse` prints it | #3233, #3238, #3239 |
| #17 The harness is tested | `BTT/byTask/TestPerfTasksParse.java`, `TestPerfTasksLogic.java` | engine semantics asserted with exact counts (ported from `TestPerfTasksLogic`), table-driven parse tests, round-trip property, `FuzzParse`; every shipped script parses in a gate | #3233, #3234, #3262 |
| #18 Separate micro and macro layers | `lucene/benchmark-jmh` | the 727 `go test` benchmarks are the micro layer, run across independent processes by `micro`; `bench/perf` is the macro layer | #3259 |
| #19 Benchmark kernels verified | `TestVectorScorerBenchmark` | `Result.Digest` per execution; each family checks its kernels against a reference implementation | #3234, #3245 |
| #20 Result quality measured apart | `QY/QualityBenchmark.java`, `QY/QualityStats.java` | modularity, PageRank error and planner q-error measured by their own tasks | #3257 |
| #21 Physical layout controlled | `lucene/misc/.../IndexRearranger.java`, LUCENE-9694 | deterministic fixtures on the data drive with a layout fingerprint recorded per run | #3237 |

## 4. Lucene mechanics translated (study §11 #22, incidental)

| Lucene mechanic | GoGraph translation |
|---|---|
| Reflection lookup of `<Name>Task`, `alt.tasks.packages` | an explicit `perf.Registry` value; no package-level registry and no `init` registration |
| `java.util.Properties` header | a strict header: `name = value` lines ended by `---`; unknown properties fail `Bind` |
| `StreamTokenizer` quirks | a hand-written lexer with `name:line:col` errors and a fuzz target |
| `System.gc()` / `runFinalization()` | `runtime.GC()` + `debug.FreeOSMemory()` inside `ResetSystem` |
| Thread priorities (`&N`) | dropped: `&` takes no priority |
| JMH forks, `-Xms=-Xmx`, `AlwaysPreTouch` | separate OS processes per sample (`internal/subproc`, `internal/testbin`) |

## 5. Weakness map (study §12 #1–#19)

| §12 | Weakness | Fix | Task |
|---|---|---|---|
| #1 | Non-monotonic millisecond timer | `time.Now`/`time.Since` monotonic nanoseconds | #3232, #3234 |
| #2 | No dispersion statistics | `stats.Summary` (n, min, max, mean, median, stddev, exact quantiles); exact latency quantiles (`stats.Samples`); significance by `benchstat` across processes | #3232, #3241, #3258 |
| #3 | No per-operation latency distribution | `stats.Samples` (every sample kept, exact nearest-rank quantiles, every value in `records.jsonl`; the earlier `stats.Histogram` had a 0.78125 % quantile error) on every `>` record, sampled by `latency.every`; paced samples are response times | #3232, #3234, #3273, #3274, #3284 |
| #4 | Memory as two point samples | exact `stats.RuntimeSample` allocation-volume deltas (`runtime.ReadMemStats`) per exclusive record with `alloc.exact`; `stats.PeakRSS` per process | #3232, #3241, #3272 |
| #5 | No warm-up or GC noise control | warm-up curve; separate processes per sample; `ResetSystem` GC. There is no JIT in Go; GC noise is the remaining source | #3241, #3259 |
| #6 | `rec/s` mixes summed counts and summed elapsed | views compute rates per record and wall-clock rates over the exact union of the row's own records' measured work, so concurrent records count once; rows are keyed by record path | #3238, #3274, #3284 |
| #7 | Reset gaps (three CONFIRMED in §10.4) | `perf.Input.Rewind` contract; every feed has a test that a rewind replays the same items | #3236 |
| #8 | Reuters striding depends on thread names | explicit `Worker{Index, Width}` passed to every `Do` | #3235, #3236 |
| #9 | Exceptions in parallel workers are lost | any task error aborts the run with a `perf.TaskError` naming path, round and worker; parallel workers join and report | #3234, #3235 |
| #10 | `: Ns` ignored by parallel and paced sequences; `sleep(1)` polling | timed repetition honoured by every sequence kind; timer-based pacing with a bounded clock-polling tail (a tenth of the step, at most 5 ms) | #3235, #3273 |
| #11 | Results not validated | `Result.Digest` and per-family reference checks | #3234, #3245 |
| #12 | Text-only output | machine-readable outputs; comparison tooling | #3238, #3258 |
| #13 | Corpus downloads not checksum-verified | generated fixtures with a recorded fingerprint; no download | #3237 |
| #14 | Unknown properties silently ignored | `Bind` rejects unknown tasks, parameters and properties, listing the known names | #3234 |
| #15 | Documentation rot | framework guide and a catalogue-freshness gate | #3262 |
| #16 | `Algorithm.extractTasks` recursion bug | the AST is walked over each node's own children; round-trip property and fuzz target | #3233 |
| #17 | JMH unseeded randomness | gate unseeded randomness in benchmark code | #3260 |
| #18 | `numParallelTasks` never reported | `Record.Overlap` is recorded and shown by report views | #3234, #3238 |
| #19 | Background-thread test disabled because it hangs | background items stopped by context cancellation and joined; `goleak` in every package | #3235 |

## 6. Hidden caches: declared, not disabled

Lucene disables its query cache to keep iterations equal (§11 #12). GoGraph's
caches are production behaviour, so disabling them would measure a system
nobody runs. The cypher plan cache (`cypher/plan_cache.go`) and the CSR pair
cache (`cypher/api.go`, `csrPairCache`, switchable with `DisableCSRPairCache`)
stay on by default. Each run **declares** them: `CypherEngine` annotates the
run header with `cypher/plan_cache` (enabled, state, capacity) and
`cypher/csr_pair_cache` (enabled), and a script that measures cold behaviour
sets `CypherEngine(plancache: "cold")` or `csrpaircache: "off"` explicitly
(#3240).

## 7. Empirical additions beyond Lucene

The study's run of Lucene 10.6.0 (§10.3, §10.4) found three gaps that a port
must close; none is a Lucene principle, all are measured facts.

1. **Per-process sampling.** Rounds inside one JVM agreed within 1 %; two JVMs
   differed by about 12 % (§10.3). Repetition inside one process does not
   sample process-level noise, so a measurement is several separate processes
   compared with `benchstat` (#3241, #3258, #3259).
2. **Measurable warm-up.** Indexing ran at 88k → 154k → 238k docs/s over rounds
   0–2 (§10.3). Warm-up is measured as a curve per round, and the steady-state
   selection is explicit (#3241).
3. **Verified rewind.** `ResetInputs` failed to rewind three of four sources
   probed (§10.4). Every feed carries a test that a rewind replays the same
   sequence (#3236).

## 8. Reused infrastructure

| Existing piece | Reused for | Task |
|---|---|---|
| `bench/contention` | its workloads run as framework tasks through an adapter; its per-worker sample buffers and `samplePhase` (`observatory.go`) are the model for per-worker histograms and `latency.every` | #3232, #3234, #3253 |
| `internal/shapegen` | deterministic graph shapes for fixtures | #3237 |
| `internal/subproc` | re-executing a binary in a named mode for per-process samples | #3241 |
| `internal/testbin` | building child executables outside `TMPDIR` | #3241, #3259 |
| `wal.SyncLatency` (`store/wal/sync_latency.go`) | seeded fsync latency in durability workloads on the RAM drive | #3252 |
| `scripts/bench_gate.sh` | the existing `benchstat` regression gate, kept for the micro layer | #3259 |

## 9. Engine semantics (#3234, #3235)

* A sequence adds no count of its own: count, expected-error count and digest
  are its children's sum (Lucene `testDisableCounting`, confirmed in §10.3).
  A sequence's `: N` repeats its children inside one execution and one record.
* `ErrExhausted` ends the nearest `: *` sequence; an interrupted execution emits
  no record; reaching the root aborts the run.
* `records.max` (default 1 000 000) bounds the records between `ClearStats`
  controls (`ErrRecordLimit`); `latency.every` (default 1) samples one
  direct-child execution in N with phase `worker % N`.
* Parallel blocks, timed repetition (`: 5s`), pacing (`: N : R/s`) and
  background items (`&`) run as #3235 delivered them: `[ c1 … ck ] : N` starts
  N×k workers behind a barrier, each with a stable `Worker{Index, Width,
  Iter}`; `: 5s` holds for serial, parallel and paced sequences; pacing starts
  operation k at t0 + k/R (see the pacing item below); a background item is stopped by context
  cancellation and joined when its sequence's other children finish.
  `[ … ] : *` is refused at bind time, and `parallel.max` bounds every
  width.
* Measured region (#3272, #3273, #3283): a task's `ElapsedNs` is its `Do`;
  every worker accumulates the intervals of its `Do` calls, and an enclosing
  record's `ElapsedNs` is exactly the union of the intervals it contains: the
  sum of its children's for a serial sequence, the merged union of every
  worker's intervals for a parallel block or a sequence with background
  items. `Setup`, `Teardown`, `Verify`, controls, report tasks and the
  framework's own work are outside every interval, so no record is charged
  for them. (The engine of #3272 subtracted bracketed framework intervals
  from the window instead; an unbracketed line and every `Setup`, `Teardown`
  and control leaked into enclosing records.) Records of parallel workers and background items are buffered per
  worker and handed to the sink after the block or item ends, so no worker
  contends on the sink while others are measured.
* Pacing (#3273): operation k is scheduled at t0 + k/R and waited for with a
  timer that stops a tenth of the step before the slot, then polls the clock.
  A paced execution reports its virtual timeline (each operation starts at
  max(its slot, the previous operation's virtual end) and lasts its measured
  `ElapsedNs`, closed no earlier than the end of the last used slot), so n
  operations that keep up span exactly n/R; a paced parallel block reports
  its latest virtual end, measured, never closed at n/R (#3283); a latency
  sample adds the virtual queueing delay behind the slot (the HdrHistogram/wrk2
  correction of coordinated omission). The scheduler's lateness is reported
  in `PaceLateNs`/`PaceLateMaxNs`, never charged; a start later than the
  slack counts in `PaceLateStarts` and marks the record (#3283).
* Allocation (#3272): `runtime/metrics` publishes small allocations only when
  a cached span is replaced (`runtime/mcache.go`, `refill`, `releaseAll`), so
  it cannot give a per-record figure. `runtime.ReadMemStats` is exact but
  stops the world (about 19 µs) and empties the allocation caches, which
  slows the next allocations of the measured code (+71 % on a small
  allocating Do). Allocation is therefore measured only with the
  `alloc.exact` property, only on the main worker, as the sum of exact reads
  around each `Do` the record contains, and only when no other benchmark
  goroutine ran during those `Do`s; otherwise `AllocMeasured` is false. A
  record emitted beside other workers, a parallel block and a sequence with
  background items would count concurrent `Setup`, `Teardown` and other
  workers' allocations, so they never carry figures (#3283). Every record of
  an `alloc.exact` round is untimed: the reads perturb its timings, which are
  therefore not emitted (#3284).

## 10. Core additions to the task contract

* `TaskType.Serial` marks a task that must not run inside a parallel block or
  a background item (for example `CypherQueryCold`, whose setup clears the
  shared plan cache); `Bind` rejects it there, naming the enclosing block
  (#3250).
* `TaskType.Check` validates a bound item's parameters once per item, so an
  invalid value is a bind error (exit 2), not a run failure (#3253).
* Property-only options of `ParamSpec`: `Check` validates every value of the
  property, default included; `NoSweep` rejects a sweep; `RequiresTask` rejects
  a set property that no task of the script reads (`metrics.backend` uses all
  three, #3255).
* `scale` is an engine property (`tiny`, `small`, `large`; default `small`)
  that every family maps to its own sizes, replacing per-family scale
  properties.

* `perf.Verifier` (#3277): an optional `Verify(ctx, rc, w, res) (digest,
  error)` runs after Do's end readings and before `Teardown`, outside every
  measured region; its digest replaces `Result.Digest`.
* `perf.WorkerSetup` (#3277): an optional `SetupWorker(ctx, rc, w)` replaces
  `Setup` and receives the `Worker` of the execution it prepares, so inputs
  partitioned by worker are drawn outside the timed region. It is an optional
  interface rather than a new `Setup` signature so that task types written
  against `Setup` keep working unchanged.
* `TaskType.Fixture` (#3278): marks a task whose `Do` builds a fixture or a
  long-lived state. The engine copies it to `Record.Fixture`; report views show
  a `fixture` column ("yes"), `records.jsonl` carries `"fixture": true`, the
  benchstat name carries `/fixture=yes`, and `gograph-bench list` shows the
  unit as "(fixture build)", so a build rate is never read as throughput.

## 11. Variable-work records

A background item, a timed sequence, everything beneath them, and every
sequence whose outcome sums them do work that depends on scheduling and the
clock. `Bind` marks them and the engine sets `Record.Variable`
(`"variable": true` in `records.jsonl`). `sample` and `compare` report these
records and exclude them from the identical-work check, as Lucene reports its
checkpoint counts without asserting them.

## 12. Metric lines

`report.AddMetric` adds a named result value that is not a timing to the run.
It goes to `records.jsonl` as a `metric` line and to `bench.txt` as a Go
benchmark line named `BenchmarkPerf/<script>/metric/<name>/round=<r>`, so
`benchstat` compares quality values across processes like timings. Metrics
survive `ClearStats`; a second metric with the name and round of an existing
one is refused.

## 13. Multi-process commands

* `sample` runs K `run` children of one binary strictly one after another,
  checks identical work, and writes `samples.txt`, `summary.txt` (benchstat),
  `warmup.tsv` and `processes.tsv` (#3241). A key with several records in one
  process is pooled from the raw records: summed counts, elapsed times and
  allocations, the rate over the exact union of the records' measured work,
  merged latency sample sets (#3274, #3284).
* `compare` runs K processes per side in ABBA order, for two binaries, or one
  binary given as both sides with `-base-set` and `-cand-set` variants, and
  exits 3 when the sides did different work (#3258). It, and `micro` with
  two trees, refuse fewer than 4 processes per side, the minimum at which
  benchstat's Mann-Whitney test can reach p < 0.05 (#3275).
* `micro` runs the `go test` benchmarks of chosen packages as separate
  processes, for one source tree or two (#3259).
* `publish` turns a `sample` directory of
  `bench/perf/scripts/mixed/loadtest.bench` into the release load-test section
  of `docs/benchmarks/<version>.md`: throughput and exact latency quantiles at
  1, 8, 64, 256 and 1024 goroutines, medians and confidence intervals from
  benchstat (#3261). Level B/op and allocs/op are published only when every
  process measured the level's allocation exactly.
* Run header (#3275): commit and dirty state from the VCS build settings, or
  from read-only `git` under `go run` (`commit_source`; `dirty` is `null`
  when unknown); effective GOGC (`debug.SetGCPercent` round trip) and load
  average at the start and at the close; the measured clock resolution and
  the latency error bound.

## 14. Durability with external commits

`StoreOpen` verifies every run that opens a durable store: it reopens the
store and fails the run unless every acknowledged commit is recovered, no
unacknowledged one is, and the logical fingerprint is unchanged. Code outside
the durability family that commits through the same store registers its own
ledger with `StoreDB.AddExternal` (`durability.External`: `Nodes`, `Edges`,
`Verify`); `Verify` adds those counts to the expected ones and calls each
ledger's `Verify` on the reopened graph. The mixed load test registers its
Cypher writes this way (#3256).

## 15. Result quality and Graphalytics checks

The `quality` family (#3257, #3263) measures result quality apart from speed:
modularity and NMI of Leiden and label propagation against planted partitions,
PageRank L1 and maximum error against a float64 power iteration, and the
planner's per-operator q-error. Label propagation runs with the run's seed
(#3262). `GraphalyticsCheck` compares GoGraph's kernels with the LDBC
Graphalytics reference outputs under the specification's validation rules
(exact, equivalence or epsilon match); a mismatch fails the run. The large
dataset checks run in the soak layer.
