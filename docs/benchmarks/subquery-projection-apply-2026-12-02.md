# COUNT subquery in projection position: Apply lift and scalar-use analysis (rmp #3197, #3198)

Date: 2026-12-02. Base: `df6267a1`. Host: Apple M4 (10 cores), darwin/arm64.

## Changes measured

* rmp #3197: a projection item that is a whole `COUNT { }` / `EXISTS { }` is planned as an
  Apply (`subqueryApply`, `cypher/subquery_apply.go`) that seeds the compiled inner pipeline
  from the outer row and appends the value as a column. Before, the item was evaluated per
  outer row by the expression evaluator.
* rmp #3198: `analyseNodeScalarUse` analyses a subquery body instead of bailing, so a node read
  by the body only for its identity binds its raw id instead of a fully loaded node.

The benchmark query is lifted by #3197, so its row never reaches the expression evaluator. The
numbers below are the combined effect and are carried by the lift; #3198 acts on the
occurrences the lift declines (nested occurrences, WHERE predicates, aggregation arguments).

## Method

* Benchmark: `BenchmarkSubqueryProjection` (`cypher/subquery_projection_bench_test.go`),
  unchanged. Arms: `count_subquery` (`MATCH (n:Person) RETURN COUNT { MATCH (n)-[:KNOWS]->(m:Person) WHERE m.age >= 0 } AS c`)
  and the `optional_match` control, at 1 and 200 rows.
* Two test binaries built with `go test -c`: `old` from `df6267a1` (extracted with
  `git archive`), `new` from the working tree. No `-race`, no tags.
* Five rounds, `old` and `new` interleaved per round, `-test.count=1 -test.benchtime=1s
  -test.benchmem`, `GOGRAPH_FSYNC_LATENCY=off`, `TMPDIR` on the RAM drive. Compared with
  `benchstat`. Raw output: `/Volumes/DataAUX/cache/u23/{old,new,benchstat}.txt`.

## Result

| arm | sec/op old → new | allocs/op old → new | B/op old → new |
|---|---|---|---|
| `count_subquery/rows=200` | 103.89 µs → 56.10 µs, **−46.01%** (p=0.008) | 1986 → 571, **−71.25%** (p=0.008) | 111.01 KiB → 25.68 KiB, −76.87% |
| `count_subquery/rows=1` | 5.496 µs → 5.216 µs, −5.09% (p=0.008) | 110 → 109, −0.91% (p=0.008) | 11.19 KiB → 10.92 KiB, −2.37% |
| `optional_match/rows=200` | 46.43 µs → 46.36 µs, ~ (p=1.000) | 516 → 516 | 12.79 KiB → 12.79 KiB |
| `optional_match/rows=1` | 4.375 µs → 4.358 µs, ~ (p=0.198) | 69 → 69 | 8.188 KiB → 8.188 KiB |

The subquery arm at 200 rows is now 1.21x the `optional_match` arm, down from 2.24x. The
control arms do not run the changed code and are flat.
