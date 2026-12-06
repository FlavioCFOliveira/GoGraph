# COUNT subquery in projection position: per-outer-row drive (rmp #2616)

Date: 2026-12-02. Base: `ead19e53`. Host: Apple M4 (10 cores), darwin/arm64,
go1.27.4. Load average 3.3–4.5 during the run.

## Change measured

`cypher/subquery_eval.go`: a compiled subquery pipeline is re-seeded and re-initialised per
outer row and is no longer closed after each drive; the seed row is one buffer per pipeline,
rewritten in place. Before, every drive allocated a seed row and closed the pipeline, and the
close dropped the operators' reusable buffers, which the next `Init` grew again.

## Method

* Benchmark: `BenchmarkSubqueryProjection` (`cypher/subquery_projection_bench_test.go`). The
  fixture is a chain of `:Person` nodes with an integer `age`, joined by `KNOWS`. Every
  iteration runs the query over a cached plan and checks `sum(c)`.
  * `count_subquery`: `MATCH (n:Person) RETURN COUNT { MATCH (n)-[:KNOWS]->(m:Person) WHERE m.age >= 0 } AS c`
  * `optional_match` (reference spelling of the same answer):
    `MATCH (n:Person) OPTIONAL MATCH (n)-[:KNOWS]->(m:Person) WHERE m.age >= 0 RETURN count(m) AS c`
  * `rows=1`: one `:Person` node; `rows=200`: 201 nodes, 200 `KNOWS` edges.
* Two test binaries built with `go test -c`: `old` from `ead19e53` (the benchmark file copied
  in), `new` from the working tree. No `-race`, no tags.
* Five rounds, `old` and `new` interleaved per round, `-test.count=1 -test.benchtime=1s
  -test.benchmem`, `GOGRAPH_FSYNC_LATENCY=off`, `TMPDIR` on the RAM drive. Compared with
  `benchstat`.

## Result

| arm | sec/op old → new | allocs/op old → new | B/op old → new |
|---|---|---|---|
| `count_subquery/rows=200` | 111.8 µs → 102.3 µs, **−8.51%** (p=0.008) | 2584 → 1979, **−23.41%** (p=0.008) | 138.4 KiB → 110.3 KiB, −20.35% |
| `count_subquery/rows=1` | 5.371 µs → 5.258 µs, ~ (p=0.198) | 112 → 103, −8.04% (p=0.008) | 10.78 KiB → 10.45 KiB, −3.04% |
| `optional_match/rows=200` | 44.79 µs → 46.00 µs, ~ (p=0.056) | 514 → 512 | 12.34 KiB → 12.35 KiB |
| `optional_match/rows=1` | 4.056 µs → 4.135 µs, ~ (p=0.310) | 67 → 65 | 7.742 KiB → 7.750 KiB |

The 200-row arm falls in time and allocations; the 1-row arm does not regress. The
`optional_match` arms do not run the changed code; their allocation deltas of −2 come from the
read-build change measured under rmp #3098 in the same binary.

## What remains

The subquery arm is still 2.2x the `optional_match` arm at 200 rows. A differential
measurement at base attributes about 2.9 allocations and 210 ns per outer row to the OUTER side:
the subquery expression disables the scalar-use analysis, so the correlated node is materialised
as a full `NodeValue` and then downgraded back to its id for the seed row. Neither that, nor
lifting a projection-position subquery into an Apply-family operator (as a WHERE-position
`EXISTS` already is lifted into `SemiApply`), is part of this change.
