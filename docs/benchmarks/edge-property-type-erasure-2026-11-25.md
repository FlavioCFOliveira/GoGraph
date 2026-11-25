# Type-erasing the columnar edge-property backings (rmp #2409)

**Sprint** 372 · **Date** 2026-11-25 · **Baseline** `68455678` (branch
`feature/372-store-each-edge-property-once-in-slot-columns`) · **Host** Apple M4, darwin/arm64,
go1.27.4

This note prices the two type-erasure designs for the value backings of `edgePropColumn`
(`graph/lpg/edge_property_column.go`) that
[`edge-property-column-2026-08-11.md`](edge-property-column-2026-08-11.md) §3 left open. Every
number below was measured on throwaway prototypes built outside the repository. No prototype code is
in the tree.

## 1. What was compared

At HEAD the column holds four value backings (`nums []uint64`, `days []int32`, `str []string`,
`boxed []PropertyValue`). Only one of them is live at a time. The two `valid` and `idx` headers are
unchanged in every variant.

| variant | value backing | read of slot `i` |
|---|---|---|
| **HEAD** | four slice headers, 96 B | `col.nums[i]` |
| **(a)** | `data any`, holding the live typed slice | `s, _ := col.data.([]uint64); s[i]`: a type-word compare, a load of the boxed header, then the index |
| **(b)** | `vptr unsafe.Pointer` + `vlen, vcap int32` + a 1-byte backing tag `vbk` in existing padding | the tag compare, then `unsafe.Slice((*uint64)(vptr), vcap)[:vlen][i]` |
| **(b′)** | the same storage as (b) | on the hot read path (`slotValue`, the dense fast path in `edge_handle_durable.go`), where the caller has already switched on `kind`: `unsafe.Slice((*uint64)(vptr), vlen)[i]`, with no tag compare and no capacity |

(b′) is design (b) as the task states it, "the unsafe.Pointer plus the kind tag already in the
struct". (b) is the first, more defensive cut. Both are reported because their difference is the
dispatch cost of the redundant tag check.

**How the prototypes were built.** A `go/ast` rewriter turned every access in `graph/lpg`
(production and test files) into accessor calls: `x.f = v` became `x.setF(v)`, and every other
`x.f` became `x.fB()`. That was 272 sites, plus one composite literal edited by hand. Only the
accessor bodies differ between (a) and (b), so the measured difference is the erasure itself. A
setter given `nil` clears only a backing of its own type. This reproduces four independent fields
under the one-live-backing invariant. The `graph/lpg` suite passes on every prototype. The four
tests that create temporary directories were skipped, so no data files were written. (b) also passes
the edge-property tests under `-race`, which enables `checkptr`.

## 2. Struct size

`unsafe.Sizeof`, measured by a test in each tree:

| | HEAD | (a) | (b) / (b′) |
|---|---:|---:|---:|
| `edgePropColumn` | **176 B** | **96 B** | **96 B** |
| `edgePropCols` | 56 B | 56 B | 56 B |

HEAD is 176 B, not the 168 B recorded on 2026-08-11. The difference is the 8 B `tail` pointer added
since then. In (b), `vlen` and `vcap` take the 8 bytes that (a) spends on the interface's second
word, and `vbk` fits in existing padding, so the two designs are the same size.

## 3. Degree sweep: a and b

Method of the 2026-08-11 note: a constant 4,000,000 edges at degrees 2, 8 and 32. The marginal cost
of one `int64` edge property is `live_heap_delta(TestProbe_EdgesTypedWithProp) −
live_heap_delta(TestProbe_EdgesTyped)` divided by 4,000,000. Each probe ran in its own process, two
repetitions per point, and `cost = a + b/degree` was fitted by least squares over the 6 points.

B/edge (repetition 1 / repetition 2):

