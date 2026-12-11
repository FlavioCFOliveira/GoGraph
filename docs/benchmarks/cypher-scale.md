# Cypher Engine Benchmarks — 120k-node scale

Companion to [`cypher.md`](cypher.md) (the 1 000-node IC1–IC14 suite). That
suite is too small to expose the Cypher scan/project/expand path's
per-scanned-entity allocation cost, so no benchmark in the guard set operated
above roughly 1 000 nodes — the 2026-07-02 production-readiness audit
(finding P3) flagged this as a coverage gap, since the audit's own
100 000-node ad hoc profiling harness (findings P1 and P2) had no permanent
regression gate. `bench/cypher_scale` closes that gap: seven benchmarks, each
running against a shared 120 000-node graph. This page reports the three
read shapes of the original gate (`CountAllPersons`, `FilterProject`,
`Expand1Hop`); the package also holds `ReturnWholeNode`,
`ReturnWholeNodeLimited`, `Expand1HopSelective_Warm` and
`Expand1HopSelective_Cold`, which are not baselined here.

## Environment

| Key         | Value                                                              |
|-------------|---------------------------------------------------------------------|
| Platform    | darwin/arm64                                                        |
| CPU         | Apple M4 (4 performance, 6 efficiency cores)                        |
| Go version  | go1.27.4                                                            |
| Commit      | `4766c88d` (sprint 377, task #2069)                                 |
| Run command | `gograph-bench micro -n 6 -pkgs ./bench/cypher_scale/,./bench/mtaudit/ -bench '^Benchmark(CountAllPersons\|FilterProject\|Expand1Hop\|EngReadProject\|EngReadProjectLarge)$' -data <ram drive> -out <dir>` |
| Sampling    | 6 independent processes, one `-test.count=1` run each, default `-test.benchtime`; `GOMAXPROCS=10 GOGC=100 GOMEMLIMIT=off`, `GOGRAPH_FSYNC_LATENCY=off` |
| Host load   | 1-minute load average 3.2 before the first process, 9.0 after the last (other work ran on the host) |

The previous baseline (sprint 262, task #1860, go1.26.4, `go test -count=5` in one
process) predates the columnar value model; its numbers are kept in
[Previous baseline](#previous-baseline-pre-columnar) for comparison.

## Seed Graph

120 000 `:Person` nodes, each with a `firstName` (string) and `age` (integer,
`18 + i%65`, i.e. uniformly spread across `[18, 82]`) property. Each node has
8 outgoing `:KNOWS` edges to a deterministic pseudo-random spread of other
nodes (`(i + k*104729) % 120000` for `k` in `1..8`), for 960 000 directed
edges total. The graph is built once, on first use by a benchmark, and shared
read-only across every benchmark. A short-layer smoke test
(`TestCypherScale_QueriesRun`) verifies the query shapes on every `go test`
run, independent of `-bench`, against a 6 000-node graph built by the same
code; `TestCypherScale_QueriesRunAtBenchmarkSize` (soak layer) verifies them
against the 120 000-node graph itself.

## Query Shapes

| Benchmark             | Query                                                              | Shape                                    |
|------------------------|---------------------------------------------------------------------|-------------------------------------------|
| `BenchmarkCountAllPersons` | `MATCH (p:Person) RETURN count(p) AS c`                          | Pure label scan + aggregate               |
| `BenchmarkFilterProject`   | `MATCH (p:Person) WHERE p.age > 47 RETURN p.firstName, p.age`    | Scan + property filter + 2-column project |
| `BenchmarkExpand1Hop`      | `MATCH (a:Person)-[:KNOWS]->(b:Person) RETURN a.firstName, b.age` | Scan + type-filtered 1-hop expand + project (960 000 result rows) |

## Raw Benchmark Output

One line per benchmark per process (`samples.txt` of the run above):

```
goos: darwin
goarch: arm64
pkg: github.com/FlavioCFOliveira/GoGraph/bench/cypher_scale
cpu: Apple M4
BenchmarkCountAllPersons-10	958382	1232 ns/op	2248 B/op	17 allocs/op
BenchmarkFilterProject-10	56	20893986 ns/op	7642416 B/op	95 allocs/op
BenchmarkExpand1Hop-10	2	502593938 ns/op	166132384 B/op	60927 allocs/op
BenchmarkCountAllPersons-10	978705	1210 ns/op	2248 B/op	17 allocs/op
BenchmarkFilterProject-10	48	21203923 ns/op	7643210 B/op	96 allocs/op
BenchmarkExpand1Hop-10	2	639634104 ns/op	166132384 B/op	60927 allocs/op
BenchmarkCountAllPersons-10	775380	1478 ns/op	2248 B/op	17 allocs/op
BenchmarkFilterProject-10	31	34942235 ns/op	7643925 B/op	102 allocs/op
BenchmarkExpand1Hop-10	2	653005333 ns/op	166132360 B/op	60927 allocs/op
BenchmarkCountAllPersons-10	996884	1217 ns/op	2248 B/op	17 allocs/op
BenchmarkFilterProject-10	54	21344839 ns/op	7642468 B/op	95 allocs/op
BenchmarkExpand1Hop-10	3	442298486 ns/op	153008658 B/op	40671 allocs/op
BenchmarkCountAllPersons-10	974602	1223 ns/op	2248 B/op	17 allocs/op
BenchmarkFilterProject-10	52	19617116 ns/op	7642464 B/op	95 allocs/op
BenchmarkExpand1Hop-10	3	438435431 ns/op	153008658 B/op	40671 allocs/op
BenchmarkCountAllPersons-10	976412	1239 ns/op	2248 B/op	17 allocs/op
BenchmarkFilterProject-10	56	31831448 ns/op	7643026 B/op	95 allocs/op
BenchmarkExpand1Hop-10	2	676550958 ns/op	166132384 B/op	60927 allocs/op
```

### benchstat summary

```
                   │ samples.txt  │
                   │    sec/op    │
CountAllPersons-10   1.228µ ± 20%
FilterProject-10     21.27m ± 64%
Expand1Hop-10        571.1m ± 23%
geomean              2.462m

                   │ samples.txt  │
                   │     B/op     │
CountAllPersons-10   2.195Ki ± 0%
FilterProject-10     7.289Mi ± 0%
Expand1Hop-10        158.4Mi ± 8%
geomean              1.353Mi

                   │ samples.txt  │
                   │  allocs/op   │
CountAllPersons-10    17.00 ±  0%
FilterProject-10      95.00 ±  7%
Expand1Hop-10        60.93k ± 33%
geomean               461.7
```

## Reading these numbers

- **Allocations are the stable signal of this baseline.** The time intervals
  (± 20 % to ± 64 %) reflect the host load recorded above; compare timings
  only against a run on a quiet host, with `gograph-bench micro -base-src
  -cand-src`.
- **`CountAllPersons`**: 17 allocs/op on a 120 000-node scan, against
  119 807 in the previous baseline: allocations no longer grow with the number
  of scanned nodes.
- **`FilterProject`**: 95–102 allocs/op, against 184 479–184 480: allocations
  no longer grow with scanned nodes or matching rows.
- **`Expand1Hop`**: two allocation levels across processes, 60 927 allocs/op
  (166.1 MB/op) in processes that ran `b.N = 2` and 40 671 allocs/op
  (153.0 MB/op) in processes that ran `b.N = 3`, against about 6.00 M allocs/op
  in the previous baseline for 960 000 result rows. The per-op figure depends on
  `b.N`, so part of the remaining allocation is not per iteration; the 1-second
  default `benchtime` runs this benchmark only two or three times per process.

## Previous baseline (pre-columnar)

Sprint 262, task #1860, go1.26.4, `go test -bench=. -benchmem -count=5` in one
process:

| Benchmark         | sec/op | B/op     | allocs/op |
|-------------------|--------|----------|-----------|
| `CountAllPersons` | 3.246m | 947.8Ki  | 119.8k    |
| `FilterProject`   | 54.93m | 12.67Mi  | 184.5k    |
| `Expand1Hop`      | 1.443  | 379.1Mi  | 6.004M    |
