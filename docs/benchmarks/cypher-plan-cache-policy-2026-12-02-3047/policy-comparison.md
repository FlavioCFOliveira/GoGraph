# Plan-cache eviction policy: LRU vs S3-FIFO vs W-TinyLFU

rmp **#3047**, sprint 376. Measured on branch `feature/376-bug-fixes-and-improvements`
at `b4c0d682`, Apple M4 (10 cores), Go 1.27.4, `GOGRAPH_FSYNC_LATENCY=off`,
`-count=5`. Load average 2.00 before and 4.30 after the run
(`policy.loadavg-*.txt`).

## Question

Does S3-FIFO or W-TinyLFU raise the plan-cache hit rate on a skewed workload
without raising ns/op at 1, 8 and 64 goroutines, compared with the production
16-shard LRU (`cypher/plan_cache.go`)?

## Method

The harness is `harness-policy.go.txt` (it ran as
`cypher/plan_cache_policy_bench_test.go`). The production `planCache` is the LRU
arm. The two prototypes are written from their papers, with no code ported:

- S3-FIFO: Yang et al., "FIFO queues are all you need for cache eviction",
  SOSP 2023, Algorithm 1 (small FIFO 10%, main FIFO 90%, ghost FIFO the size of
  main, 2-bit frequency).
- W-TinyLFU: Einziger, Friedman, Manes, "TinyLFU: A Highly Efficient Cache
  Admission Policy", ACM TOS 13(4), 2017 (1% LRU window, segmented-LRU main
  20/80, 4-row count-min sketch of 4-bit counters halved every 10×capacity
  additions).

All three arms share the layout: 16 shards, the same per-shard capacity split,
the same seeded `maphash` shard selection, one `sync.Mutex` per shard and the same
metrics events. Only the eviction policy differs. Capacity is
`DefaultPlanCacheCapacity` (1024).

- `PlanCachePolicyHitRate`: a fresh cache per iteration replays a 200,000-reference
  trace; a miss installs the entry. `zipf1.1` is Zipf s=1.1 over 50,000 query
  texts. `zipf1.1+oneshot25` replaces 25% of the references with texts seen once
  (literal-baked ad-hoc queries). The `hit%` metric is the hit rate.
- `PlanCachePolicyContention`: a warm cache; exactly g goroutines (1, 8, 64) each
  replay their own Zipf s=1.1 trace over 4,096 texts (get, then loadOrStore on a
  miss). ns/op is wall time over all operations.

## Result

Full table: `policy.benchstat.txt` (`benchstat -col /policy policy.raw.txt`).

| | LRU | S3-FIFO | W-TinyLFU |
|---|---:|---:|---:|
| hit% `zipf1.1` | 69.61 | **75.40** (+5.79 pts) | 74.78 (+5.17 pts) |
| hit% `zipf1.1+oneshot25` | 48.27 | **55.79** (+7.52 pts) | 54.89 (+6.62 pts) |
| ns/op g=1 | 54.11 | 59.28 (+9.55%) | 58.91 (+8.87%) |
| ns/op g=8 | 51.32 | 50.11 (~, p=0.167) | 65.34 (+27.32%) |
| ns/op g=64 | 73.21 | 70.31 (~, p=0.095) | 88.15 (+20.41%) |
| B/op, contention loop | 10 | 15 | 14 |
| allocs/op, `zipf1.1` replay | 121.7k | 188.5k (+54.91%) | 109.9k (−9.67%) |

Every hit-rate difference is significant (p=0.008, n=5).

## Reading

- **W-TinyLFU** wins hit rate but regresses contention at every level (+27% at
  g=8, +20% at g=64): its sketch is incremented on every lookup, hit or miss,
  under the shard mutex, which lengthens the critical section every caller
  queues behind.
- **S3-FIFO** wins the most hit rate and shows no significant change at g=8 or
  g=64. It is 5.2 ns slower at g=1, and its prototype allocates more on the miss
  path (a list element per ghost entry). For scale: a miss is a full recompile of
  about 1.8 us (`docs/benchmarks/cypher-plan-cache-shard-2026-09-16-2851-2852/`),
  so 5.8 points of hit rate is worth about 104 ns per lookup on this workload.

The prototype comparison above put adoption to the user, who chose to rebuild
S3-FIFO allocation-free and re-measure it before adopting it.

## Adoption measurement (production S3-FIFO vs the LRU at b4c0d682)

The production rewrite of `cypher/plan_cache.go` keeps the 16 shards, the
capacity split, the per-shard mutex, the API and the metric names. Each shard
holds a key map, a fixed slot array, two fixed rings of slot indices (small and
main) and a fixed ghost ring of key hashes with a hash-to-position map. One
deviation from Algorithm 1: an install evicts exactly one entry. The W-TinyLFU
prototype is deleted.

Harness: `cypher/plan_cache_eviction_bench_test.go`, which drives only the
production `planCache`. It ran once on the b4c0d682 `plan_cache.go`
(`adopt.lru.raw.txt`) and once on the S3-FIFO build (`adopt.s3fifo.raw.txt`),
with the same flags as above. `BenchmarkPlanCacheMiss` times one miss (a get and
an install that evicts) on a saturated cache. Load averages: `adopt.loadavg.txt`.
Full table: `adopt.benchstat.txt` (`benchstat adopt.lru.raw.txt adopt.s3fifo.raw.txt`).

| | LRU | S3-FIFO | change |
|---|---:|---:|---:|
| hit% `zipf1.1` | 69.61 | 75.40 | +5.79 pts |
| hit% `zipf1.1+oneshot25` | 48.27 | 55.78 | +7.51 pts |
| miss: ns/op | 134.4 | 166.3 | +23.74% |
| miss: B/op, allocs/op | 72, 2 | 0, 0 | −100% |
| ns/op g=1 | 54.16 | 42.43 | −21.66% |
| ns/op g=8 | 52.04 | 40.29 | −22.58% |
| ns/op g=64 | 72.77 | 54.23 | −25.48% |
| B/op g=1, 8, 64 | 10 | 0 | −100% |

Every change is significant (p=0.008, n=5).

## Decision

**Adopted.** All three conditions hold: the hit-rate gain holds on both
workloads; a miss allocates nothing, against two allocations (72 B) under LRU;
and ns/op falls at 8 and 64 goroutines. The 1-goroutine cost, accepted up to
about 5 ns, is instead a 11.73 ns gain: a hit only raises a frequency, where LRU
relinked a list element. The miss path costs 31.9 ns more, from the two ghost-map
operations; a miss is followed by a full recompile of about 1.8 us.