| degree | HEAD | (a) | (b) / (b′) |
|---:|---:|---:|---:|
| 2 | 128.01 / 128.01 | 100.02 / 100.00 | 87.97 / 87.98 |
| 8 | 37.99 / 38.01 | 31.01 / 31.01 | 28.00 / 28.01 |
| 32 | 15.50 / 15.50 | 13.75 / 13.75 | 13.00 / 13.00 |

| term | HEAD | (a) | (b) / (b′) |
|---|---:|---:|---:|
| **a**: per edge, the payload | 8.00 B | 8.00 B | **8.01 B** |
| **b**: per (source node, key) | 240.0 B | 184.0 B (−23.3 %) | **160.0 B (−33.3 %)** |

The fits reproduce every measured point to within 0.01 B/edge. Each b breaks down exactly into Go
allocator size classes:

- HEAD: 176 (the column) + 64 (`edgePropCols`, 56 B rounded up to its 64 B size class) = 240.
- (a): 96 + 64 + **24** = 184. The 24 B is the slice header that every store into `data any`
  boxes onto the heap: one extra heap object per column version.
- (b): 96 + 64 = 160, with no extra object.

(b′) changes only read code, so its storage, and therefore its a and b, are those of (b).

## 4. Column-read benchmarks

`BenchmarkEdgePropertyByHandle` and `BenchmarkEdgePropertyColumnFilter`
(`graph/lpg/edge_handle_slot_bench_test.go`), with `GOGRAPH_FSYNC_LATENCY=off`. Ten rounds,
interleaved across the variants to cancel drift, compared with `benchstat`. Run 2 is shown. Run 1
(HEAD, (a), (b) only) agreed to within 0.6 percentage points on every row.

| benchmark | HEAD | (a) | (b) | (b′) |
|---|---:|---:|---:|---:|
| ByHandle deg=16 | 22.89 ns ± 4 % | 22.12 ns, **−3.36 %** | 22.30 ns, −2.56 % | 22.09 ns, **−3.45 %** |
| ByHandle deg=610 | 25.32 ns ± 9 % | 26.57 ns, ~ (p=0.101) | 24.33 ns, −3.93 % | 24.25 ns, **−4.23 %** |
| ByHandle deg=2048 | 24.57 ns ± 4 % | 25.25 ns, ~ (p=0.060) | 23.98 ns, −2.38 % | 24.04 ns, **−2.18 %** |
| ColumnFilter, ns/edge | 8.277 ± 1 % | 8.443, **+2.01 %** | 8.605, **+3.98 %** | 8.487, **+2.55 %** |
| geomean sec/op | | +1.54 % | −1.27 % | −1.86 % |

B/op and allocs/op are 0 for every benchmark in every variant, so the dispatch cost is pure
instruction cost.

In run 1, (a) was **+4.67 %** at deg=610 and **+2.24 %** at deg=2048 (both p ≤ 0.001). Its
by-handle result is therefore unstable around zero. (b) and (b′) were faster than HEAD in both runs.

## 5. Dispatch cost

- **(a)**: a type assertion and one extra dependent load of the heap-boxed header on every value
  access. Measured cost: +0.17 ns per edge on the vectorised filter (+2.0 %). By-handle reads range
  from −3.4 % to +4.7 % across runs. On top of that, it adds one heap allocation and one GC-visible
  object for every column version written.
- **(b′)**: no extra load and no allocation. The slice is rebuilt from the pointer and `vlen`.
  Measured cost: **+0.21 ns per edge on the vectorised filter (+2.55 %)** and **−2.2 % to −4.2 % on
  by-handle reads**. The filter cost was not profiled, so this note does not attribute it.
- **(b)**: the redundant backing-tag compare and the capacity-then-reslice bounds check add 1.4
  points to the filter (+3.98 %). A real implementation reads through the kind switch the read path
  already performs, as (b′) does.

## 6. Recommendation

