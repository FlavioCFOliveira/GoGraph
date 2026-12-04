# Parallel leaves, result drain and incoming scan — measured

**Tasks #3193, #3194, #3191, #2112** · sprint 376 · 2026-12-02 · Apple M4 (10 cores,
`darwin/arm64`), Go 1.27.4.

Base `1fabe81e` (exported with `git archive`) against the change. Five interleaved
rounds, `-count=1` each, `GOGRAPH_FSYNC_LATENCY=off`. The host was shared: the load
average was 5.5 to 9.9 during the run. Raw output, profiles and counters are kept
outside the repository.

## What changed

* **#3193.** The input walk of a morsel leaf re-reads its governor budget at 256, 512,
  1024, 2048 and 4096 ids, then every 4096. Its id buffer comes from a `sync.Pool` that
  the `ParallelGovernor` owns. An abandoned walk returns the buffer at once, and a leaf
  returns it in `Close`. The buffer grows towards the size hint by 4x per check.
  GOMAXPROCS is read once per walk.
* **#3194.** `ParallelScanProject` declares the columns of the projection it replaces,
  so the final column passthrough above it is elided, as it is above the serial
  projection. A `ResultSet` whose root leaf runs its serial plan pulls rows from that
  plan directly.
* **#3191.** The unbound incoming pattern scan tests the neighbour column first. It
  copies the whole `EntryView` only for a candidate that has a slot into the bound node.

## Attribution

* **#3194.** At GOMAXPROCS=1 the parallel arm executed 4.2% more instructions with GC
  disabled (41.89G against 40.21G per run, deterministic). Page reclaims, GC cycles and
  live heap were equal in both arms. The extra work was a second, identity `Project`
  per row above the leaf, plus the forwarding call through the leaf. It was neither a
  store stall nor the GC.
* **#3193.** At conc 8, of 1600 leaves, 667 chose the serial plan before the walk and
  933 abandoned the walk part way. None ran workers. The abandoned walks had grown
  their id slices to the whole input: `collectNodeIDs` allocated 254 MB of 444 MB.
* **#3191.** Read in isolation, the per-node read cost the same at `120bff89` and at
  HEAD. The added cost was in the scan loop: `view := pe.g.EntryView(id)` copied a
  112-byte struct for every candidate.

## Results

### Old against new

| Benchmark | old | new | delta |
|---|---|---|---|
| ConcSweep project, conc 1, parallel | 3.451 ms | 3.163 ms | −8.35% |
| ConcSweep project, conc 8, parallel | 19.47 ms | 18.11 ms | −6.96% |
| ConcSweep project, conc 64, parallel | 116.8 ms | 110.3 ms | −5.57% |
| ConcSweep project, conc 256, parallel | 470.8 ms | 423.7 ms | −10.00% |
| ConcSweep aggregate, conc 1, parallel | 1.113 ms | 1.078 ms | −3.15% |
| ConcSweep aggregate, conc 8, parallel | 8.600 ms | 8.393 ms | ~ (p=0.151) |
| ConcSweep aggregate, conc 8, parallel, B/op | 2133 KiB | 800 KiB | −62.48% |
| UnlabelledProject, parallel, `-cpu=1` | 34.03 ms | 32.33 ms | −4.99% |
| PatternEvalIncomingUnbound n=513 typed miss | 12.28 µs | 9.71 µs | −20.97% |
| PatternEvalIncomingUnbound n=513 typed hit | 7.36 µs | 5.72 µs | −22.21% |
| PatternEvalIncomingUnbound n=513 untyped miss | 12.16 µs | 9.84 µs | −19.12% |
| PatternEvalIncomingUnbound n=65537 typed miss | 1.754 ms | 1.426 ms | −18.70% |
| PatternEvalIncomingUnbound n=65537 typed hit | 564.6 µs | 425.6 µs | −24.62% |

No serial arm changed by more than noise. Serial project at conc 64 measured −3.9%,
which is host drift between rounds.

### Parallel against serial, after the change

| Leaf | conc | parallel | serial | serial vs parallel |
|---|---|---|---|---|
| project | 1 | 3.163 ms | 8.204 ms | 2.59x speed-up |
| project | 8 | 18.11 ms | 18.62 ms | parallel 2.8% faster (p=0.016) |
| project | 64 | 110.3 ms | 114.5 ms | parallel 3.9% faster |
| project | 256 | 423.7 ms | 435.6 ms | parallel 2.8% faster |
| aggregate | 1 | 1.078 ms | 3.680 ms | 3.41x speed-up |
| aggregate | 8 | 8.393 ms | 8.186 ms | ~ (p=0.222) |
| aggregate | 64 | 48.14 ms | 47.41 ms | serial 1.5% faster (p=0.032) |
| aggregate | 256 | 181.4 ms | 185.1 ms | ~ |

Before the change, project at conc 8 was 19.47 ms parallel against 18.14 ms serial.

A confirming run interleaved the two arms eight times (`-count=8`) at a load average
of about 5.6:

* aggregate conc 8: 8.413 ms parallel against 8.276 ms serial, ~ (p=0.083);
* unlabelled projection at `-cpu=1`: 32.06 ms parallel against 31.87 ms serial,
  ~ (p=0.645). Before the change the parallel arm was 6.1% slower.

## Decision on #2112 (parallel Expand)

Not implemented. At conc 8 every scan leaf ran on the serial plan: 0 of 1600 started
workers. A parallel Expand under the same governor would do the same, so it would win
only at conc 1 and 2, the regime its task already measured (4.85x and 2.28x). Its
conc-8 result, 0.88x, came from running the morsel machinery with no idle cores to
use. The changes above do not add idle cores.
