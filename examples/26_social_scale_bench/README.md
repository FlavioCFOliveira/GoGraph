# Example 26 — Social-network scale benchmark

## What it demonstrates

Building a large labelled property graph that models a social network and
measuring **query performance** and **resource consumption** over it: the
example reports build throughput, Go heap footprint, and the latency of a
broad battery of representative Cypher queries. The battery spans three
groups:

- **Counts and traversal** — label-scan counts, relationship counts, the
  always-filled date-coverage counts, a friend-of-friend traversal, and a
  trending-articles grouped aggregation.
- **Analytical aggregation and subqueries** — the friend out-degree
  distribution via `min` / `max` / `avg` and `percentileCont` (median); an
  `EXISTS { }` / `NOT EXISTS { }` subquery split; a `CASE` bucketing
  projection; a `UNION ALL` of two label-count streams; an `UNWIND $ids`
  batch point-read; and `id()` / `elementId()` on a matched node.
- **Temporal functions** — `date()` / `datetime()` constructors, the
  `duration.between` family (`duration.inDays` / `inSeconds`) with duration
  component access, `Date − Duration` arithmetic, and `date.truncate` — all
  anchored to a **fixed reference date** so the results stay deterministic.
- **Planner statistics and cardinality estimates** — after building the graph
  it calls `Engine.RefreshStatistics` (the single, caller-driven statistics
  rebuild) and then prints the `EXPLAIN` plan of three representative queries,
  each operator annotated with its estimated row count and **provenance** —
  `exact` (a maintained count), `heuristic` (the `1/NDV` distribution average),
  or `stats` (an equi-depth histogram estimate with its certified error). It
  closes with the statistics-health telemetry: the tracked-`(label, property)`-
  pair count, the refresh latency, and the **estimate-vs-actual** accuracy of
  both an exact label scan and the approximate range.
