# BFS-DO bitmap next frontier (#3199)

**Change.** `search/bfs_do.go`: the bottom-up step marks discovered nodes in a
pooled next-frontier bitmap (`nextBits`) instead of in `visited`. After the
scan, `nextBits` is merged into `visited` by one scalar word-wise OR, and it is
swapped in as the next step's frontier, so a bottom-up step that follows a
bottom-up step does not rebuild the frontier bitmap from the list. Origin: the
#3045 evaluation, which attributed its gain to this restructuring and not to
SIMD (`../bsi-and-simd-bitmap-2026-12-02.md`).

**Method.** Base 1cc1826d, built from `git archive`, against the change.
Interleaved runs, `-count=5`, `GOGRAPH_FSYNC_LATENCY=off`, Apple M4, darwin/arm64.
Benchmarks: `BenchmarkBFSDirectionOpt_RMAT` (Graph500 R-MAT, scales 14, 16, 18,
edge factor 16) and `BenchmarkBFSDirectionOpt_PowerLaw` (1M nodes).

**Result** (`bfs.benchstat.txt`; raw `bfs.old.txt`, `bfs.new.txt`):

| Benchmark | Base | New | Delta |
|---|---|---|---|
| RMAT scale=14 | 225.8 µs | 207.8 µs | -7.94% (p=0.008) |
| RMAT scale=16 | 1.157 ms | 1.117 ms | -3.52% (p=0.008) |
| RMAT scale=18 | 5.271 ms | 4.967 ms | -5.78% (p=0.008) |
| PowerLaw | 29.33 ms | 28.26 ms | -3.63% (p=0.008) |

allocs/op is 0 on both sides. Extra memory: one bitmap of `ceil(maxID/64)`
words per pooled scratch.