**Adopt design (b), implemented as (b′):** `unsafe.Pointer` + `int32` length and capacity, with
reads dispatched on the existing `kind`. This is **conditional on the user accepting +2.55 % (+0.21
ns/edge) on the column filter scan** in exchange for:

- b 240 → **160 B** (−80 B per source node and key, −33.3 %);
- degree-8 cost 38.0 → **28.0 B/edge** (−26 %); degree-2 cost 128.0 → **88.0 B/edge** (−31 %);
- a **8.01 B/edge**, which meets the ≤ 8.5 B/edge criterion;
- by-handle reads 2–4 % faster;
- no new allocation.

(a) is dominated: it saves 24 B less per (source node, key), adds an allocation per column version,
costs about the same on the filter, and is unstable on by-handle reads. Its only advantage is that it
avoids `unsafe`.

**What (b) still owes before it can be production code. The prototype did not do these:**

1. A guard, or a proof, that a backing's capacity never exceeds `math.MaxInt32`. Slot indices are
   already `int32` (`idx []int32`), but `append` growth can push capacity past length.
2. The GC-scanning, alignment and bounds arguments written into the type's documentation, as
   `graph/index/nodeset.go` does. The prototype's versions are: `vptr` is always nil, a real slice
   base, or the zero-size base of a non-nil empty slice; the allocation's own type information
   decides element scanning; `unsafe.SliceData` of a same-typed slice guarantees alignment; and
   `unsafe.Slice(vptr, vcap)` stays inside one allocation.
3. Whether to keep the `vbk` byte. It costs no bytes, but deriving the backing from `kind` and
   `packedDate` removes a second discriminator that could fall out of sync.

**Neither option meets the original #2406 targets.** Those were < 20 B/edge at degree 8 and b < 120
B; the best measured result is 28.0 B/edge and b = 160 B. After this change, b is 96 B of column
plus 64 B of block. Reaching b < 120 would need either the 24 B `valid`/`idx` headers removed or
the block itself made smaller. That is outside this spike.

The decision is the user's. No implementation task has been created.

## 7. Commands

The prototypes live in a scratch copy produced by `git archive HEAD`. The tree paths are `head`,
`protoA`, `protoB` and `protoB2`.

```sh
# struct size (a scratch test in each tree)
go test -count=1 -run TestZZSize2409 -v ./graph/lpg/

# binaries
go test -c -tags threeway -o bin/memprobe_$v ./bench/memprobe/
go test -c -o bin/lpg_$v ./graph/lpg/

# degree sweep, per variant v, degree d in {2,8,32}, one process per probe, two repetitions
GOGRAPH_FSYNC_LATENCY=off PROBE_NODES=$((4000000/d)) PROBE_DEGREE=$d \
  bin/memprobe_$v -test.run '^TestProbe_EdgesTyped$' -test.v
GOGRAPH_FSYNC_LATENCY=off PROBE_NODES=$((4000000/d)) PROBE_DEGREE=$d \
  bin/memprobe_$v -test.run '^TestProbe_EdgesTypedWithProp$' -test.v

# column reads, ten interleaved rounds
for i in $(seq 1 10); do for v in head protoA protoB protoB2; do
  GOGRAPH_FSYNC_LATENCY=off bin/lpg_$v -test.run '^$' \
    -test.bench '^(BenchmarkEdgePropertyColumnFilter|BenchmarkEdgePropertyByHandle)$' \
    -test.benchmem -test.count=1 >> bench_$v.txt
done; done
benchstat head=bench_head.txt protoA=bench_protoA.txt protoB=bench_protoB.txt protoB2=bench_protoB2.txt

# prototype correctness
GOGRAPH_FSYNC_LATENCY=off go test -count=1 -skip '<the four temp-dir tests>' ./graph/lpg/
GOGRAPH_FSYNC_LATENCY=off go test -race -count=1 \
  -run 'EdgeProp|Column|Date|Shared|Fused|Sparse|EdgeHandle|Handle' ./graph/lpg/   # (b)
```
