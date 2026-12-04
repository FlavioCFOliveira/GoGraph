# sync.Pool utilisation counters — A/B (rmp #3183, 2026-12-02)

Cost of adding `get` / `put` / `new` counters to the named `sync.Pool` sites,
measured on the no-op metrics backend. The counters were measured under
`<package-path>.<pool>.<event>` names and then renamed to the module's
`<area>.pool.<name>.<event>` family (for example `store.pool.encode_scratch.get`;
the full list is in `docs/metrics.md`). A rename changes no emission cost, so
these figures stand.

## Method

* Baseline: test binaries built from `2612bd74` before the change. Candidate:
  the same packages with the counters. Apple M4, `GOMAXPROCS=10`,
  `GOGRAPH_FSYNC_LATENCY=off`, data files on a RAM drive.
* Old and new binaries interleaved, one run each per round, 5 rounds
  (`-count=1` per run, `-benchmem`). The raw output is not kept in the
  repository; the comparison is [`benchstat.txt`](benchstat.txt).
* The two significant deltas whose size the counters could not obviously
  explain were repeated at n=10: [`benchstat-repeat.txt`](benchstat-repeat.txt).
* Decision rule: a pool whose benchmark shows a statistically significant
  ns/op regression (p < 0.05) attributable to the counters loses its counters.

## Result (sec/op)

| Pool | Benchmark | Old → new | Verdict |
| --- | --- | --- | --- |
| `cypher` `rowCtxPool` | `RowCtxPool_Width4` | 43.83 ns → 48.38 ns, +10.38 % (p=0.008) | **dropped** |
| | `RowCtxNodeFilter` | 1.237 ms → 1.261 ms, ~ (p=0.151) | |
| `cypher` `walkIDPool` | `PoolSite_WalkMutatorNodeIDs` | 1.089 µs → 1.112 µs, +2.11 % (p=0.000, n=10) | **dropped** |
| `cypher` `statsNodeRefPool` | `PoolSite_RefreshStatistics` | 36.23 µs → 36.78 µs, ~ (p=0.690) | kept |
| `cypher` `commitNodeStates` | `PoolSite_IndexedSet` | 6.676 µs → 6.907 µs, ~ (p=0.151) | kept |
| `cypher/exec` `nodeIDChunkPool` | `CountRowsChunk_FilteredSmall` | 4.231 µs → 4.312 µs, ~ (p=0.056) | kept |
| `cypher/exec` `transposeCursorPool` | `RevToFwd/n5000/transpose` | 197.5 µs → 196.8 µs, ~ (p=0.841) | kept |
| `graph/lpg` `implicitCtx` | `DirectWriteUncontended/set-property` | 162.2 ns → 166.1 ns, +2.40 % (p=0.016) | **dropped** |
| | `DirectWriteUncontended/set-delete-property` | 308.4 ns → 316.6 ns, +2.66 % (p=0.008) | |
| | `DirectWriteUncontended/add-remove-label` | 374.2 ns → 382.5 ns, ~ (p=0.095) | |
| `graph/lpg` `commitApplySnaps` | `PoolSite_CommitApplySnaps` | 270.4 ns → 274.8 ns, ~ (p=0.651) | kept |
| `graph/index/count` `tokens` | `Apply_HotSerial` | 12.29 ns → 15.78 ns, +28.40 % (p=0.008) | **dropped** |
| | `Apply_HotParallel` | 48.28 ns → 49.57 ns, ~ (p=0.310) | |
| `graph/io/graphml` `nodeRefPool` | `WriteGraphML_1M` | 752.3 ms → 745.2 ms, ~ (p=0.421) | kept |
| `search/community` both pools | `Leiden_PlantedRepeated` | 4.931 ms → 4.935 ms, ~ (p=0.841) | kept |
| `search/centrality` `pageRankScratchPools` | `PageRank_Cycle1K` | 5.100 µs → 5.079 µs, ~ (p=1.000) | kept |
| `store/snapshot` encoder pool | `CaptureAndWriteSnapshot/accounts3k` | 4.304 ms → 4.325 ms, ~ (p=1.000, n=10) | kept |
| | `CaptureAndWriteSnapshot/accounts50k` | 62.99 ms → 63.05 ms, ~ (p=1.000) | |
| `store/snapshot` decoder pool | `VerifyPublishedStreamed/accounts30`, `/accounts50k` | ~ (p=0.841, p=0.548) | kept |
| `store/txn` four pools | `Commit/ops=1`, `/ops=16`, `CommitConcurrent/goroutines=1,8,64,256` | all ~ (p ≥ 0.421) | kept |

`CaptureAndWriteSnapshot/accounts3k` read +4.23 % (p=0.032) in the first pass;
the n=10 repeat showed no difference, so the first reading was noise. No
benchmark changed B/op or allocs/op.

The `store/txn` A/B ran before the test-only change to
`apply_gate_panic_wedge_test.go`; the measured production code is unchanged by
it. The dropped pools' benchmarks were not re-run after the counters were
removed: removal restores those sites to the baseline code.
