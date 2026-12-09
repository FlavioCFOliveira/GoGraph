# Portal BASE benchmark — results and profiling report (2012–2014)

Results of the Portal BASE question benchmark (rmp #3300, sprint 380) on the
2012–2014 reference subset, and the profile-based list of GoGraph problems and
improvement opportunities derived from it. The questions are defined in
`docs/benchmarks/portalbase-questions.md`; the dataset and graph model in
`docs/benchmarks/portalbase-dataset.md`.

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

Open: **#3325** — a list comprehension over a non-list source returns `[]`
instead of a type error. The user chose a compile-time `InvalidArgumentType`
and a runtime `TypeError`; the fix is deferred while this phase only measures.

## 5. GoGraph problems and improvements, ranked

Ranked by impact — latency × number of questions, memory per query, and
scalability — with effort and risk as the tie-breaker. Gains are
**estimates** unless a measured A/B is quoted.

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
  hypothesised.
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
* **Not measured.** The structure of the resident heap (P6); P5's admission
  gain; the gains of P1, P3, P4, P7 and P8 (estimates); the analytical class
  at 8 workers beyond the sweep's figures; plan-compilation cost.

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
