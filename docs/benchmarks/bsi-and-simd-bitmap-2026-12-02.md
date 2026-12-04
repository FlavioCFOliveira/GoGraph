# Bit-sliced index and SIMD dense bitmaps — 2026-12-02 (rmp #3043, #3045)

- Apple M4 (10 cores), `darwin/arm64`, Go 1.27.4, base commit `953082790`.
- `GOGRAPH_FSYNC_LATENCY=off`; `-count=5 -benchmem`; old and new binaries run
  interleaved. Raw output and `benchstat` tables:
  [`bsi-and-simd-bitmap-2026-12-02-3043-3045/`](bsi-and-simd-bitmap-2026-12-02-3043-3045/).
- Source: `docs/prior-art-go-modules.md` § 26 items 12 and 14.

## 1. #3045 — SIMD dense bitmaps for BFS-DO frontiers: REFUTED

**Module:** `github.com/kelindar/bitmap` v1.5.7 (MIT). Its SIMD kernels are bulk
word-wise `And`/`AndNot`/`Or`/`Xor`/`Count`. Adding it pulls three new modules
(`kelindar/bitmap`, `kelindar/simd`, `klauspost/cpuid/v2`), and its element API is
`uint32`-indexed.

**Where SIMD can apply.** BFS-DO (`search/bfs_do.go`) spends its time in O(E)
random single-bit tests, which SIMD does not accelerate. The only bulk word-wise
operation it can express is on the bottom-up frontier. The prototype therefore
used a GAP-style bitmap frontier: the next frontier is collected in a bitmap that
becomes the following step's frontier (no rebuild from the list), and the visited
merge is one SIMD `Or`.

**`graph/index/label`** has no dense scalar set: label sets are `index.NodeSet`
(small slice or `roaring64.Bitmap`). Replacing roaring there would change the
exported `BitmapShared`/`Intersect`/`Union` signatures and the serialised format,
so it was not prototyped.

**Harness:** `search/bfs_do_rmat_eval_test.go`. `BenchmarkBFSDirectionOpt_RMAT`
runs over fixed Graph500 R-MAT graphs ((57, 19, 19, 5), edge factor 16, seed 3045)
at scales 14, 16 and 18. `TestBFSDirectionOpt_DifferentialRMAT` checks that BFS-DO
visits the same nodes at the same depths as top-down BFS over randomised R-MAT
graphs and sources, and requires that the bottom-up phase ran. A mutant without
the visited merge fails it.

### Base vs prototype (SIMD `Or`, bitmap frontier)

| Benchmark | base | prototype | change |
|---|--:|--:|---|
| RMAT scale=14 | 225.0 µs | 210.6 µs | −6.41% (p=0.008) |
| RMAT scale=16 | 1.152 ms | 1.120 ms | −2.79% (p=0.008) |
| RMAT scale=18 | 5.291 ms | 5.049 ms | −4.59% (p=0.008) |
| PowerLaw (1M nodes) | 29.28 ms | 28.54 ms | −2.53% (p=0.008) |

allocs/op: 0 in every case.

### Attribution: SIMD `Or` vs a scalar `Or` loop, same bitmap frontier

| Benchmark | scalar loop | SIMD `Or` | change |
|---|--:|--:|---|
| RMAT scale=14 | 210.8 µs | 211.0 µs | ~ (p=0.841) |
| RMAT scale=16 | 1.130 ms | 1.131 ms | ~ (p=0.548) |
| RMAT scale=18 | 5.182 ms | 5.186 ms | ~ (p=0.548) |
| PowerLaw (1M nodes) | 28.25 ms | 29.50 ms | ~ (p=0.095) |

**Conclusion.** The SIMD kernels contribute nothing measurable. The whole gain
comes from the scalar bitmap-frontier restructuring, which needs no dependency.
The SIMD technique is refuted and the prototype was reverted. Whether to adopt the
scalar restructuring is a separate decision. amd64 timing was not measured; the
prototype was cross-checked only with `GOARCH=amd64 go build` and `go vet`, which
both passed.

## 2. #3043 — Bit-sliced index for integer ranges and aggregates: WIN, adoption not started

**Module:** `github.com/RoaringBitmap/roaring/v2` v2.26.0, `roaring64/bsi64.go`
(Apache-2.0). It is already a direct dependency, so the BSI adds no module.

**Harness:** `graph/index/btree/bsi_eval_test.go`, test-only. The fixture has
1<<20 nodes with uniform `int64` values in [0, 1<<20) and a random 50% label. The
**btree** arm is the current path: `btree.Index.Range`, AND the label, then a
per-node value fetch from a dense `[]int64` column with scalar accumulation. That
fetch is a best case for the btree arm, because the real path reads the property
store. The **bsi** arm uses `BSI.CompareValue(RANGE, foundSet=label)`, `BSI.Sum`
and `BSI.MinMax` with parallelism 1. `TestBSIEval_DifferentialVsBTree` proves that
range, range ∩ label, sum, count, min and max are equal over randomised data with
negative values.

| op | btree | bsi | change | B/op btree → bsi |
|---|--:|--:|---|---|
| range 1% | 474.9 µs | 420.2 µs | −11.5% | 61 KiB → 948 KiB |
| range 10% | 6.523 ms | 677.0 µs | −89.6% | 520 KiB → 1.37 MiB |
| range ∩ label 10% | 6.673 ms | 589.1 µs | −91.2% | 624 KiB → 1.32 MiB |
| sum(range ∩ label 10%) | 6.907 ms | 731.1 µs | −89.4% | 624 KiB → 1.32 MiB |
| min+max(range ∩ label 10%) | 6.924 ms | 1.100 ms | −84.1% | 624 KiB → 3.05 MiB |
| sum(label) | 2.755 ms | 34.29 µs | −98.8% | 160 B → 1.8 KiB |
| min+max(label) | 2.756 ms | 385.2 µs | −86.0% | 160 B → 1.65 MiB |

All seven differences have p=0.008, n=5. Geomean: −88.7% sec/op, +1306% B/op,
+1167% allocs/op.

**Limits of this evidence.**

- One value distribution was measured: uniform and near-unique, which is the
  btree's worst case because a range ORs ~10^5 tiny postings. Low-cardinality
  columns were not measured.
- Index maintenance (`SetValue` goes through `math/big`), MVCC visibility,
  concurrent reads and the on-disk footprint were not measured.
- Allocation rises sharply on every op.

**Fidelity gaps in `bsi64.go` that an adoption must close:**

- `Sum` returns `foundSet.GetCardinality()` as the count, including columns that
  have no value, so it is wrong for `avg` over a label with missing properties.
- `Sum` narrows a `big.Int` with `Int64()`, so overflow wraps silently where
  `funcs.SumAgg` errors.
- `MinMax` on an empty set returns a sentinel instead of NULL.
- `SumBigValues` spawns one goroutine per bit plane on every call.
- `BSI` is documented as not safe for concurrent use.

**Adoption is a stop condition:** it needs a new index kind (public API), planner
routing (plan shape visible in EXPLAIN), and a persisted format.
