# Portal BASE benchmark — results and profiling report (2012–2014)

Results of the Portal BASE question benchmark (rmp #3300, sprint 380) on the
2012–2014 reference subset. The questions are defined in
`docs/benchmarks/portalbase-questions.md`; the dataset and graph model in
`docs/benchmarks/portalbase-dataset.md`.

**Current state (`0e594bfd`, measured 2026-12-11; § 10).** Against the
`3c062ad` baseline, after four improvement rounds:

* single-worker latency sum of the 100 questions 98.64 → **33.34 s** (−66 %);
  CPU 117.68 → 34.06 s; allocation 54.51 → 9.36 GiB; no GC cycle at one worker;
* 8-worker throughput of the 67 interactive questions: geomean **2.109×**
  `3c062ad`, 1.724× `d3def4fe`;
* GC scan work after open 782.9 → 387.7 MiB; live heap after open 1,355 →
  1,010 MiB;
* every question returns the same result digest at `49c4edf9`, `9a88ccf6`,
  `a894ec5d` and `0e594bfd`.

Of the baseline problems P1–P10 (§ 5), P1–P5 and P8–P10 are fixed, and P6 and
P7 are reduced (§ 10.7). P5, P9 and P10 were fixed after `0e594bfd`.

**Correction, 2026-12-22 (rmp #3891).** The runs reported here contain a defect
that makes Q005 return a wrong answer. The question counts six roles of an entity
with six pattern comprehensions, and roles that the entity has were counted as 0.
Commit `759aaa28` corrected it: on the synthetic sample the counts are right for
80 of 80 entities, and were right for 2 of 80 before. The equal digests above do
not show the error, because every commit they compare has it. The figures of Q005
(§§ 3.2, 3.3 and 10.2) and its share of the totals and means are left as measured;
do not compare them with a run at `759aaa28` or later.

§§ 1–9 are the baseline at `3c062ad`, with corrections where later data
supersedes them; § 10 holds the improvement rounds and the final results.

This report states measured data only. An estimate is labelled **estimate**;
an attribution is labelled **established** (proved by a differential
experiment or by direct profile attribution) or **hypothesised**.

## 1. Scope and environment

| Item | Value |
|---|---|
| Host | Apple M4, 10 cores (4 performance + 6 efficiency), 32 GB RAM, macOS (Darwin 27.2.0) |
| Go | go1.27.4 darwin/arm64, `GOMAXPROCS=10`, `GOGC=100`, no `GOMEMLIMIT` |
| Dataset | Portal BASE contracts of 2012, 2013 and 2014: **1,626,353 nodes, 4,327,581 relationships**; store 532 MB on disk |
| Store medium | APFS clone of a pristine bulk-built store on `/Volumes/DataAUX` (external SSD) |
| Profiled commit | `3c062ad` (branch `feature/380-benchmark-with-portal-base`) |
| Earlier runs quoted | triage at `f70324e`; `questions.bench` run 2 at `f36e37b`; sweeps at `3c062ad` |
| Host load | load average 2–6 from other processes before the runs; up to 10.4 during the 8-worker runs (their own load) |

## 2. Method

* **Workload.** The 100 catalogue questions, executed through the benchmark
  task family's own code (`newQuestionState`, `drawer`, `questionState.execute`
  in `bench/perf/tasks/portalbase/questions.go`), so the measured work is the
  work `gograph-bench` measures. Parameters are feed item 0 at one worker, and
  feed items `Iter·8 + Index` at eight workers, as the sweep scripts draw them.
* **Benchmark scripts.** Lucene-style `.bench` scripts under
  `bench/perf/scripts/portalbase/`: `questions.bench` (each question once),
  `questions-sweep-interactive.bench` (67 interactive reads and algorithms,
  writes serial after each level) and `questions-sweep-analytical.bench` (29
  analytical reads). The class split is the run-2 single-worker latency: 1 s or
  more is analytical.
* **Single-run policy.** Each measurement was taken once. No measurement was
  repeated for statistics; the differential experiments in § 6 are separate
  measurements, each run once (A/B pairs interleaved).
* **Concurrency cap of 8 workers.** At 256 workers the sweep reached a 65 GB
  process footprint (61 GB compressed) and 8.8 GB of macOS swap, and the CPU
  measured compression, not the engine (rmp #3300 FINDING 3581). The cap keeps
  every run inside physical memory. macOS swap was 1,913.88 MB used before and
  1,905.88–1,913.88 MB after every run of this report: it did not grow.
* **Real-data lock.** Every real-data run held
  `/Volumes/DataAUX/bench/portalbase/realdata.lock` (`lockf`).
* **Profiling harness.** An overlay test file, not a repository file:
  `/Volumes/DataAUX/bench/portalbase/q-3300/prof/harness/zz_prof_test.go`.
  * **N = 1:** every question once, in catalogue order (writes Q097–Q100
    serial, Q100 restores the graph), first execution of each statement (plan
    compilation included, as in `questions.bench`). Per question: latency;
    process CPU (`getrusage`); allocated bytes and objects
    (`/gc/heap/allocs:*`); GC cycles; GC CPU share (`/cpu/classes/gc/total`
    over busy CPU); peak heap objects above the idle base, sampled every 2 ms;
    one CPU profile; `allocs` profiles before and after the execution,
    diffed. Two `runtime.GC()` calls precede each question.
  * **N = 8:** each interactive read and algorithm question (67) run by 8
    goroutines for 4 s after one warm-up execution. Throughput; cores
    (`getrusage` CPU ÷ wall); GC share; allocation per execution; peak heap
    objects and peak live heap above base, divided by 8; runtime mutex wait
    (`/sync/mutex/wait/total`); CPU, mutex (fraction 1), block (10 µs) and
    mid-run heap profiles.
  * Attribution: `go tool pprof -top`, `-peek` and `-diff_base`.
* **CPU-profile bias on macOS (established).** The CPU profiles attribute
  15–72 % of samples to `runtime.madvise` (reached from
  `runtime.(*mheap).allocSpan` → `sysUsed`), and the 8-worker profiles 594 s of
  2,026 s. `getrusage` contradicts this: system CPU was 0.4–1.7 % of process
  CPU for Q010, Q035 and Q038 at 8 workers and for Q019, Q060 and Q077 at 1
  worker, with and without the profiler (experiment E-sys, § 6), and 62 s of
  2,575 s for the whole 8-worker run. Every CPU share in this report is
  therefore computed over the samples **outside** `runtime.madvise` (pprof
  `-ignore=runtime.madvise`). Samples in other syscalls (`osyield`,
  `semasleep`) may carry the same bias; their magnitude is not used.
  **Correction (round 0, `d3def4fe`, experiment E-skid):** macOS `sample`
  showed that pprof also skids into allocation frames, by up to about 8× after
  a GC. The CPU shares in § 5 that fall in allocation frames are inflated by an
  unknown factor; § 10 excludes allocation frames from CPU shares.
* **Cross-checks.** N = 1 latencies against run 2 of `questions.bench`
  (column in § 3.2); N = 8 throughput against the interactive sweep's 8-worker
  level for the 47 questions whose mean latency is at least 20 ms: ratio
  0.69–1.78, median 0.99.

## 3. Results

### 3.1 Ingest, open and schema

| Phase | Triage (`f70324e`) | Run 2 (`f36e37b`) | Sweeps (`3c062ad`) | This report (`3c062ad`) |
|---|---|---|---|---|
| Bulk ingest + publish | 20.9 s | 23.0 s | — (pristine reused) | — (pristine reused) |
| Open | 10.2 s | 10.4 s | 10.1 s | 10.2 s |
| Schema (49 statements) | 14.5 s | 16.4 s | 14.4 s | 14.6 s |
| Question state (pools, projections) | 2.5 s | 3.0 s | 2.2 s | 2.5 s |
| Peak RSS | 3.67 GB (build), 8.29 GB (questions) | 6.0 GB | 20.3 GB (analytical sweep) | 6.12 GB (N = 1), 9.43 GB (N = 8) |

Live heap after open, schema and question state: **1,946 MiB** (heap
objects), the base above which every per-query heap figure is reported.

### 3.2 Single-worker latency, all 100 questions

Columns: **lat** = this report (first execution, `3c062ad`); **run 2** =
`questions.bench` run 2 (`f36e37b`, load 5.3–8.9); **CPU** = process CPU during
the execution; **cores** = CPU ÷ lat; **alloc** = heap allocated by the
execution; **GC share** = GC CPU ÷ busy CPU, shown only when a GC cycle ran;
**peak heap** = peak heap objects above the 1,946 MiB base. Without a GC cycle,
peak heap equals the allocated volume (garbage is not reclaimed), so it is an
upper bound on retention, not retention.

Sum of latencies: **98.6 s** (run 2: 133.1 s). All 100 questions returned
`ok`; Q100's restoration check passed.

| ID | kind | class | lat | run 2 | rows | CPU ms | cores | alloc MiB | allocs (M) | GC cycles | GC share | peak heap MiB |
|---|---|---|---|---|---|---|---|---|---|---|---|---|
| Q001 | read | interactive | 17.9 ms | 16.8 ms | 1 | 147 | 8.2 | 10.7 | 0.26 | 0 | no GC | 10 |
| Q002 | read | interactive | 3.6 ms | 1.5 ms | 1 | 5 | 1.3 | 3.0 | 0.01 | 0 | no GC | 2 |
| Q003 | read | interactive | 15.7 ms | 13.9 ms | 1 | 129 | 8.2 | 8.1 | 0.12 | 0 | no GC | 7 |
| Q004 | read | interactive | 13.9 ms | 13.1 ms | 1 | 117 | 8.4 | 9.5 | 0.23 | 0 | no GC | 10 |
| Q005 | read | interactive | 3.1 ms | 1.4 ms | 1 | 4 | 1.3 | 3.1 | 0.02 | 0 | no GC | 2 |
| Q006 | read | interactive | 1.4 ms | 0.4 ms | 38 | 2 | 1.6 | 2.2 | 0.00 | 0 | no GC | 2 |
| Q007 | read | interactive | 1.1 ms | 0.3 ms | 1 | 2 | 1.9 | 2.1 | 0.00 | 0 | no GC | 1 |
| Q008 | read | interactive | 0.6 ms | 0.2 ms | 1 | 1 | 2.0 | 2.0 | 0.00 | 0 | no GC | 1 |
| Q009 | read | interactive | 0.9 ms | 0.3 ms | 1 | 2 | 2.0 | 1.9 | 0.00 | 0 | no GC | 1 |
| Q010 | read | interactive | 2.3 ms | 1.8 ms | 1 | 3 | 1.4 | 2.1 | 0.01 | 0 | no GC | 1 |
| Q011 | read | interactive | 2.7 ms | 1.1 ms | 12 | 4 | 1.4 | 2.4 | 0.01 | 0 | no GC | 2 |
| Q012 | read | interactive | 466.1 ms | 466.5 ms | 50 | 467 | 1.0 | 85.8 | 4.56 | 0 | no GC | 85 |
| Q013 | read | interactive | 127.2 ms | 129.1 ms | 1 | 129 | 1.0 | 7.5 | 0.27 | 0 | no GC | 8 |
| Q014 | read | interactive | 314.0 ms | 338.1 ms | 1 | 448 | 1.4 | 54.0 | 2.50 | 0 | no GC | 53 |
| Q015 | read | interactive | 2.4 ms | 1.3 ms | 50 | 3 | 1.4 | 2.5 | 0.01 | 0 | no GC | 2 |
| Q016 | read | interactive | 343.4 ms | 349.7 ms | 0 | 346 | 1.0 | 99.5 | 4.91 | 0 | no GC | 99 |
| Q017 | read | analytical | 3.15 s | 3.14 s | 23 | 4670 | 1.5 | 3261.8 | 48.15 | 1 | 42 % | 1811 |
| Q018 | read | interactive | 4.0 ms | 1.9 ms | 3 | 5 | 1.3 | 2.6 | 0.01 | 0 | no GC | 3 |
| Q019 | read | analytical | 1.46 s | 1.41 s | 309 | 1468 | 1.0 | 983.2 | 13.02 | 0 | no GC | 982 |
| Q020 | read | interactive | 162.1 ms | 157.9 ms | 24 | 164 | 1.0 | 13.9 | 0.76 | 0 | no GC | 13 |
| Q021 | read | analytical | 1.20 s | 1.21 s | 4035 | 1205 | 1.0 | 1022.5 | 13.68 | 0 | no GC | 1022 |
| Q022 | read | interactive | 1.6 ms | 0.9 ms | 5 | 2 | 1.6 | 2.1 | 0.01 | 0 | no GC | 1 |
| Q023 | read | interactive | 300.4 ms | 282.9 ms | 3 | 303 | 1.0 | 72.5 | 2.86 | 0 | no GC | 72 |
| Q024 | read | interactive | 302.4 ms | 294.0 ms | 19 | 305 | 1.0 | 51.4 | 2.61 | 0 | no GC | 51 |
| Q025 | read | analytical | 1.71 s | 1.74 s | 20 | 1720 | 1.0 | 658.5 | 24.56 | 0 | no GC | 658 |
| Q026 | read | interactive | 32.3 ms | 29.6 ms | 20 | 290 | 9.0 | 41.8 | 0.88 | 0 | no GC | 41 |
| Q027 | read | interactive | 103.9 ms | 104.9 ms | 1 | 106 | 1.0 | 2.3 | 0.00 | 0 | no GC | 2 |
| Q028 | read | interactive | 270.5 ms | 247.3 ms | 36 | 273 | 1.0 | 82.2 | 2.76 | 0 | no GC | 81 |
| Q029 | read | interactive | 404.5 ms | 419.2 ms | 39 | 407 | 1.0 | 76.2 | 3.48 | 0 | no GC | 75 |
| Q030 | read | interactive | 136.9 ms | 203.6 ms | 20 | 139 | 1.0 | 35.6 | 0.02 | 0 | no GC | 35 |
| Q031 | read | interactive | 158.6 ms | 164.4 ms | 1 | 161 | 1.0 | 50.9 | 0.20 | 0 | no GC | 51 |
| Q032 | read | analytical | 3.16 s | 2.98 s | 23 | 4543 | 1.4 | 3226.7 | 44.33 | 1 | 43 % | 1762 |
| Q033 | read | analytical | 3.68 s | 3.65 s | 50 | 5836 | 1.6 | 5187.0 | 112.10 | 2 | 43 % | 1860 |
| Q034 | read | interactive | 22.8 ms | 52.6 ms | 0 | 26 | 1.1 | 4.0 | 0.01 | 0 | no GC | 4 |
| Q035 | read | interactive | 97.7 ms | 111.9 ms | 0 | 99 | 1.0 | 11.7 | 0.36 | 0 | no GC | 11 |
| Q036 | read | interactive | 108.3 ms | 133.2 ms | 0 | 110 | 1.0 | 9.8 | 0.39 | 0 | no GC | 9 |
| Q037 | read | interactive | 380.5 ms | 396.9 ms | 7 | 383 | 1.0 | 62.0 | 2.76 | 0 | no GC | 61 |
| Q038 | read | interactive | 322.2 ms | 321.9 ms | 48 | 325 | 1.0 | 198.7 | 2.42 | 0 | no GC | 198 |
| Q039 | read | interactive | 715.4 ms | 747.0 ms | 100 | 720 | 1.0 | 570.6 | 8.47 | 0 | no GC | 571 |
| Q040 | read | interactive | 58.3 ms | 50.5 ms | 50 | 60 | 1.0 | 35.4 | 0.47 | 0 | no GC | 35 |
| Q041 | read | interactive | 341.4 ms | 366.0 ms | 3 | 344 | 1.0 | 52.1 | 1.70 | 0 | no GC | 51 |
| Q042 | read | interactive | 223.7 ms | 218.7 ms | 3 | 226 | 1.0 | 34.7 | 1.51 | 0 | no GC | 35 |
| Q043 | read | interactive | 49.7 ms | 41.7 ms | 3 | 51 | 1.0 | 14.5 | 0.29 | 0 | no GC | 14 |
| Q044 | read | analytical | 1.97 s | 1.91 s | 50 | 3083 | 1.6 | 1971.5 | 32.57 | 1 | 36 % | 1716 |
| Q045 | read | interactive | 573.9 ms | 567.0 ms | 50 | 579 | 1.0 | 435.2 | 8.78 | 0 | no GC | 434 |
| Q046 | read | interactive | 479.2 ms | 515.3 ms | 50 | 483 | 1.0 | 83.0 | 4.23 | 0 | no GC | 82 |
| Q047 | read | analytical | 1.30 s | 1.42 s | 100 | 1304 | 1.0 | 832.8 | 24.04 | 0 | no GC | 832 |
| Q048 | read | analytical | 1.01 s | 1.01 s | 50 | 1018 | 1.0 | 729.8 | 11.24 | 0 | no GC | 729 |
| Q049 | read | interactive | 64.2 ms | 51.8 ms | 50 | 66 | 1.0 | 45.4 | 0.71 | 0 | no GC | 45 |
| Q050 | read | interactive | 223.1 ms | 302.6 ms | 200 | 225 | 1.0 | 11.8 | 0.43 | 0 | no GC | 11 |
| Q051 | read | interactive | 222.0 ms | 292.7 ms | 200 | 224 | 1.0 | 9.9 | 0.40 | 0 | no GC | 10 |
| Q052 | read | analytical | 2.25 s | 2.62 s | 100 | 2213 | 1.0 | 1516.7 | 30.68 | 0 | no GC | 1516 |
| Q053 | read | analytical | 2.16 s | 2.48 s | 17 | 2175 | 1.0 | 936.3 | 31.27 | 0 | no GC | 935 |
| Q054 | read | interactive | 320.7 ms | 348.2 ms | 9 | 324 | 1.0 | 29.1 | 1.57 | 0 | no GC | 28 |
| Q055 | read | analytical | 3.41 s | 3.86 s | 100 | 4904 | 1.4 | 2135.1 | 39.27 | 1 | 35 % | 1701 |
| Q056 | read | interactive | 453.7 ms | 909.2 ms | 100 | 462 | 1.0 | 609.4 | 2.70 | 0 | no GC | 608 |
| Q057 | read | interactive | 396.1 ms | 725.4 ms | 50 | 399 | 1.0 | 61.2 | 3.38 | 0 | no GC | 60 |
| Q058 | read | interactive | 329.5 ms | 369.6 ms | 100 | 332 | 1.0 | 48.2 | 2.34 | 0 | no GC | 47 |
| Q059 | read | analytical | 2.65 s | 5.77 s | 100 | 2664 | 1.0 | 1366.2 | 29.48 | 0 | no GC | 1366 |
| Q060 | read | analytical | 1.93 s | 5.06 s | 200 | 1943 | 1.0 | 1675.0 | 35.59 | 0 | no GC | 1674 |
| Q061 | read | analytical | 530.8 ms | 1.35 s | 50 | 544 | 1.0 | 108.6 | 4.53 | 0 | no GC | 108 |
| Q062 | read | interactive | 306.4 ms | 532.4 ms | 83 | 309 | 1.0 | 84.5 | 2.16 | 0 | no GC | 84 |
| Q063 | read | analytical | 1.27 s | 2.36 s | 50 | 1281 | 1.0 | 975.5 | 16.08 | 0 | no GC | 975 |
| Q064 | read | interactive | 482.9 ms | 517.1 ms | 50 | 486 | 1.0 | 255.6 | 7.27 | 0 | no GC | 255 |
| Q065 | read | interactive | 29.7 ms | 59.6 ms | 52 | 31 | 1.0 | 6.9 | 0.15 | 0 | no GC | 7 |
| Q066 | read | interactive | 37.1 ms | 97.3 ms | 29 | 38 | 1.0 | 25.5 | 0.48 | 0 | no GC | 26 |
| Q067 | read | analytical | 1.41 s | 1.44 s | 100 | 1416 | 1.0 | 912.9 | 20.36 | 0 | no GC | 912 |
| Q068 | read | interactive | 822.6 ms | 871.4 ms | 100 | 828 | 1.0 | 603.6 | 9.19 | 0 | no GC | 603 |
| Q069 | read | analytical | 870.2 ms | 1.07 s | 100 | 876 | 1.0 | 680.4 | 20.47 | 0 | no GC | 680 |
| Q070 | read | interactive | 25.6 ms | 53.1 ms | 0 | 27 | 1.1 | 4.3 | 0.01 | 0 | no GC | 4 |
| Q071 | read | analytical | 1.31 s | 1.48 s | 100 | 1321 | 1.0 | 1053.2 | 21.08 | 0 | no GC | 1053 |
| Q072 | read | analytical | 1.48 s | 2.09 s | 100 | 1491 | 1.0 | 604.6 | 21.84 | 0 | no GC | 604 |
| Q073 | read | interactive | 420.4 ms | 866.0 ms | 200 | 424 | 1.0 | 299.7 | 7.63 | 0 | no GC | 299 |
| Q074 | read | analytical | 1.16 s | 2.75 s | 100 | 1163 | 1.0 | 820.3 | 15.57 | 0 | no GC | 819 |
| Q075 | read | analytical | 1.04 s | 2.59 s | 50 | 1051 | 1.0 | 907.8 | 24.80 | 0 | no GC | 907 |
| Q076 | read | analytical | 27.58 s | 37.10 s | 100 | 33088 | 1.2 | 9852.6 | 207.47 | 5 | 17 % | 1976 |
| Q077 | read | analytical | 7.51 s | 7.96 s | 200 | 8651 | 1.1 | 2408.5 | 2.96 | 1 | 15 % | 1883 |
| Q078 | read | analytical | 1.00 s | 1.70 s | 22 | 1015 | 1.0 | 70.9 | 2.78 | 0 | no GC | 70 |
| Q079 | read | analytical | 4.28 s | 9.70 s | 2 | 4298 | 1.0 | 399.7 | 11.09 | 0 | no GC | 399 |
| Q080 | read | interactive | 48.4 ms | 82.5 ms | 100 | 50 | 1.0 | 16.7 | 0.20 | 0 | no GC | 17 |
| Q081 | read | interactive | 123.1 ms | 220.5 ms | 27 | 125 | 1.0 | 16.0 | 0.48 | 0 | no GC | 15 |
| Q082 | read | interactive | 339.3 ms | 548.9 ms | 89 | 342 | 1.0 | 44.3 | 1.88 | 0 | no GC | 44 |
| Q083 | read | interactive | 178.5 ms | 262.5 ms | 200 | 181 | 1.0 | 23.6 | 0.84 | 0 | no GC | 24 |
| Q084 | read | analytical | 2.15 s | 3.31 s | 100 | 3440 | 1.6 | 1927.3 | 26.96 | 1 | 39 % | 1848 |
| Q085 | read | interactive | 575.4 ms | 704.1 ms | 1 | 586 | 1.0 | 723.3 | 16.79 | 0 | no GC | 722 |
| Q086 | read | analytical | 1.50 s | 2.05 s | 0 | 2583 | 1.7 | 2308.7 | 59.30 | 1 | 43 % | 1880 |
| Q087 | read | analytical | 1.71 s | 2.32 s | 3 | 2867 | 1.7 | 1978.6 | 41.34 | 1 | 39 % | 1747 |
| Q088 | read | interactive | 2.0 ms | 5.4 ms | 0 | 3 | 1.6 | 2.5 | 0.02 | 0 | no GC | 2 |
| Q089 | read | interactive | 157.9 ms | 192.1 ms | 20 | 160 | 1.0 | 52.5 | 1.36 | 0 | no GC | 52 |
| Q090 | algo | interactive | 2.5 ms | 4.3 ms | 21 | 4 | 1.4 | 4.5 | 0.00 | 0 | no GC | 4 |
| Q091 | algo | interactive | 67.5 ms | 76.7 ms | 20 | 69 | 1.0 | 16.0 | 0.00 | 0 | no GC | 16 |
| Q092 | algo | interactive | 23.0 ms | 24.5 ms | 20 | 24 | 1.1 | 4.4 | 0.00 | 0 | no GC | 4 |
| Q093 | algo | interactive | 2.2 ms | 2.3 ms | 50 | 6 | 2.7 | 6.1 | 0.00 | 0 | no GC | 5 |
| Q094 | algo | interactive | 8.1 ms | 7.5 ms | 20 | 9 | 1.1 | 4.7 | 0.00 | 0 | no GC | 5 |
| Q095 | algo | interactive | 34.5 ms | 39.5 ms | 50 | 308 | 8.9 | 7.0 | 0.00 | 0 | no GC | 7 |
| Q096 | algo | interactive | 0.7 ms | 0.7 ms | 1 | 1 | 2.0 | 2.4 | 0.00 | 0 | no GC | 2 |
| Q097 | write | write | 125.3 ms | 144.7 ms | 0 | 104 | 0.8 | 20.6 | 0.26 | 0 | no GC | 21 |
| Q098 | write | write | 23.6 ms | 19.6 ms | 0 | 4 | 0.2 | 2.4 | 0.01 | 0 | no GC | 2 |
| Q099 | write | write | 158.7 ms | 172.9 ms | 0 | 138 | 0.9 | 13.5 | 0.48 | 0 | no GC | 13 |
| Q100 | write | write | 215.8 ms | 247.2 ms | 1 | 196 | 0.9 | 10.9 | 0.27 | 0 | no GC | 10 |

Notes:

* With a 1,946 MiB live base heap and `GOGC=100`, a GC cycle starts only when
  a query allocates about 1.9 GiB. The ten questions that crossed it spent
  **15–43 % of their CPU in GC** (35–43 % for all but Q076 and Q077), and
  every cycle cost **1.0–1.5 s of CPU**
  (Q033: 2,022 ms over 2 cycles; Q076: 5,059 ms over 5; Q017: 1,478 ms over 1).
* Q076 alone is 28 % of the 98.6 s total.

### 3.3 Interactive class at 8 workers (steady state)

Columns: **thr** = this report's executions per second (8 goroutines, 4 s,
warm); **sweep L1 / L8** = interactive sweep, 1 and 8 workers (one execution
per worker per level, so L8 includes 8 concurrent first executions);
**lat** = mean execution latency at 8 workers; **cores** = process CPU ÷ wall;
**GC** = GC share of busy CPU; **alloc** = MiB allocated per execution;
**peak heap / in flight** = peak heap objects above base ÷ 8 (inflated for
high-rate questions by objects allocated during marking); **peak live / in
flight** = peak marked live heap above base ÷ 8; **mutex** = runtime mutex
wait over the 32 goroutine-seconds.

| ID | thr /s | sweep L1 /s | sweep L8 /s | lat ms | cores | GC | alloc MiB | peak heap / in flight MiB | peak live / in flight MiB | mutex s |
|---|---|---|---|---|---|---|---|---|---|---|
| Q001 | 71808.8 | 61.0 | 274.0 | 0.11 | 8.4 | 8 % | 0.02 | 334 | 56 | 0.08 |
| Q002 | 66762.5 | 717.0 | 22266.0 | 0.12 | 9.0 | 17 % | 0.07 | 418 | 96 | 0.31 |
| Q003 | 76755.8 | 70.0 | 147.0 | 0.10 | 8.3 | 7 % | 0.02 | 280 | 46 | 0.07 |
| Q004 | 75585.2 | 74.0 | 233.0 | 0.11 | 8.3 | 7 % | 0.02 | 271 | 42 | 0.07 |
| Q005 | 12165.0 | 665.0 | 672.0 | 0.66 | 8.8 | 15 % | 0.29 | 373 | 78 | 0.20 |
| Q006 | 184804.9 | 2533.0 | 59241.0 | 0.04 | 9.0 | 16 % | 0.02 | 420 | 100 | 0.36 |
| Q007 | 187784.2 | 2890.0 | 59738.0 | 0.04 | 9.0 | 16 % | 0.02 | 411 | 98 | 0.50 |
| Q008 | 199973.5 | 5422.0 | 57450.0 | 0.04 | 9.0 | 19 % | 0.02 | 424 | 100 | 0.67 |
| Q009 | 43953.4 | 2366.0 | 13244.0 | 0.18 | 8.3 | 6 % | 0.02 | 223 | 23 | 0.02 |
| Q010 | 13803.0 | 588.0 | 3232.0 | 0.58 | 8.1 | 4 % | 0.04 | 179 | 14 | 0.01 |
| Q011 | 11044.9 | 837.0 | 7522.0 | 0.72 | 8.3 | 7 % | 0.10 | 238 | 28 | 0.05 |
| Q012 | 10.4 | 2.0 | 9.0 | 741.10 | 7.9 | 5 % | 83.35 | 268 | 22 | 0.04 |
| Q013 | 40.1 | 8.0 | 40.0 | 196.65 | 7.9 | 0 % | 7.01 | 146 | 0 | 0.00 |
| Q014 | 13.0 | 3.0 | 15.0 | 583.72 | 7.7 | 4 % | 48.25 | 227 | 22 | 0.02 |
| Q015 | 2424.4 | 781.0 | 2694.0 | 3.29 | 8.8 | 15 % | 1.33 | 358 | 75 | 0.21 |
| Q016 | 15.8 | 3.0 | 17.0 | 489.71 | 8.1 | 9 % | 91.96 | 260 | 37 | 0.09 |
| Q018 | 7442.4 | 516.0 | 7076.0 | 1.07 | 8.3 | 7 % | 0.13 | 234 | 27 | 0.06 |
| Q020 | 29.6 | 6.0 | 31.0 | 267.45 | 7.9 | 0 % | 11.97 | 185 | 0 | 0.00 |
| Q022 | 5953.9 | 1145.0 | 3395.0 | 1.34 | 8.1 | 6 % | 0.15 | 236 | 21 | 0.03 |
| Q023 | 18.7 | 3.0 | 15.0 | 416.97 | 8.0 | 7 % | 70.62 | 288 | 30 | 0.09 |
| Q024 | 16.1 | 3.0 | 17.0 | 485.19 | 7.9 | 6 % | 49.53 | 230 | 22 | 0.03 |
| Q026 | 32.0 | 35.0 | 36.0 | 246.00 | 8.1 | 6 % | 35.51 | 284 | 31 | 0.06 |
| Q027 | 62.3 | 9.0 | 61.0 | 127.27 | 7.9 | 0 % | 0.09 | 3 | 0 | 0.00 |
| Q028 | 20.7 | 4.0 | 25.0 | 380.61 | 8.3 | 9 % | 80.33 | 294 | 38 | 0.10 |
| Q029 | 10.8 | 2.0 | 10.0 | 726.23 | 8.1 | 5 % | 74.58 | 251 | 23 | 0.02 |
| Q030 | 28.6 | 7.0 | 30.0 | 273.48 | 8.1 | 7 % | 39.32 | 360 | 64 | 0.01 |
| Q031 | 27.4 | 6.0 | 30.0 | 285.43 | 8.2 | 9 % | 55.24 | 344 | 82 | 0.01 |
| Q034 | 293.9 | 50.0 | 263.0 | 27.17 | 8.1 | 4 % | 1.93 | 174 | 14 | 0.00 |
| Q035 | 62.7 | 12.0 | 69.0 | 126.83 | 8.1 | 4 % | 7.15 | 175 | 10 | 0.01 |
| Q036 | 52.5 | 10.0 | 56.0 | 150.89 | 8.1 | 4 % | 7.56 | 177 | 12 | 0.01 |
| Q037 | 12.8 | 2.0 | 14.0 | 613.16 | 8.0 | 6 % | 60.15 | 230 | 20 | 0.02 |
| Q038 | 14.8 | 3.0 | 14.0 | 532.28 | 8.6 | 15 % | 196.93 | 454 | 144 | 0.15 |
| Q039 | 6.0 | 1.0 | 5.0 | 1278.19 | 8.8 | 17 % | 569.10 | 694 | 241 | 0.17 |
| Q040 | 94.4 | 21.0 | 117.0 | 84.07 | 8.8 | 15 % | 33.62 | 374 | 88 | 0.22 |
| Q041 | 14.9 | 3.0 | 17.0 | 519.01 | 8.1 | 5 % | 49.63 | 221 | 20 | 0.03 |
| Q042 | 24.3 | 4.0 | 27.0 | 322.67 | 8.1 | 5 % | 32.57 | 226 | 20 | 0.03 |
| Q043 | 121.0 | 26.0 | 141.0 | 65.94 | 8.4 | 8 % | 12.64 | 284 | 37 | 0.08 |
| Q045 | 7.2 | 2.0 | 7.0 | 1095.29 | 8.5 | 14 % | 432.80 | 382 | 89 | 0.23 |
| Q046 | 10.5 | 2.0 | 9.0 | 750.13 | 8.1 | 6 % | 80.70 | 216 | 20 | 0.04 |
| Q049 | 82.3 | 21.0 | 119.0 | 96.56 | 8.8 | 15 % | 43.37 | 393 | 87 | 0.26 |
| Q050 | 18.2 | 5.0 | 18.0 | 432.24 | 7.8 | 0 % | 8.23 | 80 | 0 | 0.00 |
| Q051 | 18.0 | 5.0 | 19.0 | 433.17 | 7.8 | 0 % | 8.12 | 78 | 0 | 0.00 |
| Q054 | 16.9 | 3.0 | 18.0 | 462.25 | 8.0 | 4 % | 26.99 | 177 | 12 | 0.01 |
| Q056 | 9.0 | 2.0 | 8.0 | 876.75 | 8.7 | 21 % | 607.69 | 752 | 262 | 0.13 |
| Q057 | 12.2 | 2.0 | 13.0 | 642.74 | 8.1 | 5 % | 58.53 | 215 | 20 | 0.04 |
| Q058 | 16.5 | 3.0 | 17.0 | 479.80 | 8.2 | 6 % | 46.00 | 227 | 26 | 0.02 |
| Q062 | 16.9 | 3.0 | 20.0 | 454.18 | 8.1 | 8 % | 81.73 | 307 | 39 | 0.11 |
| Q064 | 9.1 | 2.0 | 9.0 | 804.35 | 8.1 | 13 % | 254.05 | 352 | 68 | 0.12 |
| Q065 | 274.8 | 48.0 | 269.0 | 29.02 | 8.4 | 8 % | 4.78 | 267 | 33 | 0.07 |
| Q066 | 559.1 | 39.0 | 162.0 | 14.23 | 8.9 | 16 % | 6.73 | 391 | 92 | 0.23 |
| Q068 | 5.2 | 1.0 | 5.0 | 1370.27 | 8.0 | 17 % | 601.88 | 686 | 242 | 0.16 |
| Q070 | 294.3 | 43.0 | 228.0 | 27.15 | 8.2 | 5 % | 2.00 | 175 | 16 | 0.01 |
| Q073 | 10.9 | 2.0 | 15.0 | 718.29 | 8.6 | 15 % | 298.09 | 686 | 255 | 0.23 |
| Q080 | 137.3 | 26.0 | 77.0 | 58.09 | 8.6 | 11 % | 14.62 | 289 | 48 | 0.10 |
| Q081 | 47.8 | 9.0 | 35.0 | 165.52 | 8.1 | 5 % | 13.99 | 182 | 20 | 0.01 |
| Q082 | 16.9 | 3.0 | 17.0 | 462.21 | 8.0 | 5 % | 42.05 | 209 | 22 | 0.03 |
| Q083 | 34.3 | 6.0 | 40.0 | 229.09 | 8.0 | 5 % | 21.20 | 209 | 19 | 0.03 |
| Q085 | 4.7 | 1.0 | 3.0 | 1352.01 | 7.5 | 21 % | 1000.76 | 525 | 150 | 0.85 |
| Q088 | 4130.9 | 689.0 | 3731.0 | 1.94 | 8.6 | 11 % | 0.56 | 309 | 48 | 0.21 |
| Q089 | 13.3 | 7.0 | 12.0 | 571.07 | 8.5 | 15 % | 231.19 | 374 | 84 | 0.16 |
| Q090 | 2190.9 | 446.0 | 1482.0 | 3.65 | 8.8 | 23 % | 2.62 | 453 | 106 | 0.03 |
| Q091 | 88.0 | 16.0 | 83.0 | 90.39 | 8.2 | 7 % | 11.66 | 272 | 44 | 0.00 |
| Q092 | 256.9 | 43.0 | 239.0 | 31.05 | 8.0 | 6 % | 2.57 | 194 | 27 | 0.00 |
| Q093 | 1669.0 | 482.0 | 1365.0 | 4.79 | 9.6 | 18 % | 2.70 | 461 | 110 | 0.04 |
| Q094 | 796.1 | 128.0 | 609.0 | 10.04 | 8.6 | 11 % | 2.93 | 384 | 81 | 0.01 |
| Q095 | 32.0 | 30.0 | 31.0 | 247.12 | 9.8 | 0 % | 5.70 | 95 | 0 | 0.48 |
| Q096 | 11320.3 | 1388.0 | 7898.0 | 0.71 | 8.9 | 23 % | 0.53 | 451 | 104 | 0.08 |

Summary of the 8-worker run:

* **CPU-bound, not lock-bound.** Mean cores 8.3 of 8 workers; runtime mutex
  wait at most 0.85 s of 32 goroutine-seconds (2.7 %, Q085).
* **Speed-up over the single-worker latency** (thr × N = 1 latency): 3.9–6.5×
  for the questions from 100 ms to 1.5 s, with CPU per execution 1.2–2.1× the
  single-worker CPU (6 of the 10 cores are efficiency cores; GC and allocation
  grow with the worker count). Outliers: Q089 2.1× (CPU per execution 4.0×),
  Q085 2.7× (2.7×; 1,001 MiB allocated per execution), Q026 and Q095 1.0–1.1×
  (already parallel inside one execution, 9 cores at N = 1). Point lookups
  show 20–1,290× because the single-worker figure is a first execution
  (Q001/Q003/Q004: see problem 2).
* **GC share** 0–23 %, median 7 %: 13–21 % for every question that
  allocates more than 190 MiB per execution, 16–19 % for Q002 and Q006–Q008
  (67,000–200,000 executions/s), 7–8 % for Q001, Q003 and Q004.

### 3.4 Concurrency sweeps (`gograph-bench`, `3c062ad`)

Interactive sweep (`questions-sweep-interactive.bench`; one execution per
worker per question per level):

| Workers | Questions | Executions | Σ window | Throughput |
|---|---|---|---|---|
| 1 | 67 | 67 | 11.0 s | 6.07 q/s |
| 8 | 67 | 536 | 21.7 s | 24.72 q/s |
| 64 | 67 | 4,288 | 169.2 s | 25.35 q/s |
| 256 | 31 (stopped) | 7,936 | 181.0 s | **compromised**: 65 GB footprint, swap 8.8 GB |

Analytical sweep (`questions-sweep-analytical.bench`, `-set 'workers=sweep(w: 1, 8)'`):

| Workers | Executions | Σ window | Throughput | Note |
|---|---|---|---|---|
| 1 | 29 | 80.1 s | 0.36 q/s | |
| 8 | 232 | 162.4 s | 1.43 q/s (3.9×) | mean execution latency 1.9× the 1-worker latency; peak RSS 20.3 GB |
| (third round) | 29 | 80.3 s | 0.36 q/s | artefact of the script's 3-round header under a 2-level override |

The interactive throughput is flat from 8 to 64 workers: the cores are
saturated at 8 (§ 3.3).

## 4. Defects found and fixed during the sprint

| Task | Defect or improvement | Commit |
|---|---|---|
| #3309 | Pattern predicate inside a list comprehension or quantifier `WHERE` rejected in `RETURN`/`WITH` | `760ac8d` |
| #3310 | Typed pattern predicate with an unlabelled end always false on bulk-built graphs | `9a51411` |
| #3311 | Named variable-length path bound after `WITH` returned a corrupted path | `fbcc3b5` |
| #3312 | `RETURN … ORDER BY` ignored sort keys over unreturned variables inside comprehensions | `3cc5673` |
| #3313 | `WITH DISTINCT … ORDER BY` accepted removed variables and ignored the sort key | `f70324e` |
| #3314 | Aggregating projection ignored projected expressions nested inside a larger sort key | `f70324e` |
| #3315 | `shortestPath` with a path predicate enumerated every path and hit the expand cap | `384130a` |
| #3316 | Pattern predicate with an unbound incoming end scanned every node per row (Q077 timeout → 18.76 s) | `f36e37b` |
| #3317 | Variable-length expand copied an edge-indexed visited bitset per step (Q025/Q053/Q059/Q072: 8–10× less CPU) | `04f0525` |
| #3318 | Expand-into did not seek its bound target (Q069: 27.28 s → 1.08 s) | `f919086` |
| #3319 | Pattern-predicate filters loaded every property of every row node | `f919086` |
| #3320 | `shortestPath` to an unbound labelled end ran one search per candidate (Q087 operator 30.06 s → 0.54 s) | `72c3c06` |
| #3321 | Q055 and Q060 rewritten without hub self-joins (55.6 → 3.2 s, 69.6 → 2.2 s); Q076 kept | `8627cd2` |
| #3322 | `shortestPath` with the bound endpoint on the right ignored that endpoint | `2210db7` |
| #3323 | Undirected `allShortestPaths` cycles dropped valid paths on multigraphs | `2210db7` |
| #3324 | List comprehension over a null source returned `[]`; unmatched `OPTIONAL MATCH` named paths | `3c062ad` |

**#3325** — a list comprehension over a non-list source returned `[]`
instead of a type error. Open at `3c062ad`; fixed at `52d70099`
(compile-time `SyntaxError: InvalidArgumentType` when statically known,
runtime `TypeError: InvalidArgumentType` otherwise; user decision).

## 5. GoGraph problems and improvements, ranked

Ranked by impact — latency × number of questions, memory per query, and
scalability — with effort and risk as the tie-breaker. Gains are
**estimates** unless a measured A/B is quoted. The estimates are superseded by
the measured outcomes in § 10; the status of each problem at `0e594bfd` is in
§ 10.7.

### P1. Whole-node materialisation where identity or one property suffices

* **Root cause.** Node cells are turned into full `NodeValue`s, with every
  property copied into a map (`nodePropsToExprMap`, `cypher/api.go:16632`,
  through `upgradeNodeIDToValue`, `api.go:16871`), on four paths:
  * expression row contexts, eager fallback in `populateRowCtx`
    (`api.go:18268`): 31 % of the hydration CPU at N = 1, 25 % at N = 8;
  * projection of a bare node when lazy entities are off
    (`buildIRProjection`, `api.go:19670`): 31 % / 17 %;
  * aggregation grouping keys (`newAggregationNodeKeyEval`, `api.go:15182`):
    27 % / 34 %; the key node is retained in full by `EagerAggregation`
    for every group (FINDING 3582);
  * the partial-use fallback (`upgradeNodeIDToValuePartial`, `api.go:17582`):
    11 % / 24 %.
  The same `populateRowCtx` path also materialises the relationship list of an
  anonymous variable-length hop (`buildVLERelListFromRow`, `api.go:18278`) —
  see P8.
* **Evidence.**
  * **Allocation:** 31.0 GiB of the 54.5 GiB allocated by all 100 questions
    at N = 1 (57 %) is under `nodePropsToExprMap` (diffed `allocs` profiles).
    Per question (GiB under the function / GiB allocated): Q033 4.52 / 5.07;
    Q017 2.70 / 3.19; Q032 2.65 / 3.15; Q086 2.09 / 2.25; Q044 1.71 / 1.93;
    Q084 1.66 / 1.88; Q087 1.47 / 1.93; Q060 1.40 / 1.64; Q052 1.35 / 1.48;
    Q055 1.11 / 2.09.
  * **CPU:** `upgradeNodeIDToValue` holds 12.95 s of the profiled N = 1 CPU
    (17.5 % of the samples outside `madvise`) and 120 s of the N = 8 CPU
    (8.4 %). Per question (share of profiled CPU): Q060 88 %, Q021 82 %,
    Q019 82 %, Q063 81 %, Q068 79 %, Q064 72 %, Q075 68 %, Q071 64 %,
    Q038 64 %, Q048 63 %, Q039 60 %, Q056 59 %, Q074 55 %, Q045 55 %,
    Q059 52 %, Q052 48 %, Q047 42 %, Q033 42 %, Q017 40 %.
  * **GC:** the questions that crossed a GC cycle at N = 1 (Q017, Q032, Q033,
    Q044, Q055, Q084, Q086, Q087) are hydration-dominated and spent 35–43 %
    of their CPU in GC.
  * **Memory in flight:** Q038 retains 548.9 of 648.6 MB of its 8-worker
    in-flight heap under this path (84.6 %, FINDING 3582); at 8 workers the
    peak live heap per in-flight execution is 144 MiB (Q038), 241 MiB (Q039),
    242 MiB (Q068), 255 MiB (Q073), 262 MiB (Q056).
* **Attribution.** Established for allocation and CPU (direct profile
  attribution); the share of latency removable is hypothesised.
* **Affected questions.** At N = 1: Q017, Q019, Q021, Q032, Q033, Q039, Q044,
  Q045, Q047, Q048, Q052, Q055, Q059, Q060, Q063, Q064, Q067, Q068, Q069,
  Q071, Q074, Q075, Q084, Q085, Q086, Q087. At N = 8 additionally: Q005, Q015,
  Q038, Q040, Q049, Q056, Q066, Q080, Q089 (hydration ≥ 15 % of CPU).
* **Improvement.** Group and carry nodes by id; materialise labels and
  properties only when a consumer reads them (extend the id-only and lazy
  bindings of #3319 to the four paths above; for grouping keys, store the id in
  the group and build the `NodeValue` when the row is emitted).
* **Estimated gain.** Allocation −50 % over the catalogue (estimate: the
  57 % hydration share less the values still needed); latency −30 to −60 % on
  the 26 listed questions (estimate from their 40–88 % CPU share plus GC); peak
  in-flight memory −80 % for Q038 (estimate from FINDING 3582's 84.6 %).
* **Risk.** Values returned to the caller must still carry labels and
  properties; covered by the TCK and the portalbase goldens.
* **Validation.** Full TCK; `bench/perf/tasks/portalbase` golden tests; this
  report's N = 1 and N = 8 measurements before and after.

### P2. Unique and hash-index equality lookups run on the parallel scan tier

* **Root cause.** `tryBuildParallelScanProject` (`cypher/api.go:13527`) admits
  `Projection → Selection → NodeByLabelScan` and is tried before the serial
  build that turns the equality into `NodeByIndexSeek`. The parallel tier
  never consults the index.
* **Evidence (experiment E-seek, established).** Same store, same parameters,
  interleaved A/B, a second engine with `DisableParallelScan`:

  | Question | Plan with parallel tier | Plan without | Latency A → B | CPU A → B | Alloc A → B |
  |---|---|---|---|---|---|
  | Q001 (`contractId`, UNIQUE) | `ParallelScanProject`, dbhits 250,516 | `NodeByIndexSeek` | 16.9 / 15.7 ms → 42 / 42 µs | 144 / 137 ms → 43 / 43 µs | 6.0 MiB → 0.0 MiB |
  | Q003 (`nif`, hash) | `ParallelScanProject`, dbhits 227,201 | `NodeByIndexSeek` | 13.4 / 13.4 ms → 31 / 28 µs | 116 / 116 ms → 33 / 28 µs | 4.0 MiB → 0.0 MiB |
  | Q004 (`name`, hash) | `ParallelScanProject` | `NodeByIndexSeek` | 12.7 / 12.5 ms → 30 / 26 µs | 109 / 109 ms → 32 / 27 µs | 5.4 MiB → 0.0 MiB |

  At 8 workers the governor already serialises the plan: 71,809–76,756
  executions/s at 0.10–0.11 ms.
* **Affected questions.** Q001, Q003, Q004; any single-node equality lookup on
  an indexed property of a label above the parallel threshold.
* **Improvement.** Decline the parallel tier when the selection is answerable
  by an index seek (check the seek candidates before
  `tryBuildParallelScanProject`).
* **Gain.** Measured: ~400× latency, ~3,000× CPU, 4–6 MiB less allocation per
  lookup at one worker.
* **Risk / validation.** Low; plan-shape tests for the three forms, TCK.

### P3. Q076: constant sub-expressions and temporal values rebuilt on every row

* **Root cause.** The filter `other.signingDate >= firstSeen AND
  other.signingDate < firstSeen + duration({months: 12})` runs on 23,932,249
  rows. Per row it builds the map literal `{months: 12}`, the duration, the
  date sum, and boxes `other.signingDate` twice, each read by a binary search
  of the node's property bag.
* **Evidence.** 27.58 s, 9,853 MiB, 207 M objects, 5 GC cycles. Allocation:
  `evalMapLiteral` 4,256 MiB, `lpg.TemporalValue` 2,232 MiB,
  `temporalprop.ToExpr` 842 MiB, `durationFromMap` 414 MiB,
  `evalTemporalArith` 318 MiB — 8,062 MiB (82 %) from this predicate. CPU
  (profiled, outside `madvise`): row predicate 57.7 %, `propBag.get` 22.5 %,
  GC 15.3 %. PROFILE: `Filter` 18.0 s exclusive of its child.
* **Attribution.** Established (allocation and CPU sites).
* **Improvement.** (a) fold `duration({months: 12})` to a constant at plan
  time; (b) hoist `firstSeen + duration(…)`, invariant per apply row;
  (c) read `other.signingDate` once per row and compare temporal values
  without boxing.
* **Estimated gain.** −80 % allocation; −30 to −50 % latency (≈ 8–14 s)
  (estimate). Q076 is 28 % of the single-worker total.
* **Risk / validation.** Constant folding must preserve null and error
  semantics; TCK temporal features, Q076 golden.

### P4. Q077: per-row pattern predicate enumerates the whole in-adjacency (#3316 follow-up)

* **Root cause.** `WHERE (e)<-[:AWARDED_BY]-(:Contract)` is evaluated once
  per `(e, c)` row (260,008 rows). Each evaluation calls
  `patternEvaluator.incomingSources` (`cypher/pattern_eval.go:693`) →
  `InNeighbourIDsAsOf` → `revIndex.candidates` (`graph/adjlist/reverse.go:247`)
  and `inNeighbourIDsVisible` (`reverse.go:387`), which copy and sort **every**
  in-neighbour of `e`, of every relationship type, before the type and label
  test. Rows per `e` equal its in-degree, so the cost per `e` grows with
  in-degree² (the #3316 NOTE).
* **Evidence.** 7.51 s, 2,409 MiB allocated in 2.96 M objects: 1.17 GiB in
  `inNeighbourIDsVisible`, 1.12 GiB in `revIndex.candidates`. Pattern evaluation
  is 74.4 % of the profiled CPU. PROFILE: `Filter` 7.0 s for 260,008 rows
  (27 µs per row).
* **Attribution.** Established.
* **Improvement.** Type-filtered incoming iteration that stops at the first
  visible match (`HasInNeighbourVisible`-style, no copy, no sort); evaluate the
  predicate once per distinct bound node (memoise across consecutive rows).
* **Estimated gain.** 7.5 s → under 1 s (estimate; triage E4 at `f70324e`
  measured the `EXISTS {}` form at 0.78 s and the predicate dropped at 0.38 s,
  200 identical rows).
* **Risk / validation.** MVCC visibility of ghosts must stay correct; the
  #3316 differential and MVCC tests, TCK.

### P5. No memory bound on concurrent queries

* **Root cause.** Concurrent executions are admitted by worker count only;
  each heavy read retains 150–260 MiB live (§ 3.3) and allocates up to 1,001 MiB
  (Q085). Nothing bounds the sum.
* **Evidence.** 256 workers: 65 GB footprint, 8.8 GB swap, CPU spent in
  compression (FINDING 3581/3582). 8 workers: peak heap above base 5.4–5.9 GiB
  for Q039, Q056, Q068, Q073; process RSS 9.43 GB.
* **Attribution.** Established for the collapse (FINDING 3582); this report
  re-measured only the 8-worker figures.
* **Improvement.** A per-engine memory budget in the admission path (bytes,
  not only workers) answered with backpressure or a typed error, as the
  concurrency mandate requires; P1 reduces the per-query figure.
* **Estimated gain.** Turns the 256-worker swap collapse into bounded
  latency (estimate; not measured).
* **Risk / validation.** Admission must not deadlock nested or streaming
  queries; soak test at 64–256 workers with swap monitoring.

### P6. Each GC cycle costs 1.0–1.5 s of CPU because of the 1.9 GiB resident heap

* **Root cause.** The opened 2012–2014 graph keeps 1,946 MiB of live heap
  that every GC cycle marks.
* **Evidence.** GC CPU per cycle at N = 1: Q033 1,011 ms, Q076 1,012 ms,
  Q086 1,056 ms, Q087 1,070 ms, Q077 1,060 ms, Q044 1,061 ms, Q084 1,249 ms,
  Q032 1,419 ms, Q055 1,431 ms, Q017 1,478 ms. GC share 15–43 % when a cycle
  runs at N = 1; 0–23 % at N = 8.
* **Attribution.** Established for the per-cycle cost; which structures of
  the resident heap contain the pointers that make marking expensive is **not
  measured** (no heap profile by type of the base heap was taken).
  **Superseded:** measured in sprint 380 by GC-scan heap profiles at each
  phase (§ 10.5, § 10.8).
* **Improvement.** Profile the post-open heap by allocation site; move the
  largest pointer-bearing structures to pointer-free (index-based) layouts.
* **Estimated gain.** GC CPU proportional to the pointer-bearing share
  removed (estimate; unmeasured).
* **Risk / validation.** Store-layout change: ACID and recovery batteries.

### P7. Per-query fixed overhead on point lookups (finalizer, plan-cache lock, allocation)

* **Evidence (N = 8, 180,000–200,000 executions/s on Q006–Q008).** GC share
  16–19 % for 0.02 MiB allocated per execution; `runtime.addfinalizer` +
  `removefinalizer` 2.2–3.7 % of CPU samples (Q001, Q006–Q008) (the per-`Result` finalizer,
  `cypher/api.go:7965` and `:7876`); `planCache.lookup` shard mutex
  (`cypher/plan_cache.go:394`) 0.46 s of mutex delay over 32 goroutine-seconds
  on Q008 (1.4 %); runtime heap locks (`newMarkBits`, `allocSpan`) 0.27 s on
  Q008. FINDING 3582 measured a throughput regression from 4 to 8 workers only
  for a 1 M executions/s micro query.
* **Attribution.** Established for the sites; the throughput gain is
  hypothesised. **Superseded (round 0, E-skid at `d3def4fe`):** under macOS
  `sample` the finalizer is 0.2 % and the plan-cache lock 0.6 % of CPU; the
  shares above are mostly profiler bias.
* **Improvement.** Replace the per-`Result` finalizer with an explicit leak
  counter on `Close` or `runtime.AddCleanup` on a smaller object; lock-free
  plan-cache hits (read-mostly snapshot or atomic frequency counter); pool the
  per-execution buffers.
* **Estimated gain.** 5–20 % throughput on point lookups at 8 workers
  (estimate); no effect on heavy questions.
* **Risk / validation.** Leak detection must remain; `goleak`, race tests,
  N = 8 measurement.

### P8. Variable-length hops materialise relationship lists nobody reads

* **Root cause.** For `[:PARENT*0..7]` without a relationship variable,
  `populateRowCtx` builds the hop list as relationship values
  (`buildVLERelListFromRow`, `cypher/api.go:18278`, with `decodeVLEHops`,
  `resolveHopRel`, `edgePropsByHandleToExprMap`) when the row's predicate is
  evaluated.
* **Evidence.** Q025: 387 MiB of 659 MiB allocated; variable-length expand
  35 % of profiled CPU. Same sites in Q053 (0.27 GiB in `decodeVLEHops`), Q059
  and Q072.
* **Attribution.** Established for Q025 by allocation attribution; Q053, Q059
  and Q072 share the sites.
* **Improvement.** Skip anonymous VLE columns that no expression of the row
  reads (same mechanism as P1).
* **Estimated gain.** −50 % allocation and −20 to −35 % latency on Q025, Q053,
  Q059, Q072 (estimate).

### P9. `PROFILE` reports no time for the parallel tier

* **Evidence.** `ParallelScanProject … (rows=1, dbhits=250516, time=1µs)` for
  Q001, whose execution took 16.3 ms; the same for Q003 and Q004.
* **Improvement.** Measure the parallel operator's wall time in the profiling
  wrapper.
* **Gain.** Diagnostic correctness only.

### P10. `Engine.Explain` takes no context

* **Evidence.** `Engine.Explain(query, params)` (`cypher/api.go:3398`) builds
  the physical plan with `context.Background()` (`api.go:3432`), so an EXPLAIN
  cannot be cancelled or bounded by a deadline, contrary to the context-aware
  blocking rule. Measured cost on this workload: 28–224 µs per question (plans
  cached by the preceding run); no question showed a slow EXPLAIN.
* **Improvement.** `ExplainContext(ctx, query, params)`, with `Explain`
  delegating.
* **Gain.** Robustness only; no measured latency gain.

### Other observations

* **Q079 (4.28 s, 2 rows) is not attributed.** Half of its CPU samples fall
  in `madvise` (the profiler bias); the rest show span initialisation and
  zeroing (`memclrNoHeapPointers` 25 %, `mspan` init 16 %) and `Expand` 12 %.
  The cause of 4.3 s for 400 MiB of allocation is not established.
  **Superseded (round 0, `d3def4fe`):** PROFILE operator times attribute 3.91
  of 5.31 s to `Expand`, which read every edge and discarded 91.8 % of 689.6 M
  slots over the catalogue for the wrong type; fixed by #3332–#3334 (§ 10.3).
* **Q078 (1.0 s)**: `Expand` 54 % of profiled CPU, intrinsic reciprocity
  enumeration; no defect found.
* **First executions of point queries** take 0.6–3.6 ms against
  0.04–0.12 ms warm (Q002, Q006–Q008); plan compilation is the hypothesised
  cause (not measured separately).
* **Q085 at 8 workers** allocates 1,001 MiB per execution and reaches 2.7×
  speed-up; its allocation is mostly P1 (`populateRowCtx` hydration on the
  shortest-path predicate) — Q086: 1,890 MiB of 2,309 MiB on that path.

### Hypotheses refuted or not observed

* **Lock contention as the scaling limit (refuted).** At 8 workers every
  interactive question uses 7.5–9.8 cores; runtime mutex wait is at most
  2.7 % of goroutine time.
* **Unbound-start pattern scans (#3316 NOTE item 2) — not exercised.** No
  catalogue question evaluates a pattern predicate starting at an unbound node:
  no CPU profile of the 100 questions contains the all-node walk
  (`Mapper.AppendIDs`). The cost is not measured.
* **Benchmark harness as a factor (refuted, FINDING 3582).** `execute` is
  `Engine.Run` plus drain, without a lock.

## 6. Experiments

| ID | Question | Result | Artefact |
|---|---|---|---|
| E-seek | Does the parallel tier pre-empt the index seek? | Yes: § 5 P2 table | `prof/exp/seek_ab.txt` |
| E-sys | Is `runtime.madvise` real CPU? | No: system CPU 0.4–1.7 % of process CPU (Q010, Q035, Q038 at N = 8; Q019, Q060, Q077 at N = 1), unchanged by the profiler (throughput within 1 %) | `prof/exp/sys_N8.txt`, `prof/exp/sys_N1.txt` |

## 7. Benchmark-harness issues (not GoGraph defects)

* **Sweep levels are not steady state.** At each level every worker runs each
  question once, so the 8-worker figure of a point lookup measures 8
  concurrent first executions (Q001: 274 /s in the sweep, 71,809 /s warm).
  For questions of 20 ms or more the two methods agree (median ratio 0.99).
* **No memory bound in the sweep.** Levels above the RAM limit swap (256
  workers); the scripts set no `GOMEMLIMIT` and no level cap.
* **Analytical script header.** `: 3` rounds under a 2-level `-set` override
  produces a third, unrequested round.
* **Single first execution at N = 1.** `questions.bench` measures each question
  once, cold; plan compilation is included and dominates sub-millisecond
  questions.

## 8. Limitations

* **Single run.** No variance is reported. The interleaved E-seek pairs
  differ by at most 8 % (parallel) and 16 % (serial); N = 1 latencies differ
  from run 2 by −63 % to +243 % (−62 % to +24 % for questions of 10 ms or
  more) at a different commit and host load (run 2: `f36e37b`, load 5.3–8.9,
  one fix agent active).
* **Host load.** Background load 2–6 throughout; the host was not isolated.
* **CPU-profile bias.** All CPU shares exclude `runtime.madvise`; samples in
  other syscall paths may still be over-attributed.
* **Compile during the N = 1 run.** A `go test -c` build ran during
  Q050–Q054 of the N = 1 run (load 4.7–4.8). Their latencies are below run 2's
  (Q050 223 vs 303 ms, Q052 2.25 vs 2.62 s); they were not re-measured.
* **Peak-heap figures.** At N = 1 a question that triggers no GC shows its
  allocation as peak heap; at N = 8 the heap-object peak of high-rate
  questions includes objects allocated during marking. Retention is
  established only where a heap profile attributes it (FINDING 3582).
* **The 256-worker level is compromised** and 1,024 was not run.
* **Not measured at `3c062ad`.** The structure of the resident heap (P6);
  P5's admission gain; the gains of P1, P3, P4, P7 and P8 (estimates); the
  analytical class at 8 workers beyond the sweep's figures; plan-compilation
  cost. The resident heap and the outcomes of P1, P3, P4, P7 and P8 were
  measured later (§ 10).

## 9. Reproduction

* **Store:** `cp -cR /Volumes/DataAUX/mnt/pbdata/triage/pristine/store <clone>`
  (pristine built by `TestTriageBuild` at `f70324e`; no store-format change
  to `3c062ad`).
* **Harness:** `go test -c -overlay
  /Volumes/DataAUX/bench/portalbase/q-3300/prof/harness/overlay.json -o
  <binary> ./bench/perf/tasks/portalbase/` at `3c062ad`.
* **Runs** (each under `lockf /Volumes/DataAUX/bench/portalbase/realdata.lock`,
  with a swap watchdog that kills the run if swap grows by 128 MiB):
  * N = 1: `/Volumes/DataAUX/bench/portalbase/q-3300/prof/run.sh n1`
    (`TestProfN1`, `PROF_PLANS=1`);
  * N = 8: `run.sh n8` (`TestProfN8`, `PROF_SECS=4`, the 67 interactive ids);
  * experiments: `/Volumes/DataAUX/bench/portalbase/q-3300/prof/exp.sh`
    (`TestProfSeekAB`, `TestProfSys`).
* **Category shares:** `/Volumes/DataAUX/bench/portalbase/q-3300/prof/analysis/cats.sh`.
* **Raw outputs** under `/Volumes/DataAUX/bench/portalbase/q-3300/prof/`:
  `n1/n1.tsv`, `n1/prof/*.cpu.pprof`, `n1/allocs/*.{before,after}.pprof`,
  `n1/plans/*.plan.txt` (EXPLAIN and PROFILE), `n1/run.log`; `n8/n8.tsv`,
  `n8/prof/*.N8.{cpu,mutex.*,block.*,heap.mid}.pprof`, `n8/run.log`;
  `exp/`; `analysis/` (`n1_cats.tsv`, `n8_cats.tsv`, `speedup.tsv`,
  `n1_hydration_MB.txt`, `run2_lat.tsv`).
* **Earlier outputs quoted:** run 2
  `/Volumes/DataAUX/bench/portalbase/q-3300/run2/out/`; sweeps
  `/Volumes/DataAUX/bench/portalbase/q-3300/sweep1/{interactive,analytical}/out/`;
  concurrency study `/Volumes/DataAUX/bench/portalbase/q-3300/conc/`; triage
  `/Volumes/DataAUX/bench/portalbase/q-3300/triage/`.

## 10. Improvement rounds and final results (2026-12-11)

Sprint 380 ran the baseline fixes (#3325–#3327) and four improvement rounds
(#3328–#3372). Each round ended with one real-data measurement:

| Round | Tasks | Measured at | Directory |
|---|---|---|---|
| 0 (baseline fixes) | #3325–#3327 | `d3def4fe` | `q-head-prof/` |
| 1 | #3328–#3337 | `49c4edf9` | `q-fixes-prof/` |
| 2 | #3338–#3342 | `9a88ccf6` | `q-fixes2-prof/` |
| 3 | #3343–#3350 | `a894ec5d` | `q-fixes3-prof/` |
| 4 | #3351–#3372 | `0e594bfd` | `q-fixes4-prof/` |

Directories are relative to `/Volumes/DataAUX/bench/portalbase/`.

### 10.1 Method and headline

* **Same harness.** `zz_prof_test.go` is byte-identical to the baseline
  harness (§ 2) in every round; same pristine store, cloned with `cp -cR`
  per run; same N = 1 and N = 8 procedures.
* **Real-data lock and host.** Every run held `realdata.lock` (`lockf`) and
  ran under the swap watchdog (kill if swap grows by 128 MiB). Swap did not
  grow. In round 4, each step waited until the 1-minute load average was
  below 6; load and the top CPU processes are logged in each step's
  `preflight.log` and `bg.log`.
* **At most 8 workers** (user decision, § 2).
* **Profiler bias.** CPU shares exclude samples whose stack contains
  `runtime.madvise` and allocation frames (§ 2, correction). Contested
  attributions were checked with macOS `sample` (experiment E-skid, `exp/`).
  Latency at N = 1 is attributed from PROFILE operator times.
* **Answers.** 100/100 result digests (`TestDigestAll`) are identical at
  `49c4edf9`, `9a88ccf6`, `a894ec5d` and `0e594bfd`. No digest was taken at
  `3c062ad` or `d3def4fe`.
* **Drift.** About ±3 %. Questions Q090–Q096 have 0 % of their
  bias-corrected 8-worker CPU samples in files changed in round 4; their
  geomean throughput ratio from `a894ec5d` to `0e594bfd` is 0.969 (per
  question 0.89–1.03). A difference within ±3 % is not attributed.
* **Single run.** Each measurement ran once; the A/B pairs in `ab/` were
  interleaved.

| Metric | `3c062ad` | `d3def4fe` | `a894ec5d` | `0e594bfd` |
|---|---|---|---|---|
| N = 1 latency sum | 98.64 s | 76.83 s | 35.41 s | **33.34 s** |
| N = 1 CPU | 117.68 s | 85.31 s | 36.12 s | 34.06 s |
| N = 1 allocation | 54.51 GiB | 29.59 GiB | 9.52 GiB | 9.36 GiB |
| N = 1 GC cycles / GC CPU | 15 / 16.90 s | 7 / 7.20 s | 0 / 0 | 0 / 0 |
| N = 8 throughput geomean vs `3c062ad` | 1 | 1.224 | 2.046 | **2.109** |
| N = 8 throughput geomean vs `d3def4fe` | — | 1 | 1.672 | **1.724** |
| N = 8 GC share / GC CPU per cycle | 8.8 % / 0.953 s | 8.0 % / 0.982 s | 8.5 % / 0.930 s | 7.0 % / **0.577 s** |
| Live heap after open | 1,355 MiB | 1,355 MiB | 1,355 MiB | **1,010 MiB** |
| GC scan work after open | 782.9 MiB | 782.9 MiB | 782.9 MiB | **387.7 MiB** |
| Heap objects after question state | 20.68 M | 20.68 M | 20.68 M | **13.10 M** |
| Isolated GC cycle after question state (median of 5) | 0.898 s | 0.894 s | 0.903 s | 0.517 s |
| Peak RSS, N = 1 / N = 8 | 6.12 / 9.43 GB | 5.40 / 9.13 GB | 4.80 / 8.23 GB | 4.04 / 6.68 GB |

The N = 8 geomean covers the 67 interactive questions; at `0e594bfd` against
`d3def4fe` no question is slower (minimum ratio 1.00). The N = 8 GC cycle
count rises from 208 to 275 between `a894ec5d` and `0e594bfd` because
`GOGC=100` triggers on a smaller live heap; GC CPU falls from 193.5 to
158.8 s.

### 10.2 Per-question changes

Latency is the N = 1 first execution. Sub-5 ms first executions vary up to
2× on the same tree (#3355); their N = 1 figures are indicative only.

| ID | N = 1 latency `3c062ad` / `d3def4fe` / `a894ec5d` / `0e594bfd` | N = 1 alloc MiB | N = 8 thr /s | Responsible |
|---|---|---|---|---|
| Q001 | 17.9 / 1.19 / 1.39 / 0.77 ms | 10.7 → 2.2 | 71,809 → 777,240 | #3327 `ebc79070`; N = 8: point-lookup build cost (rounds 1–4) |
| Q002 | 3.6 / 3.3 / 4.0 / 2.0 ms | 3.0 → 3.2 | 66,763 → 108,896 | point-lookup build cost (rounds 1–4) |
| Q003 | 15.7 / 1.05 / 1.17 / 0.64 ms | 8.1 → 2.1 | 76,756 → 844,563 | as Q001 |
| Q004 | 13.9 / 0.34 / 0.34 / 0.34 ms | 9.5 → 1.9 | 75,585 → 929,205 | as Q001 |
| Q005 | 3.1 / 3.4 / 1.8 / 1.1 ms | 3.1 → 2.3 | 12,165 → 56,620 | round 1 (12,724 → 48,699 /s); commit not isolated |
| Q006 | 1.4 / 1.3 / 1.8 / 1.0 ms | 2.2 → 2.2 | 184,805 → 219,842 | point-lookup build cost (rounds 1–4) |
| Q007 | 1.1 / 1.2 / 1.3 / 0.8 ms | 2.1 → 2.1 | 187,784 → 257,384 | as Q006 |
| Q008 | 0.57 / 0.84 / 0.68 / 0.59 ms | 2.0 → 2.0 | 199,973 → 426,270 | as Q006 |
| Q027 | 103.9 / 105.8 / 101.3 / 91.7 ms | 2.3 → 2.3 | 62.3 → 61.7 | #3346 `5f7ee38e`, #3351 `d8db7e52` |
| Q030 | 136.9 / 140.8 / 135.6 / 132.0 ms | 35.6 → 35.5 | 28.6 → 828.1 | #3328 `ef8f9724` |
| Q031 | 158.6 / 139.9 / 4.5 / 3.7 ms | 50.9 → 3.0 | 27.4 → 1,418.9 | N = 8: #3328 `ef8f9724`; N = 1: round 1, commit not isolated |
| Q032 | 3,156 / 1,700 / 627 / 595 ms | 3,227 → 545 | — | #3326 `d3def4fe`, #3339 `0ea5e1f2` |
| Q055 | 3,410 / 2,695 / 1,917 / 1,390 ms | 2,135 → 430 | — | #3326 `d3def4fe`, #3352 `8608389c` |
| Q076 | 27,575 / 26,518 / 11,749 / 11,339 ms | 9,853 → 1,134 | — | #3330 `5f916f58`, #3342 `9a88ccf6`, #3343 `5f7ee38e`, #3351 `d8db7e52` |
| Q077 | 7,506 / 7,556 / 301 / 296 ms | 2,409 → 26 | — | #3331 `5f916f58`, #3340 `afbc988e`, #3344 `a412b647` |
| Q079 | 4,276 / 5,143 / 984 / 905 ms | 400 → 354 | — | #3332–#3334 `a21e6b49`, #3347 `00c226e9`, #3354 `0832ac3f` |
| Q087 | 1,713 / 1,852 / 135 / 123 ms | 1,979 → 94 | — | #3335 `49c4edf9` |

* Point-lookup build cost: #3329 `ef8f9724`, #3338 `4956498d`, #3345
  `a894ec5d`, #3355 `582a8f60`, #3363 `e2b04b0d` (§ 10.3). Their real-data
  gains are not separable per commit; #3345 alone was within drift.
* Interleaved A/B, `a894ec5d` → `0e594bfd`: Q001 N = 8 687,140 / 671,461 →
  789,325 / 770,432 /s; Q007 N = 8 252,319 / 247,539 → 264,682 / 262,281 /s;
  Q027 N = 1 10.2 → 10.8 /s; Q055 N = 1 0.6 → 0.8 /s.
* Q079 at `d3def4fe` (5,143 ms) is a single cold run; repeated runs at that
  commit took 3.97–4.25 s. The difference from `3c062ad` is not explained.

### 10.3 Changes by area

Each line: task, commit, measured effect. "Real data" is the 2012–2014 store;
"micro" is a Go benchmark of the same query shape.

**Planning and build cost**

* #3327 `ebc79070` — index seeks before the parallel tier: Q001/Q003/Q004
  14–18 ms → 6–31 µs.
* #3328 `ef8f9724` — reverse-to-forward map once per cached CSR pair: Q030
  N = 8 28.6 → 788 /s; micro −95 %, 1,212.7 → 28.6 KiB/op.
* #3329 `ef8f9724` — point-lookup index and bind state once per cached plan:
  micro −24 to −25 %, 99 → 70 allocs/op.
* #3338 `4956498d` — operator-tree build cost: cached point lookup −14.6 %,
  70 → 57 allocs; two-hop expand −20.6 %, 126 → 99 allocs.
* #3345 `a894ec5d` — per-execution allocations: point lookup 57 → 46 allocs,
  −4.7 % time; real data within drift.
* #3355 `582a8f60` — root projection schema: cached point lookup −4.3 %,
  46 → 43 allocs. The reported 0.93 → 1.39 ms first-execution regression was
  single-sample noise (real-data A/B over 9 trees).

**Expression and filter evaluation**

* #3330 `5f916f58` — constant `duration()` folding, unboxed date compare:
  Q076 26.5 → 15.2 s, 9.8 → 1.15 GiB.
* #3343 `5f7ee38e` — row-invariant date bounds once per outer row: Q076
  13.32 → 11.75 s.
* #3348 `443fe0cc` — boxed-evaluator slots bound per plan: net CPU neutral;
  generic filters N = 1 −2 to −8 %.
* #3352 `8608389c` — per-site bound expressions; typed OR, row-bound
  equality, property-vs-property: Q055 1,917 → 1,390 ms, allocation −20 %.

**Expand and adjacency**

* #3332, #3333, #3334 `a21e6b49` — per-snapshot type index, label admission
  in Expand, fewer id boxes: Expand slots read 689.6 M → 66.5 M; Q079 5.14 →
  1.23 s; Q054 −21 %.
* #3347 `00c226e9` — batch-boxed ids, typed expand-into seek: Q079 1,129 →
  984 ms, objects −74 %.
* #3354 `0832ac3f` — no type re-test on typed selections: Q079 −8 % (A/B −2
  to −14 %), not separable from #3358.

**Pattern predicates**

* #3331 `5f916f58` — typed incoming check stops at the first match: Q077
  7.56 → 5.11 s, 2.41 GiB → 33.5 MiB.
* #3340 `afbc988e` — destination-ordered slot index: Q077 5.11 → 4.54 s;
  engages on 1.25 % of contracts.
* #3344 `a412b647` — verdict memoised per start node on pinned reads: Q077
  4.54 s → 301 ms; Q025/Q053/Q072 −6 to −12 %.

**Value materialisation**

* #3326 `d3def4fe` — nodes carried by id, only read properties loaded: 35 P1
  questions 39,050 → 13,825 MiB at N = 1; Q038 322 → 70 ms.
* #3335 `49c4edf9` — unread paths skipped, ids through `collect` and `CASE`:
  Q087 1.85 s → 129 ms; Q019/Q044/Q060 −58 to −72 %.
* #3339 `0ea5e1f2` — lazy node values in `collect` lists: Q032 1,552 →
  610 ms, 1,259 → 547 MiB.

**Property reads**

* #3336, #3337 `49c4edf9` — one snapshot call per node; existence checked
  without the mapper lock: `Mapper.Resolve` share 3.9 → 0.3 %; Q026 N = 8
  1.70×.
* #3342 `9a88ccf6` — wide-bag key-position memo: Q076 15.25 → 13.32 s.
* #3346 `5f7ee38e` — single-key position memo: Q027 property-read share
  45 → 37 %; narrow bags +3.6 % (accepted by the user).
* #3351 `d8db7e52` — one grouped read per node per row: Q076 −3.5 %, Q027
  −9.5 %.

**Memory and GC** (live heap, scan and objects from the GC-scan ladder in
`q-fixes4-prof/gcscan/`, one run per commit)

* #3353 `1f738415` — exact-length edge-property blocks: scan after open −53
  MiB, live −52 MiB.
* #3358 `99ed9814` — adjacency compacted at the end of `store.Open`: live
  after open −68 MiB; open +4 %; transient peak RSS +320 MiB.
* #3359 `c9e3f112` — pointer-free UNIQUE value sets: scan after question
  state −69 MiB, objects −1.62 M; +~12 ns per constrained write.
* #3361 `d339f0be` — frozen pointer-free edge-property buffers: scan after
  open 721 → 387 MiB, live −224 MiB, objects after question state 18.67 →
  13.10 M; reads by handle +2–7 ns.
* #3369 `39d61bee` — UNIQUE arena trimmed after seeding: live −2.4 MiB.
* #3371 `535f921b` — one-byte withdrawal pin: large-rollback abort memory
  −24 %, time unchanged.
* #3372 `0e594bfd` — dense frozen columns read by handle: micro geomean
  −9.5 % vs `d339f0be`.

**Concurrency counters**

* #3363 `e2b04b0d` — memo hit counters written only when a test enables
  them: cached point lookup −5.6 to −7.1 %.
* #3370 `464058d3` — `minLabelScanBuildCount` written only when a test
  enables it: no process-global write per re-anchored plan build;
  single-goroutine benchmark unchanged, contention not measured.

### 10.4 Correctness defects found and fixed

| Task | Defect | Commit | Regression evidence |
|---|---|---|---|
| #3349 | `duration()` ignored non-numeric components and overflowed silently | `b6d9b4b1` | Non-numeric component → `TypeError`; quarters accepted; overflow → `ArithmeticOverflow` (user decisions; spec and TCK silent). Tests fail on the old code; temporal TCK subset 1,182/1,182 |
| #3350 | Apply-arm rebase shifted shared `pathVarChain` steps in place | `99ca0043` | No query reached the aliasing (11 probe queries correct); unit test fails on the old code |
| #3356 | `type(r)` reported a sibling's type for parallel edges; `SET` wrote to the wrong pair | `903b8523` | Wrong results; tests fail on the old code; TCK subset 890/890 |
| #3362 | Abort deleted node-life records before flipping the tombstone: a concurrent removal or creation could be undone (lost acknowledged write; ACID) | `a95e34f4` | Deterministic tests per interleaving fail on the old code; 200× stressed reruns pass; large-rollback abort +30 % (accepted) |
| #3341 | Q050/Q051 allocated 7 MiB more per execution after `5f916f58` | `afbc988e` | Performance regression, not wrong results; Q050-shape benchmark 16,398 → 6,398 allocs/op |

**Open:** #3373 (sprint 381) — `index.NodeSet.Remove` on a one-element
small set leaves a set of length 0 whose `IsEmpty()` returns `false`. Found
in #3360.

### 10.5 Approaches tried and rejected

| Task | Approach | Reason rejected |
|---|---|---|
| #3338 | Bounded per-plan pool of operator trees | Unsafe for ACID: a tree binds the snapshot, its start timestamp, parameters, the statement clock and shape decisions at build time. A reused tree reads at a released snapshot (isolation and consistency violation) or returns a stale `datetime()`. Build cost was cut instead (§ 10.3) |
| #3360 | Pointer-free hash-index entries | Two designs failed the +10 % latency gate: record slab (seek +38 %, inserts up to +47 %) and singleton-inline (list writes +10 to +18 %). Census: 99.98 % of keys share their bytes with the graph, so the attainable scan gain is ~56 MiB, not ~150 MiB. Closed without code change (user decision) |
| #3357 | Lock-free snapshot property reads | Study only. Padded shards: −8 % reads at 8 workers. Copy-on-write map: 28–135 µs per write. Dense atomic-pointer array: −55 % reads, but an architecture change needing a storage audit. User decision: no change now |

### 10.6 Remaining hot spots at `0e594bfd`

Shares of bias-corrected N = 8 CPU over the 67 interactive questions.

| Hot spot | Share | Evidence | Backlog |
|---|---|---|---|
| Node property-bag reads | 19.7 % | `graph/lpg/propbag.go` bag-index search; Q027 80.5 %, Q020 72.4 %, Q013 62.7 % of their CPU | #3374 |
| Boxed expression evaluation | 18.5 % | `cypher/expr/eval.go`; `populateRowCtx` 49.8 s cumulative | #3375 |
| Expand | 18.3 % | type-block search `cypher/exec/reltype_index.go` ~18.6 s; roaring destination-label admission ~11.7 s | #3376 |
| GC marking | 12.3 % (26–49 % on point lookups) | live scanned: `adjlist.trimEntry` 223 MB, `graph/index/hash` 156 MB, `bagIndexRewrite` 126 MB, `revIndex.add` 107 MB | #3377 |
| `buildPlanEngine` on point lookups | 16–48 % of those questions | operator tree built per execution; reuse rejected (#3338) | none |

### 10.7 Status of P1–P10

Figures are measured at `0e594bfd`. P5, P9 and P10 were fixed after it, at the
commits named in their rows.

| Problem | Status | Tasks |
|---|---|---|
| P1 whole-node materialisation | Fixed | #3326, #3335, #3339 |
| P2 index lookups on the parallel tier | Fixed | #3327 |
| P3 Q076 per-row rebuild | Fixed: 27.58 → 11.34 s | #3330, #3342, #3343, #3351 |
| P4 Q077 in-adjacency copy | Fixed: 7.51 s → 296 ms | #3331, #3340, #3344 |
| P5 no memory bound on concurrent queries | Fixed at `360be7dc`: `EngineOptions.MemoryBudget`, `MaxStatementMemory` and `MemoryAdmissionWait` bound the memory executing statements retain, admitting each statement in arrival order against its plan's learned peak; opt-in, as the default budget of 0 tracks without refusing | #3378 |
| P6 GC cost of the resident heap | Reduced: GC CPU per cycle at N = 8 0.953 → 0.577 s | #3353, #3358, #3359, #3361, #3369; remaining #3377 |
| P7 per-query fixed overhead | Cost was mostly profiler bias (§ 5 P7); build cost cut | #3329, #3338, #3345, #3355, #3363 |
| P8 unread variable-length relationship lists | Fixed: unread VLE relationship lists are no longer built. Q025 1.71 → 0.61 s, 659 → 237 MiB over all rounds | #3335 |
| P9 `PROFILE` time of the parallel tier | Fixed at `6c6ef00d`: every operator's PROFILE time now includes its Init and row-count-hint phases, where the parallel scan tier does its work | #3379 |
| P10 `Engine.Explain` takes no context | Fixed at `441939ca`: `Engine.ExplainCtx` honours cancellation and deadlines and `Explain` delegates to it; `ExplainLogicalCtx` and `ExplainTableCtx` followed at `360be7dc` (#3383) | #3380 |

### 10.8 Reproduction

All paths are under `/Volumes/DataAUX/bench/portalbase/`. Every round
directory holds `prof.test` (the harness built at that round's commit),
`harness/` (overlay), `run.sh n1|n8`, `n1/n1.tsv`, `n8/n8.tsv`, the profiles
and `analysis/`.

* **Final run (`0e594bfd`):** `q-fixes4-prof/`.
  * `all.sh`: digest, N = 1, N = 8, GC scan at `a894ec5d`, `0e594bfd`,
    `d3def4fe`, `3c062ad`; `all2.sh`: GC-scan ladder over the round 4
    commits, A/B (`ab/ab.sh`), E-skid (`exp4.sh`). Both under
    `lockf realdata.lock`.
  * GC scan: `gcscan/run.sh <commit>` → `gcscan/<commit>/run.log` and
    `{open,schema,qstate}.heap.pprof`.
  * Digests: `digest/run.sh head` → `digest/head/digests.tsv`.
  * Tables: `analysis/headline.sh <n1.tsv> <n8.tsv>` (headline sums),
    `analysis/geo.sh <old n8.tsv> <new n8.tsv>` (geomean), `analysis/cmp.sh`
    (per-question joins `n1_cmp.tsv`, `n8_cmp.tsv`), `n8_untouched.tsv`
    (drift control), `n8_merged.{flat,cum}.txt` (merged N = 8 profile).
* **Earlier rounds:** `q-head-prof/` (round 0, `REPORT.md`), `q-fixes-prof/`,
  `q-fixes2-prof/`, `q-fixes3-prof/`, each with `n1/n1.tsv`, `n8/n8.tsv` and
  `analysis/`.
* **Baseline:** `q-3300/prof/` (§ 9).
