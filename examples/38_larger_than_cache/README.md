# Example 38 — A store larger than its page cache

## What it demonstrates

GoGraph's storage engine is **disk-primary**: the graph lives in paged data
files (16 KiB pages) and RAM holds only a bounded **page cache** over them.
This example makes that observable end to end. It loads a seeded citation graph
into a durable paged store (`store.OpenPaged`), closes it, **reopens it with a
page cache that is a small fraction of the data**, and answers a random-access
read workload that cannot be served from the cache alone. Every value read back
is verified against the generator, and the run reports the page cache's
**faults**, **hits** and **evictions**, the process's **resident memory**, and
the store's **size on disk**. The run fails if the data on disk is not at least
4× the serving cache, so it can never pass off a cache-resident workload as an
out-of-cache one.

## Domain / scenario

A bibliographic **citation network**:

```
(:Paper {id, title, year, refs, abstract})
(:Paper)-[:CITES]->(:Paper)          // always to an older paper
```

Paper `i` is published in a year that never decreases with `i`
(`1970 + i/1000`) and cites `min(refs, i)` distinct earlier papers chosen by a
seeded RNG. The title and the abstract (about 200 bytes, four sentences built
from fixed word lists) are derived from `i` alone, so the reader can recompute
what any paper must hold without keeping the dataset in memory.

The run has four phases:

1. **Load** — papers and citations are committed through `store/txn`
   transactions of 500 papers each, with a load-time page cache
   (`-load-cache-mib`, 64 MiB by default) that is itself smaller than the data:
   dirty pages are written back and evicted while the load runs.
2. **Close** — the final checkpoint writes the remaining dirty pages back.
3. **Cold reopen** — `store.OpenPaged` reopens the store with the serving page
   cache (`-cache-mib`, 2 MiB by default); recovery redoes only the WAL tail
   after the checkpoint, and no page of the graph is resident.
4. **Random reads** — `-reads` random papers: each paper's properties
   (`lpg.Graph.NodePropertiesCtx`), each paper it cites (`graph.View.Neighbours`
   at one snapshot), and each cited paper's properties. Every value, every
   citation count and the citation-order invariant (a cited paper is never
   newer) are checked.

## How to run

```sh
go run ./examples/38_larger_than_cache                                  # default: 20 000 papers, 2 MiB cache
go run ./examples/38_larger_than_cache -papers 400000 -cache-mib 16      # larger store, larger cache
go run ./examples/38_larger_than_cache -dir /Volumes/Data/ex38           # store on a chosen disk
```

`-dir` must name an absent or empty directory; without it the store is written
to a temporary directory removed on exit. On a RAM drive the I/O figures
describe RAM, not a device: measure on the disk you deploy on.

## Scale and flags

| Flag | Meaning | Default |
|---|---|---|
| `-papers` | number of `:Paper` nodes | `20000` |
| `-refs` | citations per paper (`min(refs, i)` for paper `i`) | `8` |
| `-reads` | random papers read after the cold reopen | `2000` |
| `-cache-mib` | page-cache arena of the read phase, MiB (minimum 1) | `2` |
| `-load-cache-mib` | page-cache arena of the load phase, MiB (minimum 1) | `64` |
| `-seed` | RNG seed (fixes the citations and the read sample) | `1` |
| `-dir` | store directory | temporary |

## Expected output

At the default configuration (Apple M4, store on a RAM drive):

```
config.papers=20000
config.refs=8
config.reads=2000
config.cache_mib=2
config.load_cache_mib=64
config.seed=1
load.papers=20000
load.citations=159964
# load.elapsed=4.036s
# load.papers_per_s=4955
# load.cache.faults=99096 evictions=110965 dirty_evictions=40308 writebacks=40464
store.larger_than_cache=true
# store.data_bytes_on_disk=259.39 MiB (apparent 268.42 MiB)
# store.wal_bytes_on_disk=10.50 MiB
# store.page_cache_bytes=2.00 MiB
# store.data_to_cache_ratio=129.7
read.papers=2000
read.citations=15996
read.mismatches=0
read.cache_faulted=true
read.cache_evicted=true
# reopen.elapsed=28.376ms
# read.elapsed=1.705s
# read.papers_per_s=1173
# read.cache.faults=121121 hits=471294 hit_ratio=0.796
# read.cache.evictions=117955 cooperative=3072 pages_read=121122
# read.bytes_read=1.85 GiB
# read.pages_per_record=6.73 (pages read per paper or citation read)
# mem.heap_alloc=22.66 MiB
# mem.sys=95.74 MiB
# rss.max=140.48 MiB
```

Bare lines are deterministic **facts** for a fixed configuration, pinned by the
regression test; lines prefixed with `# ` are **telemetry** that varies per run
and per machine.

## Evidence it collects

- **Correctness** — `read.mismatches` counts every property, citation count or
  citation-order check that disagreed with the generator; the run fails unless
  it is `0`. `load.citations` is exact: `refs·papers − refs·(refs+1)/2`.
- **Storage** — `store.data_bytes_on_disk` is the bytes the file system
  allocated for the paged data files (`st_blocks`; the apparent size beside it),
  `store.wal_bytes_on_disk` the WAL's, and `store.data_to_cache_ratio` the data
  on disk over the serving cache. `store.larger_than_cache` is `true` only at
  4× or more.
- **Page cache (load and read)** — faults (pages read from the data files),
  hits, the hit ratio, background and cooperative evictions, dirty evictions
  and write-backs, pages and bytes read, and `read.pages_per_record`: the read
  amplification of a paper or citation read under this cache.
- **Memory** — `mem.heap_alloc` and `mem.sys` from `runtime.MemStats`, and
  `rss.max`, the process's peak resident set (`getrusage`; not reported on
  platforms without it). The page cache is an off-heap arena: it counts in the
  resident set, not in the Go heap. `rss.max` is the peak over the whole
  process, so it includes the load phase's larger cache and the engine's fixed
  buffers (the 16 MiB WAL buffer above all); run with
  `-load-cache-mib` equal to `-cache-mib` to bound both phases by one cache.
- **CPU and time** — load and read wall-clock and rates; `-profile-dir`,
  `-trace` and `-contention` write pprof profiles and an execution trace
  (`examples/internal/exprof`).

Scale `-papers` up at a fixed `-cache-mib` and compare how the data on disk
grows against `rss.max`; scale `-cache-mib` up at a fixed `-papers` and compare
the hit ratio and the faults of the read phase.

## Key APIs

- `store.OpenPagedCtx` with `paged.Options.PageCacheBytes` — create the store,
  and reopen it with a different page-cache size; `Opened.PagedRecovery`
  reports the reopen's recovery.
- `store/txn.Store.Begin` / `Tx.SetNodeLabel` / `SetNodeProperty` / `AddEdge` +
  `SetEdgeLabel` / `Commit` — the batched load.
- `DB.CloseCtx` (embedded in `store.Opened`) — final checkpoint, then the WAL.
- `lpg.Graph.NodePropertiesCtx`, `lpg.Graph.View` / `graph.View.Neighbours` —
  the error-returning reads of the read phase.
- `paged.Graph.Components` — `Pager.Stats` and `Evictor.Stats`, the page
  cache's fault, hit, eviction and write-back counters.

## Further reading

- [docs/storage-format-v1.md](../../docs/storage-format-v1.md) — the paged storage format
- [`store/pagecache`](../../store/pagecache) — the page cache, its evictor and its counters
- [Example 04 — persistence](../04_persistence) — commit, close and recovery of a paged store
- [docs/examples-standard.md](../../docs/examples-standard.md) — the standard every example follows
