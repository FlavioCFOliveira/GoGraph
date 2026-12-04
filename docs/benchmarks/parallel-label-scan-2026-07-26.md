# Partitioned label scan — measured

**Task #2187** · sprint 320 · 2026-07-26 · Apple M4 (10 cores, `darwin/arm64`) ·
`go test -run=^$ -bench='BenchmarkParallelLabelScan' -benchmem -cpu=1,10 -count=6 -benchtime=10x ./cypher/`

200 000 nodes, **every one carrying label `P`**, so a labelled query and its unlabelled
twin return the identical multiset and the only difference is which leaf the planner
could parallelise. Benchmarks in `cypher/parallel_label_scan_bench_test.go`.

---

## 1. What was wrong

Every intra-query parallel leaf required the IR leaf to be a bare, unlabelled
`*ir.AllNodesScan`. Real Cypher almost always carries a label, so parallelism never
engaged in practice — the round-3 audit measured the cost of adding a label that every
node already carried at 2.0×–3.7× and confirmed causality by toggling
`DisableParallelScan`. Both incumbents partition the label scan (Neo4j's
`PartitionedNodeByLabelScan`, Memgraph's `ScanParallelByLabel`).

## 2. What changed

A labelled leaf now walks that label's roaring bitmap (`lpgLabelWalker`) and the existing
morsel splitter partitions those ids. No new operator: the parallel leaves already
consume any `nodeWalker`, and the per-worker sub-plan already scans its morsel, which for
a labelled leaf contains only that label's members.

The threshold is keyed on the **label's own cardinality**, not the graph's live order, so
a ten-node label inside a million-node graph stays serial.

Row identity is exact rather than merely equivalent: the walker iterates the same bitmap
from the same resolver a serial `NodeByLabelScan` iterates, and the label index is
already live-only (it strips deleted nodes at delete time).

## 3. The measurement, and the decision it forced

Two leaves were candidates. They disagreed, so only one was admitted.

### Projection leaf — admitted (1.90× at 10 cores)

`MATCH (n:P) RETURN n.v + 0 AS v`, 200 000 rows:

| Arm | 1 core | 10 cores | allocs/op |
|---|---|---|---|
| labelled, parallel | 89.1 ms | **28.5 ms** | 607 787 |
| labelled, serial | 60.9 ms | 57.8 ms | 599 317 |
| unlabelled, parallel (control) | 86.3 ms | 28.1 ms | 607 759 |
| unlabelled, serial (control) | 64.9 ms | 57.9 ms | 599 329 |

At 10 cores the labelled query goes from 57.8 ms to **28.5 ms**, and it now lands within
1.4 % of its unlabelled twin (28.5 vs 28.1 ms) — i.e. the label no longer costs anything.

The labelled and unlabelled arms track each other at **both** core counts, which is the
point: the change extends existing behaviour to labelled scans without introducing any
new pathology.

### Aggregate leaf — NOT admitted (1.6× LOSS)

`MATCH (n:P) RETURN min(n.v) AS m`, 200 000 rows, measured with the labelled leaf
provisionally admitted:

| Arm | 1 core | 10 cores | allocs/op |
|---|---|---|---|
| labelled, parallel | 147.9 ms | 33.9 ms | 1 603 900 |
| labelled, **serial** | 20.8 ms | **21.3 ms** | **199 868** |
| unlabelled, parallel | 132.3 ms | 33.1 ms | 1 603 879 |
| unlabelled, **serial** | 27.4 ms | **26.4 ms** | **199 879** |

The serial path wins at every core count and allocates **8× less**. The cause is
task #2185, landed earlier in this sprint: it gave the *serial* aggregate an unboxed
columnar pre-projection (1.00 allocations per row), while the parallel aggregate scan's
per-worker factory still builds the boxed row-at-a-time `exec.NewProject` (8 per row).
#2185's success inverted the ranking.

So the labelled leaf was **not** admitted on the aggregate path at the time.
**Superseded:** rmp #2208 gave the workers the unboxed pre-projection, re-measured, and
admitted it; see §6. `TestParallelLabelAggregate_LabelledLeafEngages` replaces the test
that pinned this decision.

## 4. Two findings this measurement surfaced

Recorded rather than silently absorbed.

**(a) The already-admitted unlabelled aggregate leaf has become a pessimisation.**
26.4 ms serial against 33.1 ms parallel at 10 cores, and 199 879 allocations against
1 603 879. This is not something #2187 introduced — it is #2185 making the serial path
faster than the parallel one. The fix is to give the parallel workers the same unboxed
columnar pre-projection, not to narrow the leaf. Until then the parallel aggregate scan
is a 1.25× pessimisation on the shape it already claimed.

**(b) `ParallelScanProject` lacks the `budget==1` inline-serial short-circuit its sibling
has.** `ParallelAggregateScan` gained one in #2115 (`parallel_aggregate_scan.go`); the
projection path never did, so at governor budget 1 — which is the **saturated** case, not
merely a single-core host, because the governor divides GOMAXPROCS by the number of
parallel leaves in flight — it still allocates a goroutine, a work channel, a cancellable
context and a `pprof.Do` frame.

A candidate short-circuit was written and measured during this task: at GOMAXPROCS=1 it
produced **no** improvement (89.1 ms before, 89.1 ms after), which locates the single-core
cost in the per-morsel sub-plan rebuild rather than in the concurrency primitives. It was
therefore **backed out** rather than merged on the strength of a plausible-sounding
rationale. The gap is real and worth closing, but the fix must be aimed at the per-morsel
rebuild and validated under genuine concurrency, not at GOMAXPROCS=1.

Both findings were addressed by rmp #2208 and #2209; see §6.

## 5. Correctness

`cypher/parallel_label_scan_diff_test.go`:

- **Subset-label differential.** On a graph where `:Few` is every third node, the parallel
  arm must return exactly the serial arm's multiset AND exactly `n/3` rows — so a leak
  from the label bitmap to the whole-graph walk shows up as 3× the rows.
- **Exact value set.** The projected values are compared against the set computed
  directly from the fixture, so a correct-count-but-wrong-rows partitioning bug cannot
  hide behind an equal-length comparison.
- **Threshold.** A 10-member label in a 600-node graph must stay serial while the same
  graph's 600-member label engages, proving the gate reads the label's cardinality.
- **Unknown label.** Resolves to an empty bitmap, stays serial, returns nothing.
- **Labelled aggregate.** Originally the decline of §3; since #2208 the labelled leaf
  must engage and return the serial result (§6).
- **`goleak.VerifyNone`** over the projection and aggregate paths.

The shared differential table in `parallel_scan_project_diff_test.go` also gained four
labelled cases (`label-return-prop`, `label-filter-eq`, `label-filter-range`,
`label-multi-col`), and `MATCH (n:Item) RETURN n.v AS v` moved out of its
`DeclinesOutsideScope` list — that entry existed to document the limitation this task
removes.

One precedence fix was required: since the parallel aggregate scan now sees labelled
leaves at all, it was claiming `MATCH (n:L) RETURN count(*)` ahead of the O(1)
`LabelCountScan`, replacing an index read with a full parallel walk. The label-count
pushdown is now tried first, and `TestParallelLabelAggregate_LabelCountStillO1` pins it.

Test power was verified by mutation: leaking the label walker to the whole-graph walker,
and ignoring the label threshold, were each caught.

`go test -race` green, TCK 3897/3897.

## 6. Follow-up — rmp #2208, #2209, #2125 (2026-12-01)

Apple M4, 10 cores. HEAD `c2b8775a` against the change, interleaved, `-count=5`,
`GOGRAPH_FSYNC_LATENCY=off`; latency benchmarks at `-benchtime=10x -cpu=1,10`.

What changed:

- **#2208.** Each aggregate worker builds the serial path's unboxed columnar
  pre-projection (`tryBuildColumnarAggInput`), and `ParallelAggregateScan` consumes it
  column-major; min/max over an integer column compares unboxed values. The labelled
  leaf is admitted on the aggregate path.
- **#2209.** One GOMAXPROCS=1 CPU profile showed the per-morsel factory call itself was
  below the profile's resolution; the loss was the per-morsel materialisation (fresh
  scan buffer and operator chain, a per-morsel row slice copied again into a regrowing
  worker buffer, an unhinted result drain) and the garbage collection of 6.9x the
  serial byte volume. The sub-plan is now built once per worker and re-pointed per
  morsel, results are stored as packed per-morsel batches, the leaf reports an exact
  row-count hint, and **at a governor budget of one worker every morsel leaf runs the
  serial plan it replaces** (decided before the id walk when possible).
