# Peak-over-steady memory during node growth (rmp #2407)

Date: 2026-11-23. Code measured: HEAD `2d2a6614` (scratch copy), go1.27.4, darwin/arm64, Apple
M4 (10 cores), 32 GiB, GOGC=100, no GOMEMLIMIT unless stated. Companion spike:
`docs/design-node-record-2026-11.md` (rmp #2405). Raw output and harness:
`node-growth-peak-2026-11-23-raw/` (`proto2405_test.go.txt`, test `TestProto2407_Peak`).

## Permanent benchmark

The real-lpg measurement is committed as `BenchmarkNodeGrowthPeak` in `bench/nodegrowth/`. It
uses the workload and sampling method below and reports `peak/steady`, `peak-MiB`, `steady-MiB`
and `live-MiB` through `b.ReportMetric`. It does not carry the replica stores or the `ru_maxrss`
cross-check. Without the soak layer, `-bench` runs only the 250,000-node size. The command that
reproduces the real-lpg table (one process per size and run):

```sh
for n in 250000 1000000 4000000; do for r in 1 2; do
  SOAK_FULL=1 go test -run='^$' -bench="BenchmarkNodeGrowthPeak/n=${n}\$" \
    -benchtime=1x -count=1 ./bench/nodegrowth/
done; done
```

First run of that command (2026-11-23, same machine, load average up to 6.6), peak/steady:
250k **1.252 / 1.227**, 1M **1.255 / 1.260**, 4M **1.334 / 1.204**. Live heap matched the table
below (77.7 / 312.5 / 1240 MiB).

## Verdict

**For a monotonic node load, peak resident memory is 1.19–1.33× the steady state at every size
from 250k to 6M nodes.** The ratio is bounded and does not grow with population. Peak is
1.4–1.7× the live heap, below the 2× bound that GOGC=100 implies.

The premise that "64 shard maps rehash together" is **refuted** on go1.27. Swiss maps grow table
by table: tables are capped at 1024 slots and split individually (GOROOT `src/internal/runtime/
maps/table.go:20`, `:1208-1239`). The map-based stores sit only about 0.05–0.10 above a store that
never rehashes. The dominant term is the GC pacer, so **GOMEMLIMIT is the effective control**.

## Method

* **Workload.** Real `lpg.Graph[string, float64]`. For i in [0, N): key `__cx_<hex i>`, then
  `SetNodeLabel(k, "P1")` and `SetNodeProperty(k, "sid", StringValue("p%08d"))`. One process per
  run, two runs per cell.
* **Sampling.** Every **5,000 nodes**, `runtime/metrics.Read` of
  `/memory/classes/total:bytes − /memory/classes/heap/released:bytes`. This is the runtime's
  resident estimate: everything mapped minus what has been returned to the OS. It is
  allocation-free and does not stop the world. **Peak** is the maximum sample.
* **Steady.** The same metric after the load, then 2×`runtime.GC()` and `debug.FreeOSMemory()`.
  **Live** is the `HeapAlloc` delta after 2×GC.
* **OS cross-check.** `getrusage` `ru_maxrss` (bytes on darwin) at the end. maxrss tracks the
  sampled peak within about 10 MiB with default GC, which shows that the 5,000-node granularity
  does not miss the peak.
* **Replica stores** (the #2405 prototypes plus the real Mapper) isolate the attribute
  store's own contribution.

## Results: real lpg, default runtime settings

| N | peak (MiB) | steady (MiB) | live (MiB) | **peak / steady** | peak / live | maxrss / steady | GC cycles | load time |
|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| 250,000 | 122.9 / 125.2 | 99.6 / 100.3 | 77.7 | **1.234 / 1.248** | 1.58 / 1.61 | 1.33 / 1.34 | 17 | 0.26 s |
| 1,000,000 | 485.9 / 469.1 | 377.8 / 374.7 | 312.5 | **1.286 / 1.252** | 1.56 / 1.50 | 1.31 / 1.28 | 23 | 1.2 s |
| 4,000,000 | 1727.3 / 1813.3 | 1447.6 / 1447.3 | 1240.2 | **1.193 / 1.253** | 1.39 / 1.46 | 1.20 / 1.26 | 29 | 5.0 s |

Sizes off the 4× ladder (to vary the swiss-map load phase): 1.9M **1.258 / 1.293**; 3M
**1.290 / 1.330**; 6M **1.221 / 1.328** (6M peak 1991–2167 MiB, live 1328 MiB).

Cumulative allocation during the load is 3.0–3.2× live. That is the churn the pacer has to
collect.

## Results: attribute-store replicas (attribute store + real Mapper)

| Store | peak/steady 250k | 1M | 4M | peak at 4M (MiB) | alloc/live |
|---|---:|---:|---:|---:|---:|
| cur (today's two maps) | 1.20–1.23 | 1.17–1.21 | 1.18–1.21 | 1623–1667 | 2.03–2.17 |
| (a) merged map | 1.19–1.20 | 1.21–1.26 | 1.12–1.14 | 1392–1415 | 2.07–2.19 |
| (b) dense record array | 1.07–1.08 | 1.13–1.16 | 1.11–1.14 | 889–901 | 1.64–1.88 |
| (b′) compact record array | 1.11–1.17 | 1.15–1.17 | 1.12–1.15 | 749–777 | 1.81–2.08 |

A store that never rehashes lowers the ratio by only about 0.05–0.10. It halves the absolute peak
because it halves the steady state.

## Mitigation options, measured

4M-node real-lpg load, two runs each. Read path: `BenchmarkProto2405_Read` (hasLabel + getProp
over 1 Mi random ids), benchstat, count=6.

| Option | Peak at 4M (MiB) | peak/steady | Load time | Read ns G1 / G8 / G64 (vs cur 204.5 / 49.8 / 41.5) |
|---|---:|---:|---:|---|
| none (default) | 1727–1813 | 1.19–1.25 | 5.0 s | — |
| **GOMEMLIMIT = 1.2× live** (1500 MiB) | **1500–1507** (−13 to −17%) | 1.04 | 5.06 s (≈) | +1.9% / +6.4% / +14.1% (p=0.002)¹ |
| GOMEMLIMIT = 1.05× live (1300 MiB) | 1390–1405 | 1.003 | 6.3 s (**+25%**) | not run (expected worse than the row above; inferred) |
| GOMEMLIMIT 1500 MiB + GOGC=off | 1513 | 1.03 | 5.04 s | not run |
| GOGC=50 | 1576–1591 (−10%) | 1.12–1.14 | 5.1 s (+1.5%) | not run |
| Pre-size each shard map to N/256 (replica) | 1560–1565 (−5%) | 1.10–1.13 | −14% (replica) | 205.0 / 49.9 / 42.5 — no change (p=0.97 / 0.73 / 0.49) |
| #2405 compact record (replica) | **749–777** (−54%) | 1.12–1.15 | −51% (replica) | −28% / −38% / −45% (faster) |

¹ The limit was set at 350 MiB, about 1.2× the read-benchmark process's 289 MB live heap. Each
read allocates one boxed `PropertyValue`, so a binding limit adds GC work under read load. A
limit with generous headroom does not bind and costs nothing.

## Proposal (for the user's decision)

The ratio is bounded at about 1.2–1.3. The 2026-08-11 OOM is not a node-rehash effect: it was a
relationship load with a 3.2×+ churn and no GOMEMLIMIT. The recommendation is therefore to
**document, not mitigate in the data structure**:

1. **Document** in the `lpg.Graph` and `store.DB` godoc, and in the operator documentation, that
   peak resident memory during a node load is up to about 1.35× the steady state and up to about
   1.7× the live heap under GOGC=100 (this measurement). Also document that a memory-capped
   deployment **must** set GOMEMLIMIT, with headroom of at least 1.2× live. At that headroom the
   measured peak dropped 13–17% with no write-time cost. The read-path cost of +2/+6/+14% at
   G1/G8/G64 appears only when the limit binds. A Go library cannot set GOMEMLIMIT for its
   embedder; `ggserver` can set it as an example.
2. **Do not pre-size or stagger the shard maps.** Pre-sizing buys only about 5% of peak, needs N
   in advance, and wastes memory when N is wrong. Staggering has nothing to act on, because swiss
   tables already split one at a time.
3. If #2405's compact record is adopted, the absolute peak halves (−54% at 4M) through the
   steady state, and node growth no longer rehashes the attribute store at all. The Mapper's
   forward map still does.

## Not verified

* darwin/arm64 only. The 2026-08-11 OOM ran in a Linux container, and container RSS was not
  measured here.
* The read cost of GOMEMLIMIT was measured at one headroom only (1.2× live).
* The relationship-load transient behind the original OOM is out of this task's scope and was
  not measured.