- **Columnar execution and its allocation win** — three analytic queries that
  each engage one of the engine's columnar (chunk-at-a-time) physical operators
  — a `GROUP BY` aggregation, a filter-over-traversal, and a disconnected
  equi-join — measured against a result-identical row-at-a-time baseline so the
  **de-boxing allocation win** each delivers is observable. See
  [Columnar execution exercise](#columnar-execution-exercise-2121).
- **Automatic intra-query parallelism** — over a user population large enough to
  cross the parallel-scan threshold, a whole-graph `min` / `max` aggregate is run
  on a parallel-configured engine and on a serial one, reporting the **speedup**
  after verifying the two results are bit-identical; and a `count(*)` over every
  node is served by the **`O(1)` count pushdown**, contrasted against the `O(N)`
  scan it replaces. The parallel win is idle-core-bound and reported as
  single-tenant telemetry. See
  [Intra-query parallelism exercise](#intra-query-parallelism-exercise-2122).

## Domain / scenario

A social network of `USER` and `ARTICLE` nodes:

```
(:USER    {id, name, country})         // id is a 24-char hex string, name is realistic
(:ARTICLE {id, title})                 // id is a 24-char hex string, title is realistic
(:USER)-[:FRIEND {since}]->(:USER)     // friends-min .. friends-max per user
(:USER)-[:LIKE   {when}]->(:ARTICLE)   // 0 .. likes-max per user
```

`FRIEND` is a directed out-edge: each user is given a random out-degree in
`[friends-min, friends-max]` to distinct other users (no self-loops, no
duplicate targets). `LIKE` is a directed out-edge to between zero and
`likes-max` distinct articles. The dataset is generated from a seeded RNG,
so its shape is reproducible for a fixed `-seed`; only the telemetry varies
between runs.

Each user also carries a low-cardinality categorical `country` — the group-by
key of the [columnar execution exercise](#columnar-execution-exercise-2121). It
is derived **deterministically from the user index**, never from the RNG, so it
adds a realistic analytics dimension without perturbing the seeded stream: every
degree, like, and date fact is byte-for-byte what it was before the dimension
existed.

Every relationship carries exactly one **mandatory date** property:
`FRIEND.since` records when the friendship was created and `LIKE.when`
records when the like happened, both always present. They are written with
`lpg.DateValue`, which stores a **native Cypher `Date`**: the storage tier
folds it into a compact **int32 epoch-day column** (~4 bytes/value) and the
engine reads it back as a `Date`, so range and `ORDER BY` predicates over
`since`/`when` behave as dates natively. (`lpg.TimeValue` is deliberately
**not** used here: the Cypher reader maps `PropTime` to null; and a plain
ISO-8601 string would read back as a `String` and cost a ~16-byte header
plus its backing text — that per-edge string cost is what `#1649` removed
by switching to `DateValue`.) The dates are drawn from the seeded RNG
anchored to a fixed reference date — never the wall clock — so they are
reproducible for a fixed `-seed`. The query battery includes two coverage
queries that count relationships whose date `IS NOT NULL`; they always
equal the total relationship counts, which is the always-filled invariant
the regression test asserts.

The graph lives on the paged engine's in-memory mode (`paged.OpenInMemory`: a
private temporary store with no fsync, removed when the graph closes, with a
256 MiB page cache) and is queried with a `cypher.Engine` over its
`*lpg.Graph` façade. Every `lpg.Graph` write of the build is one storage
transaction. The example deliberately does **not** exercise durability:
durably persisting hundreds of millions of edges is impractical for an example
and orthogonal to what this one measures (persistence is covered by examples
04, 17, 24 and 25).

> **Engine.** Every figure in this README was measured on the paged engine at
> the code of sprint 382 task 3527 (Apple M4, `go1.27.5`, `GOMAXPROCS=8`, store
> on an 8 GiB RAM drive). The graph's records live in the store's files and the
> off-heap page cache, so the run reports `# store.disk_bytes` and
> `# store.bytes_per_edge`; the Go heap holds only the engine's buffers, the
> per-transaction working memory and the query state.

## How to run

```sh
go run ./examples/26_social_scale_bench
```

With **no flags** the example builds **50,000 users**, **30,000 articles**,
**150–200 friends per user**, and **up to 300 likes per user** — about 80,000
nodes and **16.3 million edges** — and completes in about **sixteen minutes**
(954.3 s) using **0.62 GiB** of peak RSS, with a **4.08 GiB** paged store on
disk.

### What each scale costs

Measured on the reference machine (Apple M4, 10 cores, 32 GiB),
`-friends-min 150 -friends-max 200 -likes-max 300 -seed 1`, wall-clock and peak
RSS from `/usr/bin/time -l`, on the paged engine (`go1.27.5`, `GOMAXPROCS=8`,
store on an 8 GiB RAM drive, sprint 382 task 3527; host load average 5.6 at the
start and 3.3 at the end of the run, from a concurrent workload):

| `-users` | `-articles` | edges | wall-clock | peak RSS | store on disk |
|---:|---:|---:|---:|---:|---:|
| **50,000** (default) | **30,000** | **16.3 M** | **954.3 s** | **0.62 GiB** | **4.08 GiB** |

Other scales have not been measured on the paged engine. The million-user scale
was the default until rmp #2385 and was never run to completion on the retired
in-memory engine; at the default's 269.3 bytes of store per edge, its ~325 M
edges would need a store of roughly 82 GiB (an extrapolation, not a
measurement). It is one flag away:

```sh
go run ./examples/26_social_scale_bench -users 1000000
```

> **Where the time goes.** At the default, building the graph takes 666 s
> (24,406 edges/s, one autocommit transaction per edge) and the read battery
> takes 262 s of the 954. The build is bound by WAL volume: every edge logs both
> endpoint nodes' block-versioned adjacency and its undo image, so the bytes per
> edge grow with node degree (task 3525). The two typed relationship counts are
> 23.0 s and 7.1 s of the battery (rmp #2625). Wall-clock figures depend on host
> load; this run shared the machine with another workload (load average 3.3–5.6).
>
> **Build allocation (measured).** The build allocates **15.57 GiB** of Go heap
> in total (`# mem.total_alloc`): about **1,028 bytes per edge** over the
> 16,265,613 edges, with 535 garbage collections. Before task 3527 the same
> build allocated 191.73 GiB (~12,657 B/edge, 6,578 collections); see
> [Memory profile and optimizations](#memory-profile-and-optimizations). The
> live heap stays small (`# mem.heap_growth=30.48 MiB`), so what remains is
> short-lived allocation per autocommit transaction, not retained memory.

> **Memory shape.** On the paged engine the graph lives in the store's files and
> its 256 MiB off-heap page cache, not on the Go heap. At the default the store
> holds **269.3 bytes per edge** (`# store.bytes_per_edge`, 4.08 GiB on disk),
> each edge carrying its mandatory date property; after the build the Go heap
> holds **30.83 MiB** (`# mem.heap_alloc`) and the runtime **124.49 MiB**
> (`# mem.sys`), and peak RSS is 0.62 GiB.

### Progress output

Results go to **stdout** and phase progress to **stderr**, so a pipe capturing
results gets exactly the pinned facts while a reader watching the run can tell a
slow phase from a hung one:

```
[    0.0s] build: creating nodes and edges
[  666.5s] queries: running the read battery
[  928.0s] statistics: exercising the estimate providers
[  928.5s] csr-ordering: measuring the ordered neighbour runs
[  936.0s] done
```

At larger scales the build loops also report their own progress within a phase.

### Flags

| Flag | Default | Meaning |
|---|---|---|
| `-users` | `50000` | number of `USER` nodes |
| `-articles` | `30000` | number of `ARTICLE` nodes |
| `-friends-min` | `150` | minimum `FRIEND` out-degree per user |
| `-friends-max` | `200` | maximum `FRIEND` out-degree per user |
| `-likes-max` | `300` | maximum `LIKE` out-degree per user |
| `-seed` | `1` | RNG seed (fixes the deterministic data shape) |
| `-rel-types` | `true` | store explicit `FRIEND`/`LIKE` types. `false`: infer the type from endpoint labels and store no per-edge label |
| `-profile-dir` | `""` | if set, write `cpu.pprof` and `heap.pprof` here. Inspect with `go tool pprof -http=:0 <file>` |

## Expected output

Bare `key=value` lines carry **deterministic** facts (reproducible for a
fixed `-seed`); lines prefixed with `# ` carry **volatile telemetry**
(durations and heap figures that vary per run and per machine). The default
run (no flags) on the paged engine, as measured for the table above:

```
config.users=50000
config.articles=30000
config.friends=[150,200]
config.likes=[0,300]
config.seed=1
config.rel_types=true
nodes.users=50000
nodes.articles=30000
edges.friend=8754349
edges.like=7511264
# build.elapsed=11m6.447s
# build.node_rate=120 nodes/s
# build.edge_rate=24406 edges/s
# mem.heap_alloc=30.83 MiB
# mem.heap_growth=30.48 MiB
# mem.total_alloc=15.57 GiB
# mem.sys=124.49 MiB
# mem.num_gc=535
# store.disk_bytes=4.08 GiB
# store.bytes_per_edge=269.3
q.count_users=50000
# q.count_users.latency=1.08ms
q.count_articles=30000
# q.count_articles.latency=58µs
q.count_friend=8754349
# q.count_friend.latency=22.982123s
q.count_like=7511264
# q.count_like.latency=7.091276s
q.friend_since_filled=8754349
# q.friend_since_filled.latency=40.333402s
q.like_when_filled=7511264
# q.like_when_filled.latency=16.353547s
q.fof_reach=22258
# q.fof_reach.latency=372.958ms
q.top_articles.rows=10
# q.top_articles.latency=23.293522s
q.friend_degree.min=150
q.friend_degree.max=200
q.friend_degree.avg=175.0870
q.friend_degree.median=175.0000
# q.friend_degree.latency=21.302646s
q.users_with_like=49835
# q.users_with_like.latency=564.104ms
q.users_without_like=165
# q.users_without_like.latency=616.358ms
q.degree_band.high=16756
q.degree_band.low=16674
q.degree_band.mid=16570
# q.degree_band.latency=21.281581s
q.union.rows=2
q.union.users=50000
q.union.articles=30000
# q.union.latency=207.608ms
q.unwind_requested=8
q.unwind_matched=8
# q.unwind_batch.latency=273.456ms
q.sample_node_id=1
q.sample_element_id=1
# q.id_pair.latency=270.27ms
q.temporal.window_days=2192
# q.temporal.window_days.latency=193µs
q.temporal.dt_span_seconds=5400
# q.temporal.dt_span_seconds.latency=64µs
q.friend_age_days.min=0
q.friend_age_days.max=2192
# q.friend_age_days.latency=36.294137s
q.friend_recent_30d=123958
# q.friend_recent_30d.latency=35.14609s
q.friend_by_year.2019=1454669
q.friend_by_year.2020=1460610
q.friend_by_year.2021=1458802
q.friend_by_year.2022=1454561
q.friend_by_year.2023=1457702
q.friend_by_year.2024=1463931
q.friend_by_year.2025=4074
# q.friend_by_year.latency=35.137289s
# --- planner statistics & cardinality estimates (#2120) ---
# stats.tracked_pairs=5
# stats.refresh.latency=259.877ms
# stats.explain.label_scan:
#   ProduceResults
#   └─ Projection
#      └─ NodeByLabelScan [u:USER] (est. rows=50000, exact)
# stats.explain.equality_1_over_ndv:
#   ProduceResults
#   └─ Projection
#      └─ Selection (est. rows~20, heuristic)
#         └─ NodeByLabelScan [u:USER] (est. rows=50000, exact)
# stats.explain.range_histogram:
#   ProduceResults
#   └─ Projection
#      └─ Selection (est. rows~34875, stats, err=0.0039)
#         └─ NodeByLabelScan [u:USER] (est. rows=50000, exact)
# stats.label.est_rows=50000
# stats.label.actual_rows=50000
# stats.range.est_rows=34875
# stats.range.actual_rows=34875
# stats.range.abs_row_error=0

# --- CSR neighbour ordering (sprint 313) ---
# csr.build_elapsed=6.767s
csr.order=80000
csr.size=16265613
csr.runs_ordered=true
csr.arc_bytes=248.19 MiB
csr.arc_bytes_per_arc=16.0
# csr.bytes=248.80 MiB
# csr.bytes_per_arc=16.0
# csr.id_high_water=80094
csr.has_handles=true
degree.threshold=16
degree.sources=50000
degree.min=150
degree.max=500
degree.mean=325.31
degree.p50=325
degree.p99=484
degree.vertex_frac_above=100.00%
degree.edge_frac_above=100.00%
degree.cost_frac_above=100.00%
degree.measured=FRIEND+LIKE combined (a CSR run carries both types)
degree.expected_range=[150,500]
degree.distribution=BOUNDED, LIGHT-TAILED (not power-law)
# degree.shape: each user draws its FRIEND out-degree uniformly from
#   [150,200] and its LIKE out-degree uniformly from [0,300]. The SUM of two
#   uniforms is triangular, not uniform - but either way it is BOUNDED and
#   symmetric, so there is NO hub tail: max/p50 = 1.54x here, whereas the
#   power-law fixture of #2145 reached 65x (max 719 at p50 11).
# degree.caveat: this example shows the ordered path ENGAGING and NOT
#   REGRESSING. It CANNOT show a hub win - that is #2145's power-law
#   fixture. Above the threshold of 16 the ordered probe covers 100.00% of
#   scan cost here, but that 100% is NOT skew: it means every vertex is
#   the same size and all of them sit above the crossover. On a power law
#   the three fractions SPREAD (23.57% / 50.09% / 87.22%), and that
#   spread is what skew looks like.
hub.reverse_expand_rows=29418
# hub.reverse_expand_warm=409.681ms
# hub.reverse_expand_cold=323.239ms
# hub.cache_speedup=0.79x (cold is a fresh engine: empty plan cache;
#   warm reuses the battery's engine; both read the same page cache)
# csr.mem.heap_growth=248.52 MiB
# csr.mem.total_alloc=263.44 MiB
# csr.mem.num_gc=2
# --- columnar execution exercise (#2121) ---
# columnar.scale.users=1500
# columnar.scale.articles=200
# columnar.agg.groups=12
# columnar.agg.members_total=1500
# columnar.agg.col_engage=1
# columnar.agg.row_engage=0
# columnar.agg.col_mallocs=6133
# columnar.agg.row_mallocs=9172
# columnar.agg.col_bytes=179000
# columnar.agg.row_bytes=165944
# columnar.agg.malloc_ratio=1.50
# columnar.filter.rows=9010
# columnar.filter.col_batches=3
# columnar.filter.row_batches=0
# columnar.expand.col_engage=1
# columnar.expand.row_engage=0
# columnar.filter.col_mallocs=52909
# columnar.filter.row_mallocs=106016
# columnar.filter.col_bytes=1803112
# columnar.filter.row_bytes=2721896
# columnar.filter.malloc_ratio=2.00
# columnar.hashjoin.pairs=457
# columnar.hashjoin.col_engage=1
# columnar.hashjoin.nested_engage=0
# columnar.hashjoin.col_mallocs=115005
# columnar.hashjoin.nested_mallocs=13545985
# columnar.hashjoin.col_bytes=4780544
# columnar.hashjoin.nested_bytes=232858352
# columnar.hashjoin.malloc_ratio=117.79
# --- intra-query parallelism exercise (#2122) ---
# parallel.scale.nodes=60000
# parallel.scale.threshold=1024
# parallel.gomaxprocs=8
# parallel.min.value=0
# parallel.min.parallel_elapsed=3.594ms
# parallel.min.serial_elapsed=17.364ms
# parallel.min.speedup=4.83
# parallel.max.value=99997
# parallel.max.parallel_elapsed=3.592ms
# parallel.max.serial_elapsed=17.34ms
# parallel.max.speedup=4.83
# parallel.count.nodes=60000
# parallel.count.value=60000
# parallel.count.o1_elapsed=2.042µs
# parallel.count.scan_elapsed=17.23ms
# parallel.count.speedup=8437.8
# --- fused cyclic expand exercise (#2157) ---
# cyclic.friends=12
# cyclic.n4000.users=4000
cyclic.n4000.triangles=12000
cyclic.n4000.plans_agree=true
cyclic.n4000.fused_engaged=true
cyclic.n4000.twoexpand_engaged=false
cyclic.n4000.labelled_declines=true
cyclic.n4000.labelled_agrees=true
# cyclic.n4000.fused.latency=63.549ms
# cyclic.n4000.twoexpand.latency=265.549ms
# cyclic.n4000.labelled.latency=767.652ms
# cyclic.n4000.fused.alloc_bytes=1519544
# cyclic.n4000.twoexpand.alloc_bytes=12242664
# cyclic.n4000.speedup=4.18x
# cyclic.n4000.alloc_ratio=8.06x
# cyclic.n12000.users=12000
cyclic.n12000.triangles=36000
cyclic.n12000.plans_agree=true
cyclic.n12000.fused_engaged=true
cyclic.n12000.twoexpand_engaged=false
cyclic.n12000.labelled_declines=true
cyclic.n12000.labelled_agrees=true
# cyclic.n12000.fused.latency=192.332ms
# cyclic.n12000.twoexpand.latency=802.802ms
# cyclic.n12000.labelled.latency=2.253375s
# cyclic.n12000.fused.alloc_bytes=4197416
# cyclic.n12000.twoexpand.alloc_bytes=37077888
# cyclic.n12000.speedup=4.17x
# cyclic.n12000.alloc_ratio=8.83x
```

The `edges.*` totals depend on the seed; `q.count_friend` and `q.count_like`
always equal `edges.friend` and `edges.like`, and the date-coverage counts
`q.friend_since_filled` / `q.like_when_filled` equal them in turn (every
relationship's date is filled) — the core consistency and always-filled
invariants the regression test asserts. The added battery pins further
deterministic invariants:

- **Analytical (`#1971`).** `q.friend_degree.{min,max}` bracket the configured
  degree range and `q.friend_degree.{avg,median}` summarise the distribution;
  `q.users_with_like` + `q.users_without_like` = `nodes.users` (the
  `EXISTS { }` / `NOT EXISTS { }` split); the `q.degree_band.*` counts (bands
  are the equal-width tertiles of the degree range) sum to `nodes.users`;
  `q.union.{users,articles}` restate the label totals over two `UNION ALL`
  streams; `q.unwind_matched` = `q.unwind_requested` (every batched id is
  real); and `q.sample_element_id` is the decimal string form of the integer
  `q.sample_node_id` (`id()` is an Integer, `elementId()` a String — the id
  value itself is deterministic for the seed but implementation-defined).
- **Temporal (`#1972`).** `q.temporal.window_days=2192` and
  `q.temporal.dt_span_seconds=5400` are constructor sanity checks with known
  answers; `q.friend_age_days.{min,max}` span the whole edge-date window
  `[0, 2192]`; `q.friend_recent_30d` is the friendships dated within 30 days
  of the fixed reference date (`Date − Duration` arithmetic); and the
  `q.friend_by_year.*` buckets (`date.truncate('year', …)`) sum to
  `edges.friend`.
- **Planner statistics (`#2120`).** The `stats.*` block is telemetry (every
  line is `# `-prefixed), because it renders the planner's internal estimate
  model rather than a data-shape fact. `stats.tracked_pairs=5` is the schema's
  five `(label, property)` pairs — `(USER,id)`, `(USER,name)`, `(USER,country)`,
  `(ARTICLE,id)`, `(ARTICLE,title)`. The three `stats.explain.*` blocks show one estimate per
  provenance class: the label scan is `exact` (from the label index); the
  equality on the high-cardinality `name`, against a value the generator never
  produces, is the `1/NDV` `heuristic`; and the `name < 'M'` range is the
  equi-depth histogram estimate tagged `stats` with the certified absolute
  selectivity error `err=1/B ≈ 0.0039` (`B = 256` buckets, and Δ = 0 right after
  a rebuild). The accuracy pair confirms the tags: the label scan's estimate
  equals the real count exactly (`stats.label.est_rows` = `stats.label.actual_rows`),
  while the range estimate lands within the histogram's guarantee of the true
  count (`stats.range.abs_row_error` well under `users/B`). The estimates are
  **display-only** — they annotate `EXPLAIN` but never change which plan runs.
- **Columnar execution (`#2121`).** The `columnar.*` block reports, for each of
  the three columnar operators, the allocation profile of the columnar execution
  and of a result-identical row-mode baseline; `*.malloc_ratio` is
  `baseline / columnar`. `columnar.scale.*` is the bounded working set the
  exercise builds (never the full `-users` scale — see
  [Columnar execution exercise](#columnar-execution-exercise-2121)), so these
  figures are the same at any `-users`. `columnar.filter.col_batches > 0` with
  `columnar.filter.row_batches == 0` is the direct engagement proof: the engine
  drove its columnar-filter path for the columnar query and not for the
  `coalesce()` baseline.
- **Intra-query parallelism (`#2122`).** The `parallel.*` block is telemetry (every
  line is `# `-prefixed). `parallel.scale.nodes` is the fixed working set the
  exercise builds and `parallel.scale.threshold` the lowered
  `ParallelScanThreshold` above which the parallel path engages. `parallel.min` /
  `parallel.max` report the aggregate `value` — identical between the parallel and
  serial engine, or the exercise fails the run — with the parallel and serial
  wall-clocks and their `speedup`. `parallel.count.value` is the `O(1)` count
  pushdown result, equal to the population and to the `O(N)` scan it is contrasted
  with; `o1_elapsed` versus `scan_elapsed` makes the `O(1)` nature visible.

The `# `-prefixed figures (including all latencies and the whole `stats.*`,
`columnar.*`, and `parallel.*` blocks) are environment-dependent and are **not**
pinned by the test — except the statistics, columnar, and parallelism tests read the
deterministic values by name to assert the provenance tags, the tracked-pair count,
the estimate-vs-actual accuracy, the columnar engagement, the **direction** of each
allocation win, and — for the parallelism exercise — the result identity and the exact
population count (never a timing or the speedup, which are idle-core-bound).

## Columnar execution exercise (#2121)

The engine executes qualifying query shapes with **columnar (chunk-at-a-time)**
physical operators that carry values in typed, column-major chunks and evaluate
over them **unboxed**, instead of boxing every value into an `interface`-typed
row cell. This exercise drives three analytic queries that each engage one such
operator and measures the **allocation win** the de-boxing delivers, so the
example does not merely *use* the columnar path but produces evidence that it
engaged and that it allocates less.

**Scenario.** Realistic social-graph analytics: *how many members per country*,
*which relationships point at a destination in a given id range*, and *which
users share a display name* (a duplicate-account / homonym check).

**Objective.** Show, empirically, that each columnar operator returns a result
**identical** to the row-at-a-time path while allocating materially less — and
prove the columnar path actually engaged, rather than assuming it.

**Purpose.** Give the columnar operators a measurable, reproducible harness so a
regression that silently drops back to the boxed row path (or erodes the win)
is caught.

### The three queries

| Query | Cypher | Columnar operator engaged |
|---|---|---|
| Aggregation | `MATCH (u:USER) RETURN u.country, count(*) …` | columnar aggregation — hashes the grouping key **unboxed**, boxing it only once per distinct group (`#2049`/`#2104`) |
| Filter-over-traversal | `MATCH (u)-[r]->(p) WHERE p.id >= '8' RETURN p.id` | columnar `Expand` + `ColumnarFilter` — reads the far node's id and evaluates the predicate over the traversal output **unboxed** (`#2106`) |
| Disconnected equi-join | `MATCH (a:USER),(b:USER) WHERE a.name = b.name AND a.id < b.id RETURN count(*)` | columnar hash join — retains build-side rows in a **column-major** buffer instead of a per-row snapshot (`#2105`) |

The filter query's pattern is deliberately **bare** (no labels or relationship
types): a label or type on either endpoint inserts a `Selection` that breaks the
`scan → Expand → ColumnarFilter` chain, so the columnar path would not engage. A
label on the far node would still return the right answer via the boxed path —
which is exactly why the exercise verifies engagement rather than trusting it.

### How the win is measured

Each columnar query is paired with a **result-identical row-mode baseline** and
both allocation profiles are reported:

- the aggregation and filter baselines wrap the property in `coalesce(…)`, which
  is value-equivalent (the property is always present) but disqualifies the
  columnar pre-projection / predicate, forcing the boxed row path;
- the join baseline runs the identical query on an engine constructed with
  `EngineOptions{DisableHashJoin: true}`, i.e. the `O(V²)` nested-loop plan.

Each pair is asserted to return the **identical** result before its allocation
delta is reported, so a divergence fails loudly rather than flattering the win.
Allocations are read from monotonic, GC-independent `runtime.MemStats` counters
(`Mallocs`, `TotalAlloc`) around a **warmed** execution (the one-off plan
compilation is excluded), and the query is drained through `Result.Next` alone —
never `Record` — so the figure reflects the **operator's** execution allocations
(where the de-box lives), not the per-row map a caller would add identically to
both paths.

The columnar `Expand` + `ColumnarFilter` engagement is confirmed directly: the
exec package increments a counter once per columnar-filter batch, and the
exercise reads it back (`columnar.filter.col_batches`) to prove the columnar
query drove that path and the `coalesce()` baseline did not.

### Bounded working set

The row-mode baselines allocate in proportion to the rows they touch, and the
nested-loop join is `O(V²)`, so running them at the full `-users` scale would be
ruinous. The exercise therefore builds its **own bounded sub-graph** — capped at
`colScaleUsers` users / `colScaleArticles` articles — rather than reusing the
main dataset. The columnar operators it drives are the same ones the main battery
uses at full scale; only their allocation behaviour is measured here, where a
controlled row-mode baseline is affordable. The bounded scale makes the
`columnar.*` figures identical at any `-users`, and keeps the whole exercise (and
its race-detector run) fast.

### Observed win (bounded working set, `colScaleUsers = 1500`)

Measured in the default run above (`# columnar.*` lines):

| Operator | Row-mode allocs | Columnar allocs | Ratio |
|---|---:|---:|---:|
| Aggregation (`count(*)` per country) | 9,172 | 6,133 | **1.50×** |
| Filter-over-traversal (9,010 rows) | 106,016 | 52,909 | **2.00×** |
| Disconnected equi-join (nested-loop baseline) | 13,545,985 | 115,005 | **117.79×** |

The equi-join carries the decisive win: the hash join allocates 4.78 MB where
the nested-loop baseline allocates 232.86 MB. The filter halves the allocations
(about 5.9 per streamed row against 11.8 for the boxed baseline), and the
aggregation saves a third. Exact figures are environment-dependent; the
regression test asserts only the **direction** of each win (and the filter
engagement counter), never a pinned value.

### Exercised GoGraph APIs

`cypher.NewEngine` / `cypher.NewEngineWithOptions` (with
`EngineOptions{DisableHashJoin: true}` for the baseline), `Engine.Run`,
`Result.Next` / `Result.Record` / `Result.Err` / `Result.Close`, and the
`internal/metrics` backend hook (`metrics.SetBackend`) to read the columnar-filter
batch counter. The exercise adds **no** module code: the columnar operators engage
automatically on the qualifying query shapes.

## Intra-query parallelism exercise (#2122)

The engine parallelises some whole-graph aggregates **automatically**, and answers
others in constant time, once the graph is large enough to make it worthwhile. This
exercise drives both paths and produces evidence they engaged and are correct:

- the morsel-parallel **`min` / `max` aggregate** (`#2111`) — a group-by-less
  `min` / `max` over a bare full-node scan whose per-node property read and `Compare`
  are split across up to `GOMAXPROCS` workers;
- the **`O(1)` `count(*)` pushdown** (`#2113`) — a group-by-less `count(*)` over a
  bare full-node scan that reads the maintained live-node counter directly, without
  walking a single node.

**Scenario.** Network-wide analytics over a large **user population**, each account
carrying a numeric `reputation` score: *what are the lowest and highest reputation in
the whole network*, and *how many accounts are there in total*. These are whole-graph
node aggregates — they never traverse an edge — so the exercise's working set is a
pure account population (edge traversal is exercised by the main battery and the
columnar exercise).

**Objective.** Show, empirically, that the parallel `min` / `max` returns a result
**bit-identical** to the serial path while completing faster on an idle box, and that
the `count(*)` pushdown returns the exact population in `O(1)` — a wall-clock that does
not scale with the node count.

**Purpose.** Give the parallel aggregate and the count pushdown a measurable,
reproducible harness so a regression that diverges the parallel result, or that turns
the `O(1)` count back into an `O(N)` scan, is caught.

### The two contrasts

| Query | Cypher | Engaged path | Contrasted against |
|---|---|---|---|
| Whole-graph `min` / `max` | `MATCH (n) RETURN min(n.reputation)` | morsel-parallel aggregate (`ParallelScanThreshold` lowered so it engages) | the **same query** on an `EngineOptions{DisableParallelScan: true}` serial engine |
| Whole-graph `count(*)` | `MATCH (n) RETURN count(*)` | `O(1)` `AllNodesCountScan` (serial engine) | `MATCH (n) WHERE n.reputation >= 0 RETURN count(*)`, whose trivially-true `WHERE` keeps the scan non-bare and forces the `O(N)` full-scan count |

The `min` / `max` pattern is deliberately **bare** (`MATCH (n)`, no label): a label
turns the scan into a `NodeByLabelScan`, a different operator. The count baseline's
`WHERE n.reputation >= 0` is always true (reputation is drawn from `[0, 100000)`), so
it counts the identical population while denying the pushdown its bare-scan shape.

### How the win is measured

The parallel and serial engines share the **same immutable population**, so the scan
order is identical and the parallel reduce — which carries each partial extremum with
the scan position that breaks a `Compare`-tie — is **bit-identical** to the serial
first-seen result, not merely value-equal. Each query is warmed (excluding one-off plan
compilation) and then timed as the best of a few repetitions, which damps scheduler
noise without pinning a machine-specific number. Every `Result` is fully drained and
closed, so the parallel worker pool joins before the exercise returns (the package's
`goleak` `TestMain` enforces it). The two aggregate values are asserted **identical**,
and the `O(1)` count, the `O(N)` scan, and the known population are asserted to agree,
**before** any timing is reported — a divergence fails the run loudly.

### Observed figures (`parScaleUsers = 60000`, `GOMAXPROCS = 8`)

Measured in the default run above (`# parallel.*` lines; the host was not idle,
load average 3.3–5.6):

| Contrast | Serial / `O(N)` | Parallel / `O(1)` | Speedup |
|---|---:|---:|---:|
| `min(n.reputation)` | 17.36 ms | 3.59 ms | **4.83×** |
| `max(n.reputation)` | 17.34 ms | 3.59 ms | **4.83×** |
| `count(*)` (`O(N)` scan → `O(1)` read) | 17.23 ms | 2.04 µs | **8,438×** |

**Honest telemetry — the win is idle-core-bound.** Intra-query parallelism is a
**latency** win that pays only by consuming otherwise-idle cores: speedup ≈
`min(workers, idle cores) × efficiency`. The figures above are the **single-tenant**
case (one query at a time), which is this example's run. Under
concurrent multi-client load the engine's shared worker governor correctly throttles
each query toward the serial path (a `budget == 1` short-circuit runs the reduce
inline), so the win narrows toward **parity** — no regression, but no speedup either.
This exercise does not model that regime and does not claim the speedup holds under
saturation. Accordingly the regression test asserts the deterministic invariants
(result identity, the exact count) but **never** that the parallel arm was faster.

### Bounded working set

The parallel path engages only above `ParallelScanThreshold` live nodes, so the
exercise builds a population large enough to cross a lowered threshold and to give the
reduce several morsels of work — a **fixed** `parScaleUsers`, not the `-users` scale,
because intra-query parallelism only matters at scale. The population is small enough
that the whole exercise (build plus timed queries) stays a few seconds under the race
detector in the short test layer, and its figures are identical at any `-users`.

### Exercised GoGraph APIs

`cypher.NewEngineWithOptions` with `EngineOptions{ParallelScanThreshold: …}` (parallel)
and `EngineOptions{DisableParallelScan: true}` (serial) — `ParallelScanThreshold` is an
engine **configuration** knob, not a module change; the shipped default is
`cypher.DefaultParallelScanThreshold` (50,000). Also `Engine.Run`, `Result.Next` /
`Result.Record` / `Result.Err` / `Result.Close`, and the `graph/lpg` builders
(`AddNode`, `SetNodeLabel`, `SetNodeProperty` with `lpg.Int64Value` / `lpg.StringValue`,
on the paged engine). The exercise adds **no** module code: the parallel aggregate and
the count pushdown engage automatically on the qualifying query shapes and scale.

## CSR neighbour-ordering exercise (#2147)

### Scenario

Sprint 313 made every CSR source's neighbour run ordered by the total key
`(destination, handle)`, so forward-position membership probes binary-search
instead of scanning. On the paged engine the CSR is the analytic projection of
the store (`graph/csr/storecsr.Build`, charged to the store's memory budget)
that whole-graph algorithms run over, and it keeps the same ordering
invariant; Cypher itself traverses the store through relationship cursors.
This section projects the example's graph and reports what its data shape
means for the ordering.

### Objective

**To show the ordered path engaging and not regressing — and to be explicit that
this example cannot demonstrate a hub win.** That honesty is the point of the
section, not a caveat bolted onto it.

The example generates a **bounded, light-tailed** out-degree: each user draws a
`FRIEND` degree uniformly from `[friends-min, friends-max]` and a `LIKE` degree
uniformly from `[0, likes-max]`. Every user is therefore statistically the same
size and there is **no hub tail at all**. A real social graph is power-law, where
a few vertices carry a disproportionate share of traversal cost. Demonstrating
the hub win was #2145's job, on a Barabási–Albert fixture; this section's job is to state plainly what shape the
example actually has, so a uniform result is never mistaken for a realistic one.

### Run it

Use bounded parameters — the defaults are far too large for this section to be
useful interactively:

```sh
go run ./examples/26_social_scale_bench \
  -users 100000 -articles 5000 -friends-min 20 -friends-max 40 -likes-max 60 \
  -profile-dir /tmp/ex26prof
```

> **Timeouts.** A `perl`-style alarm is absorbed by a Go binary. If you need a
> time bound, use a background watchdog instead:
>
> ```sh
> ./ex26 <flags> & APP=$!
> ( sleep 1500; kill -TERM $APP ) & WD=$!
> wait $APP; kill $WD 2>/dev/null
> ```

### Indicators

| Indicator | Meaning |
|---|---|
| `csr.runs_ordered` | the #2141 invariant, asserted live. The run **fails** if false |
| `csr.order` / `csr.size` | vertices and arcs in the snapshot the queries traverse |
| `csr.arc_bytes` / `csr.arc_bytes_per_arc` | footprint of the snapshot's two per-arc `uint64` arrays (edges and handles): 16 B/arc, a function of the graph alone |
| `# csr.bytes` / `# csr.bytes_per_arc` / `# csr.id_high_water` | telemetry: the total adds the offsets array, one `uint64` per store node id up to the id high-water mark. The high-water mark depends on which undo stream's id extent each loading transaction drew from, so identical runs differ by a few ids |
| `csr.has_handles` | whether a handle column exists (always `true`: every edge slot carries a stable identity) |
| `degree.measured` | **which** degree is reported — `FRIEND+LIKE combined`, because a CSR run carries both types and has no type information |
| `degree.expected_range` | the range the generator can produce; the run **fails** if the measurement escapes it |
| `degree.min` / `max` / `mean` / `p50` / `p99` | the realised distribution |
| `degree.threshold` | the **calibrated** crossover, 16 — not the refuted 64 |
| `degree.vertex_frac_above` | share of sources above the threshold |
| `degree.edge_frac_above` | share of arcs leaving them |
| `degree.cost_frac_above` | share of Σd² from them — the linear-scan cost model, and the only one of the three that predicts a speed-up |
| `hub.reverse_expand_rows` | rows from the reverse expand (label-constrained, so identical in both `-rel-types` modes) |
| `# hub.reverse_expand_warm` / `_cold` | the same query on the battery's engine and on a fresh engine (empty plan cache) |
| `# csr.mem.*` | `runtime.MemStats` deltas across the section |
| `# pprof.cpu` / `# pprof.heap` | profile paths, when `-profile-dir` is set |

### Reading `cost_frac_above=100%` correctly

This is the section's most misreadable line. **100% does not mean the fixture is
hub-heavy.** It means every vertex is the same size and all of them happen to sit
above the crossover. On a power law the three fractions **spread** — #2145's
fixture measured 23.57% / 50.09% / 87.22% — and that spread is what skew looks
like.

### Why the traversal expands BACKWARDS

The ordering is consumed by the forward-position probes, and they fire on the
**reverse** and undirected expand path (`cypher/exec.Expand.advanceRevEdge`):
each reverse slot must locate its corresponding forward edge, which costs
O(deg(dst)) in the destination's forward run. A purely outward expand walks a
contiguous run and never probes, so measuring one would report the ordering as
pure overhead.

Both a warm and a cold measurement are taken. On the paged engine there is no
CSR pair to build for the query: the expand reads each node's adjacency in the
IN direction through relationship cursors, the cold arm differs only by a fresh
engine's empty plan cache, and both arms read the same page cache. At the
bounded parameters above they measure the same (188.9 ms cold, 190.3 ms warm).

### Sample output

The bounded run above on the paged engine (`csr.*`, `degree.*` and `hub.*`
lines; the `degree.shape` / `degree.caveat` commentary is omitted):

```text
# --- CSR neighbour ordering (sprint 313) ---
# csr.build_elapsed=794ms
csr.order=105000
csr.size=5993585
csr.runs_ordered=true
csr.arc_bytes=91.45 MiB
csr.arc_bytes_per_arc=16.0
# csr.bytes=92.26 MiB
# csr.bytes_per_arc=16.1
# csr.id_high_water=105101
csr.has_handles=true
degree.threshold=16
degree.sources=100000
degree.min=20
degree.max=100
degree.mean=59.94
degree.p50=60
degree.p99=96
degree.vertex_frac_above=100.00%
degree.edge_frac_above=100.00%
degree.cost_frac_above=100.00%
degree.measured=FRIEND+LIKE combined (a CSR run carries both types)
degree.expected_range=[20,100]
degree.distribution=BOUNDED, LIGHT-TAILED (not power-law)
hub.reverse_expand_rows=831
# hub.reverse_expand_warm=190.275ms
# hub.reverse_expand_cold=188.941ms
```

Full measurement of the ordering itself, across the degree sweep and against the
pre-sprint tree, is in
[`docs/benchmarks/csr-neighbour-ordering-2026-07-29.md`](../../docs/benchmarks/csr-neighbour-ordering-2026-07-29.md).

## Fused cyclic expand exercise (#2157)

**Scenario.** Mutual-friendship triangles — the natural closed motif in a social
graph. "Who are three people who all follow each other?" is the shape behind
community detection, clique-ish grouping and triadic-closure recommendation.

**Objective.** Contrast the fused cyclic expand against the two-`Expand` plan it
replaces, at **two scales**, so the scaling behaviour is visible in this example's
own output rather than only in a benchmark.

A directed triangle plans today as a chain whose last two hops are an *open* expand
that materialises the whole of `b`'s neighbourhood and a *closing* seek that throws
away all but the closing candidates. Together they compute `N_out(b) ∩ N_in(a)` — by
materialising the left operand in full first. `exec.ExpandIntersect` computes the
same set directly, so a candidate that does not close the cycle is never built into a
row.

**Why the fusing query carries no node labels, and why that matters.** The recogniser
fires only when the cycle's closing hop sits *directly* on its open middle hop. A
node-label predicate interposes a `Selection` between the two, so
`(a:USER)-[:FRIEND]->(b:USER)-…` correctly **declines**. On this dataset `FRIEND`
edges only ever join users, so dropping the labels is semantically equivalent *and*
lets the operator engage. The exercise therefore runs **both** spellings. The
labelled row is not a throwaway control — it is the honest measure of how much of
this win a real label-using query gets today, which is **none**, and it is measured
to be *slower still* because the label predicates are evaluated per intermediate row.

**Fixture.** A uniform ring, deliberately, rather than this example's skewed
population: it is the **honest floor**. SPIKE #2155 proved the two plans' work terms
are *exactly equal* on a regular graph, so the contrast carries no degree-skew
advantage whatsoever.

**Bounded by construction.** This exercise never runs at the `-users` scale. The plan
it is compared against enumerates `Θ(n·d²)` intermediate rows, so the two-`Expand`
arm — not the fused one — is the binding constraint on runtime, and at this example's
default population it would be unbounded.

### Indicators

Deterministic facts (pinned by `TestCyclicJoinExercise` at rings of 400 and 1 200
users in the short layer, and by `TestCyclicJoinExerciseAtExampleScales` at the
example's own 4 000 and 12 000 in the soak layer, `-tags=soak`):

| Fact | Meaning |
|---|---|
| `cyclic.nN.triangles` | directed triangles found; exactly `3N` for this ring |
| `cyclic.nN.plans_agree` | the two plans returned the identical count |
| `cyclic.nN.fused_engaged` | the operator actually RAN (see below) |
| `cyclic.nN.twoexpand_engaged` | must be false — the control |
| `cyclic.nN.labelled_declines` | the labelled spelling did not fuse |
| `cyclic.nN.labelled_agrees` | it still returned the same answer |

Volatile telemetry (`# ` prefixed): per-arm latency, `runtime.MemStats` allocation
bytes, and the derived `speedup` / `alloc_ratio`.

**Why an engagement counter and not just the contrast.** SPIKE #2155 verified the
openCypher TCK contains **no directed cycle over three or more distinct node
variables**, so `TCK 3897/3897` cannot see this operator at all. A plan A/B is blind
the same way: if the recogniser silently declined, both arms would run today's plan
and `plans_agree` would be trivially true. Only the counter separates "identical
because it is correct" from "identical because it never fired".

### Observed (Apple M4, default run above)

| Scale | fused | two-`Expand` | speed-up | alloc ratio | labelled |
|---|---:|---:|---:|---:|---:|
| n=4 000 (12 000 triangles) | 63.5 ms | 265.5 ms | **4.18×** | **8.06×** | 767.7 ms |
| n=12 000 (36 000 triangles) | 192.3 ms | 802.8 ms | **4.17×** | **8.83×** | 2,253.4 ms |

Both arms scale near-linearly in `n` at fixed degree, with the fused arm a stable
~4.2× ahead — and the **labelled** spelling is about 2.8–2.9× slower than the
two-`Expand` plan (12× slower than the fused one), because it pays label
predicates on every intermediate row and cannot fuse. That gap is the concrete
argument for the Selection-hoist follow-on.

pprof CPU and heap profiles are written to `-profile-dir` when set.

## Memory profile and optimizations

On the paged engine the graph is stored in the paged data files and cached in
the off-heap page cache (256 MiB here), so its footprint is
`# store.bytes_per_edge`, not Go heap. The Go heap carries the engine's
buffers, each transaction's working memory and the query state. Measured in the
default run above:

| Indicator | Value |
|---|---:|
| Store on disk (`# store.disk_bytes`) | 4.08 GiB (269.3 B/edge) |
| Go heap after the build (`# mem.heap_alloc`) | 30.83 MiB |
| Runtime memory (`# mem.sys`) | 124.49 MiB |
| Peak RSS (`/usr/bin/time -l`) | 0.62 GiB |
| Build allocation (`# mem.total_alloc`) | 15.57 GiB (~1,028 B/edge), 535 GCs |

The heap optimisations of the retired in-memory engine that this section used
to describe are in this file's git history; they do not apply to the paged
engine.

### Build allocation profile (sprint 382 task 3527)

Each edge is one autocommit `AddEdgeLabeledWithProperty` transaction. The build
allocated ~12.4 KiB per edge and kept almost none of it, so an allocation
profile of the build attributes the churn:

```sh
go build -o /tmp/ex26 ./examples/26_social_scale_bench
/tmp/ex26 -users 4000 -profile-dir /tmp/ex26prof
go tool pprof -sample_index=alloc_space -focus='main.build$' -top /tmp/ex26 /tmp/ex26prof/heap.pprof
```

At `-users 4000` (34,000 nodes, 1,301,928 edges) the build allocated
13,751.5 MB before the change. Two sites were 86 % of it:

| Site | Allocated | Share | Cause |
|---|---:|---:|---|
| `store/btree.(*Tree).Insert` | 6,509 MB | 47 % | a `[maxEditStack]byte` (~4 KiB) stack scratch escaped through the `ValueFiller` interface: one 4 KiB allocation per write, whatever the entry's size |
| `store/btree.(*Tree).Update` | 5,251 MB | 38 % | the same scratch |
| `store/wal.(*pagedLog).appendFrame` | 450 MB (9.83 M objects) | 3 % | the 36-byte frame header escaped through `crc32.Update` |

The scratch is now pooled per data file, the header CRC is a 32-byte table loop
that keeps the header on the stack (identical CRC), and the per-edge
transaction no longer allocates a slice per noted endpoint, a converted
property slice, a chain-spiller literal or a sorted label copy per endpoint
(they live in the pooled transaction's scratch). The on-disk format, the WAL
bytes and the isolation rules are unchanged.

| Measurement | Before | After |
|---|---:|---:|
| `-users 4000` build: `# mem.total_alloc` | 13.72 GiB (11,316 B/edge) | **1.16 GiB (957 B/edge)** |
| `-users 4000` build: `# mem.num_gc` | 533 | **46** |
| Default build: `# mem.total_alloc` | 191.73 GiB (12,657 B/edge) | **15.57 GiB (1,028 B/edge)** |
| Default build: `# mem.num_gc` | 6,578 | **535** |
| `BenchmarkBuild` (1,000 users / 1,000 articles), B/op | 3,415.2 MiB | **291.0 MiB (−91.48 %)** |
| `BenchmarkBuild`, allocs/op | 8.369 M | **2.533 M (−69.74 %)** |
| `BenchmarkBuild`, sec/op | 7.990 s ± 9 % | 7.913 s ± 8 % (no significant change, p=0.818) |

`BenchmarkBuild` figures are `benchstat` over six interleaved runs each
(`MEMBENCH_USERS=1000 MEMBENCH_ARTICLES=1000 go test -run '^$' -bench
'^BenchmarkBuild$' -benchtime 1x -benchmem ./examples/26_social_scale_bench`,
`GOGRAPH_FSYNC_LATENCY=off`). The build's wall-clock is bound by WAL writes,
not by allocation, so cutting 91 % of the allocated bytes did not measurably
change it on this host.

What the build still allocates at `-users 4000` (1,071 MB):

| Site | Allocated | Note |
|---|---:|---|
| `graph/index/count.(*Counts).appendLocked` | 421 MB | count-delta log chunks published to lock-free readers; reusing them needs a reclamation scheme |
| `graph/lpg` `AddEdgeLabeledWithProperty` / `bw` closures and property slice | 281 MB | the API layer's callback into the storage transaction |
| `graph/lpg/paged.newLPGTx` | 131 MB | the per-transaction handle; a fresh object is what refuses a stale handle after the pooled transaction is reused |
| `graph/lpg.TemporalValue` | 72 MB | the date value the example creates per edge |
| `graph/mvcc.NewCommitInfo` | 47 MB | one commit record per transaction |

## Key APIs

- `graph/lpg.New` / `Graph.AddNode` / `Graph.SetNodeLabel` / `Graph.SetNodeProperty` — build the labelled property graph in memory.
- `graph/lpg.Graph.AddEdgeLabeledWithProperty` — add a typed `FRIEND` / `LIKE` relationship **and** its mandatory `since` / `when` date in one call: the edge, its relationship type, and the date property are all written into the new adjacency slot at insertion time, so the bulk build stays O(degree) amortised per source. This fuses the relationship-type inline label column and the columnar edge-property tier in a single append, avoiding the per-edge column copy a separate `SetEdgeProperty` would pay (which made a bulk property-carrying build O(degree²) per source). `Graph.AddEdgeLabeled` / `Graph.AddEdge` / `Graph.SetEdgeLabel` remain for the untyped and re-labelling cases.
- `graph/lpg.Graph.SetEdgeProperty` — set or mutate a relationship property on a pair after the edge exists (a pair-level property, which is unambiguous here because every endpoint pair carries one edge; it is the tier the Cypher engine reads as `r.since` / `r.when`). The bulk build uses the fused `AddEdgeLabeledWithProperty` instead; `SetEdgeProperty` is the general single-property path used by the untyped branch.
- `graph/lpg.DateValue` — wrap the mandatory `since` / `when` relationship dates as native Cypher `Date` values; folds into the compact `int32` epoch-day column (~4 bytes/value) and reads back as a `Date` (`#1649`).
- `graph/lpg.StringValue` — wrap string property values (node `id` / `name`, article `title`).
- `graph/adjlist.Config{Weightless: true}` (passed through `lpg.New`) — build a graph with no per-edge weight column, for a workload queried only by relationship/property; `AddEdge`'s weight argument is ignored and reads return the zero weight. Persisted in the snapshot manifest so a recovered graph stays weightless (`#1650`).
- `cypher.NewEngine` / `Engine.Run` — query the in-memory graph.
- `cypher.Engine.RefreshStatistics` — build the planner statistics (HyperLogLog NDV, exact MCV, equi-depth histograms) off the write path in one consistent scan; the single, explicit, caller-driven rebuild.
- `cypher.Engine.Explain` — render the physical plan, each operator annotated with its estimated row count and provenance (`exact` / `heuristic` / `stats` + certified error); the estimates are display-only and never change the executed plan.
- `cypher.Engine.StatsTrackedPairs` — the statistics footprint: the number of `(label, property)` pairs currently tracked (the size indicator the metrics backend cannot express as a gauge).
- `cypher.Result.Next` / `Result.Record` / `Result.Err` / `Result.Close` — iterate result rows and read columns.
- `cypher/expr.StringValue` / `expr.IntegerValue` / `expr.FloatValue` / `expr.ListValue` — typed query parameters and result cells (the list is the `$ids` parameter of the `UNWIND` batch read).
- `runtime.ReadMemStats` — capture the Go heap footprint of the build.

### Cypher language features exercised by the query battery

- **Aggregation** — `count` / `count(*)` / `count(DISTINCT …)`, and (analytical group) `min` / `max` / `avg` / `percentileCont(expr, 0.5)` over a computed friend out-degree distribution.
- **Subqueries** — `EXISTS { (u)-[:LIKE]->(:ARTICLE) }` and its `NOT EXISTS { … }` complement as `WHERE` filters.
- **Projection** — a `CASE WHEN … THEN … ELSE … END` bucketing expression over the degree tertiles.
- **Set operations** — `UNION ALL` combining two label-count streams.
- **Parameters and list unrolling** — `UNWIND $ids AS id MATCH (u:USER {id:id}) …` batch point-read driven by an `expr.ListValue` parameter.
- **Entity identity** — `id()` (Integer) and `elementId()` (String) on a matched node.
- **Temporal functions** — `date($s)` / `datetime($s)` constructors; `duration('P30D')` and `Date − Duration` arithmetic; `duration.inDays(t1, t2)` / `duration.inSeconds(t1, t2)` projections and the `.days` / `.seconds` duration component accessors; and `date.truncate('year', …)` with the `.year` accessor.
- **Planner statistics** — `EXPLAIN` over a label scan, a property equality, and a property range, reading each operator's cardinality estimate and provenance tag from the annotated plan (`RefreshStatistics` + `Explain` + `StatsTrackedPairs`).

## Further reading

- [`graph/lpg`](../../graph/lpg) — labelled property graph package
- [`cypher`](../../cypher) — Cypher engine package
- [Example 22 — Cypher](../22_cypher) — the Cypher engine over a small graph
- [Example 11 — Social network](../11_social_network) — analytics over a small social LPG
- [Example 24 — Social-network CLI](../24_social_network_cli) — a persistent social-network store
- [docs/examples-standard.md](../../docs/examples-standard.md) — the standard every example follows