- **#2125.** A leaf registers with the `ParallelGovernor` at the start of `Init`, before
  its id walk, and computes its budget after the walk.

### Latency, parallel against serial

| Benchmark | Cores | HEAD parallel | Now parallel | Now serial |
|---|---|---|---|---|
| `MATCH (n) RETURN min(n.v)` (`ParallelAggregate_MinBig`) | 1 | 34.44 ms | 15.62 ms | 14.55 ms |
| | 10 | 9.84 ms | **6.05 ms** | 13.15 ms |
| `MATCH (n) RETURN max(n.v)` (`ParallelAggregate_MaxBig`) | 1 | 34.77 ms | 14.67 ms | 14.57 ms |
| | 10 | 9.59 ms | **6.00 ms** | 13.17 ms |
| `MATCH (n:P) RETURN min(n.v)` (labelled) | 1 | serial ¹ | 21.80 ms | 21.28 ms |
| | 10 | serial ¹ | **5.91 ms** | 19.68 ms |
| `MATCH (n:P) RETURN n.v + 0` (labelled) | 1 | 75.97 ms | 46.55 ms | 43.51 ms |
| | 10 | 17.74 ms | **13.73 ms** | 39.78 ms |
| `MATCH (n) RETURN n.v + 0` (unlabelled) | 1 | 61.64 ms | 34.88 ms | 32.03 ms |
| | 10 | 16.64 ms | **12.86 ms** | 28.92 ms |

