# Plan-cache literal extraction: before and after (2026-12-03)

This page records the AC4 measurement for rmp #2399. It compares base `77051b9e`, which has no integer extraction, with the build that implements `docs/design-plan-cache-literal-extraction.md`. It follows up `plan-cache-literal-miss-2026-08-10.md`, which measured a miss at 1.61× the latency of a hit.

## Method

* **One harness for both builds.** `cypher/plan_cache_literal_bench_test.go` uses only the public API. The base tree was extracted from `77051b9e` with `git archive`, outside the repository, and the **identical** bench file was copied into it. The two test binaries differ only in the engine.
* **Interleaved.** There were 3 rounds, each running the base binary and then the new one, with `-test.count=5` per binary per round. That gives n = 15 per arm and build.
* **Environment.** `GOGRAPH_FSYNC_LATENCY=off`. Apple M4 (10 cores), `darwin/arm64`. The work is CPU-bound and creates no data files.
* **Raw output:** `/Volumes/DataAUX/cache/u27/{base,new,benchstat}.txt`. The script that ran it is `/Volumes/DataAUX/cache/u27/bench.sh`.

| Arm | Query | Distinct texts | Base | New |
|---|---|---:|---|---|
| `Hit_Parameterised` | `MATCH (n:Account {id: $id}) RETURN n.id` | 1 | hit | hit |
| `Miss_InlinedLiteral` | `MATCH (n:Account {id: i%64}) WHERE n.id <> 64+i RETURN n.id` | 2048 | **miss** | **hit** (one shared entry) |
| `Miss_InlinedLiteralComment` | `MATCH (n:Account {id: i%64}) RETURN n.id /*i*/` | 2048 | miss | miss (a comment is part of the key) |
| `Miss_InlinedLiteralNoComment` | `MATCH (n:Account {id: i}) RETURN n.id` | 64 | hit | hit |

`TestPlanCacheLiteralArmsAreValid` asserts that every arm returns the same single row, and that the miss arm has more distinct texts than the 1024-entry cache holds. `TestPlanCacheLiteralMissArmSharesOneEntry` asserts that the miss arm's 2048 texts share **one** entry with extraction on and are separate keys without it.

## Result (`benchstat base.txt new.txt`)

| Arm | sec/op base → new | B/op base → new | allocs/op base → new |
|---|---|---|---|
| Hit_Parameterised | 19.80 µs → 19.80 µs (~, p=0.713) | 12.43 Ki → 12.43 Ki (~) | 90 → 90 (~) |
| **Miss_InlinedLiteral** | **43.88 µs → 21.95 µs (−49.97%)** | **36.07 Ki → 14.12 Ki (−60.86%)** | **508 → 118 (−76.77%)** |
| Miss_InlinedLiteralComment | 36.99 µs → 39.56 µs (+6.96%) | 29.02 Ki → 30.43 Ki (+4.83%) | 383 → 405 (+5.74%) |
| Miss_InlinedLiteralNoComment | 19.84 µs → 20.14 µs (+1.54%) | 12.10 Ki → 12.55 Ki (+3.75%) | 88 → 93 (+5.68%) |

Every change shown except the parameterised arm has p=0.000 with n=15.

## Reading

* **The penalty is removed for the affected workload.** In base, the 2048-text inlined-literal arm cost **2.22×** the parameterised hit (43.88 / 19.80 µs). With extraction it costs **1.11×** (21.95 / 19.80 µs). The remaining difference is the arm's own extra `WHERE n.id <> …` predicate, plus the per-execution scan and parameter merge. Allocations fall from 508 to 118, against 90 for the hit.
* **Cost on a hit that carries literals: +0.30 µs and +5 allocations** (the `NoComment` control). This is the scan, the extracted-value list and the merged parameter map, paid on every execution of a statement that contains a hoistable literal. It is the ~330 ns scan cost the design anticipated (§6).
* **No cost on a fully parameterised statement.** A text with no quote and no digit takes the fast reject without allocating, and the parameterised hit is unchanged.
* **Cost on a genuine miss: +2.6 µs (+6.96%) and +22 allocations** (the `Comment` arm). This is the scan plus the once-per-shape AST gate. A miss still compiles the whole statement, so the gate adds about 7% to a cost that extraction now avoids for every literal-only variant.

## Reproduce

```bash
git archive 77051b9e | tar -x -C <base-dir>
cp cypher/plan_cache_literal_bench_test.go <base-dir>/cypher/
(cd <base-dir> && go test -c -o <out>/base.test ./cypher/)
go test -c -o <out>/new.test ./cypher/
GOGRAPH_FSYNC_LATENCY=off <out>/{base,new}.test -test.run='^$' \
  -test.bench='^BenchmarkPlanCache(Hit_Parameterised|Miss_InlinedLiteral|Miss_InlinedLiteralComment|Miss_InlinedLiteralNoComment)$' \
  -test.benchmem -test.count=5      # alternate base and new, three rounds
benchstat base.txt new.txt
```
