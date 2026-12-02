# Anchor swap for an anonymous pattern head (rmp #2604)

Date: 2026-12-02. Base: `e45a72fc`. Host: Apple M4 (10 cores), darwin/arm64.

## Change measured

`cypher/anchor_swap_plan.go`: the anchor swap fires again for a single-edge pattern whose
head is anonymous, such as `MATCH (:Hub)-[:R]->(b:Leaf) RETURN count(*)`. rmp #2603 declined
it, because the mirror re-checked the head's label through an empty name and dropped every
row. The candidate collector now mints the name the mirror binds the head under (`__anon_N`,
absent from the plan's namespace).

## Method

* Benchmark: `BenchmarkAnchorSwapAnonymousHead`
  (`cypher/anchor_swap_anonymous_bench_test.go`, new; copied into the base tree). Fixture: one
  `:Hub` whose `R` degree is 1601 or 40000, all but one edge to `:Other` nodes, and 50 `:Leaf`
  nodes of which one touches the hub. Arms: `named` (`MATCH (a:Hub)…(b:Leaf) RETURN count(*)`)
  and `anonymous` (`MATCH (:Hub)…(b:Leaf) RETURN count(*)`), OUT-ward (written `<-[:R]-`) and
  IN-ward (written `-[:R]->`). Every iteration checks that the count is 1.
* Two test binaries built with `go test -c`: `old` from `e45a72fc` (extracted with
  `git archive`), `new` from the working tree. No `-race`, no tags.
* Five rounds, `old` and `new` interleaved per round, `-test.count=1 -test.benchtime=1s
  -test.benchmem`, `GOGRAPH_FSYNC_LATENCY=off`, `TMPDIR` on the RAM drive. Compared with
  `benchstat`. Raw output: `/Volumes/DataAUX/cache/u23/as-{old,new,benchstat}.txt`.

## Result: anonymous arm, old → new

| arm | sec/op | allocs/op | B/op |
|---|---|---|---|
| outward, degree 1601 | 51.04 µs → 4.504 µs, −91.18% | 46 → 63 | 165.6 KiB → 7.15 KiB |
| inward, degree 1601 | 47.83 µs → 4.521 µs, −90.55% | 46 → 63 | 165.6 KiB → 7.15 KiB |
| outward, degree 40000 | 1181 µs → 4.480 µs, −99.62% | 46 → 63 | 165.6 KiB → 7.15 KiB |
| inward, degree 40000 | 1067 µs → 4.399 µs, −99.59% | 46 → 63 | 165.6 KiB → 7.15 KiB |

All p=0.008. The allocation count rises because the written order ran as one columnar
expansion over the hub, which allocates few, large objects; the swapped plan is the named
spelling's row plan.

## Result: anonymous against named, new build

| shape | named sec/op | anonymous sec/op | p | allocs/op |
|---|---|---|---|---|
| outward, degree 1601 | 4.498 µs | 4.504 µs | 1.000 | 63 = 63 |
| inward, degree 1601 | 4.502 µs | 4.521 µs | 0.421 | 63 = 63 |
| outward, degree 40000 | 4.530 µs | 4.480 µs | 0.222 | 63 = 63 |
| inward, degree 40000 | 4.421 µs | 4.399 µs | 0.333 | 63 = 63 |

The anonymous spelling is within noise of the named one at both degrees and flat in the hub
degree. The named arm itself fell 66 → 63 allocs/op and −3.2% B/op against the base; that comes
from the same batch's removal of the read-path allocations a CALL-subquery builder closure had
introduced (`cypher/call_subquery_build.go`).