¹ The labelled aggregate leaf was not admitted at HEAD; the query ran serially.

Allocations of the parallel aggregate: 874–890 per query at 10 cores (HEAD 609 035), i.e.
0.0044 per input row. At one core the remaining differences against serial are +7.4 %
for `MinBig` (p=0.032) and +8.9 % for the unlabelled projection (p=0.008); every other
one-core pair is within noise.

### Concurrency sweep (`BenchmarkParallelGovernor_ConcSweep`)

60 000 nodes; one op is `conc` concurrent queries on one engine. `count`'s serial arm is
the O(1) live-count pushdown.

| Leaf | conc | HEAD parallel | Now parallel | Now serial |
|---|---|---|---|---|
| project | 1 | 4.64 ms | **3.38 ms** | 8.19 ms |
| | 8 | 31.86 ms | 19.76 ms | 18.35 ms |
| | 64 | 208.7 ms | 120.2 ms | 115.6 ms |
| | 256 | 791.4 ms | 458.9 ms | 444.9 ms |
| aggregate | 1 | 2.27 ms | **1.10 ms** | 3.71 ms |
| | 8 | 18.93 ms | 8.89 ms | 8.01 ms |
| | 64 | 116.07 ms | 49.06 ms | 47.65 ms |
| | 256 | 447.1 ms | 185.4 ms | 187.8 ms |
| count | 1 | 0.498 ms | 0.498 ms | 0.006 ms |
| | 8 | 2.08 ms | 1.32 ms | 0.027 ms |
| | 64 | 14.45 ms | 1.42 ms | 0.206 ms |
| | 256 | 52.49 ms | 2.75 ms | 0.843 ms |

At conc 64 and 256 the project and aggregate leaves are at parity with serial (benchstat
reports no significant difference). At conc 8, near the core count, they remain 7.7 %
and 11 % slower than serial: a leaf that samples the in-flight count before the others
have registered still walks its input before learning its budget is one. The count leaf
loses to the O(1) pushdown at every concurrency level, including conc 1, because above
the threshold the planner tries the parallel reduce before the pushdown.

### Iteration 2 (2026-12-01)

A leaf now re-reads its governor budget every 4096 ids while collecting its input and
abandons the walk for the serial plan as soon as the budget is one; the full-size id
slice is allocated only after that first check. A profile of the conc-8 arms had
attributed the remaining gap to leaves that started alone, collected their whole input,
and only then learned their budget was one.

Interleaved A/B against the iteration-1 commit, `-count=5`, conc 8 on 10 cores:

| Leaf | Before (parallel) | Now (parallel) | Now (serial) |
|---|---|---|---|
| project | 19.60 ms | 19.16 ms (~) | 18.14 ms |
| aggregate | 9.13 ms | 8.46 ms (−7.3 %) | 8.03 ms |

The parallel arm is still about 5.5 % slower than serial at conc 8; conc 1 and conc 64
are unchanged. Some leaves still complete a full collection, because their peers had not
all registered by the first check.

At GOMAXPROCS=1 the unlabelled projection's +8.9 % was profiled and not changed: the
leaf's own call sites cost nothing measurable, and the whole difference is a store into
the result drain's slab (`Result.materialize`), which both arms execute identically,
with equal allocation and the same number of GC cycles.

