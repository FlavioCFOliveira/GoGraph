# Memory audit: `rmp graph serve` on the `gograph` graph (GoGraph v0.17.2)

Task: rmp #3129, sprint #371. Opened 2026-11-12; the full-load measurements were taken on 2026-11-23.
Scope: measurement only. No GoGraph code was changed.

## Question and answer

`rmp graph serve -r gograph` (Groadmap v1.21.0, GoGraph v0.17.2) held 12.7 GB RSS for a 2.2 GB
snapshot. Where does every byte go?

Opening an unmodified copy of the graph through Groadmap's own open path reproduces the live server
exactly: physical footprint 10.3 GiB, peak 13.1 GiB (live server: 10.3 GB, peak 13.0 GB). The
11,084,523,864 B footprint splits into:

| Component | Bytes | Share of footprint |
|---|---:|---:|
| Live heap objects after GC | 4,340,200,296 | 39.2% |
| Free space inside in-use heap spans (`/memory/classes/heap/unused`) | 4,046,408,856 | 36.5% |
| Free heap pages Go cannot return to the OS (`/memory/classes/heap/free` after `debug.FreeOSMemory`) | 2,242,445,312 | 20.2% |
| Go runtime metadata, stacks, other | 356,332,640 | 3.2% |
| Unattributed residue | 99,136,760 | 0.9% |

Only 39% of the footprint is live data. 57% is free memory that stays charged to the process. That
free memory is what is left after the open allocates **218.6 GiB** in 47 s, 86% of it in one function.
RSS (13,561,840 KB) is higher than the footprint because it also counts 2,691,612,672 B of pages Go
has already released (`MADV_FREE_REUSABLE`, reported as "reclaimable" by `footprint`). The kernel
takes those pages back when it needs them.

## Causes ranked by bytes

Shares are of the 10.32 GiB footprint, and of the live heap where a row is live data. The live rows
come from the sampled heap profile (`inuse_space`, total 4,182.8 MiB against the exact HeapAlloc of
4,139.2 MiB, +1.1% sampling error). Source locations are GoGraph v0.17.2 unless marked otherwise.

| # | Cause | MiB | Footprint share | Live share | Location | Attribution |
|---|---|---:|---:|---:|---|---|
| 1 | Free space inside in-use spans, left by load-time garbage | 3,859.0 | 36.5% | — | garbage source: `graph/lpg/edge_property_column.go:539-565` (`edgePropCols.set`) | Size measured. The garbage source is measured (cause 1a); that this garbage produces the fragmentation is inferred. |
| 2 | Per-handle edge property bags, replayed from `edgehandles.bin` | 2,372.8 | 22.4% | 56.7% | `graph/lpg/edge_handle_durable.go:590-616` | Measured |
| 2a | — map tier: 9 properties per `GG_REL` edge exceed `smallBagMax = 8` (`propbag.go:94`), so every bag is promoted to a `map[PropertyKeyID]PropertyValue` | 1,245.6 | | | `graph/lpg/propbag.go:430` | Measured |
| 2b | — the 8-record stream buffer, kept alive after promotion because the map values alias it | 779.5 | | | `graph/lpg/propbag.go:487` | Measured; the alias is documented at `propbag.go:433-435` |
| 2c | — `map[edgeKey]instMap` per shard | 159.9 | | | `graph/lpg/edge_handle_durable.go:615` | Measured |
| 2d | — boxed string headers created on promotion (`PropertyValue{kind, v any}`) | 118.5 | | | `graph/lpg/property.go:118` via `propbag.go:286` | Measured |
| 2e | — per-handle `instMap` entries | 85.5 | | | `graph/lpg/instmap.go:129` | Measured |
| 3 | Free heap pages that cannot be returned to the OS | 2,138.6 | 20.2% | — | Go 1.27.3 `src/runtime/mgcscavenge.go:744-751` | Size measured. Cause read from the runtime source and not measured separately: darwin/arm64 physical pages are 16 KiB and Go pages are 8 KiB, and the scavenger releases only aligned runs of 2 free pages. A free 8 KiB page next to an in-use page is never returned. |
| 4 | Per-pair edge properties and node properties, replayed from `properties.bin` | 1,302.9 | 12.3% | 31.1% | `store/snapshot` `ApplyPropertiesToGraph` | Measured |
| 4a | — decoded string values (`string(raw)` copy) | 776.7 | | | `store/snapshot/properties.go:1112` | Measured |
| 4b | — per-pair columnar blocks | 353.4 | | | `graph/lpg/edge_property_column.go:541,563,723,1156,2008,2051` | Measured |
| 4c | — node property bags (96 B per node property) | 163.3 | | | `graph/lpg/property.go:406` → `propbag.go` | Measured |
| 5 | Go runtime metadata (mspan, GC, other), stacks | 339.8 | 3.2% | — | runtime | Measured |
| 6 | Per-handle edge labels | 259.8 | 2.5% | 6.2% | `graph/lpg/edge_handle_durable.go:552`, `instmap.go` | Measured |
| 7 | Edge-handle property values from the snapshot read, still referenced | 85.0 | 0.8% | 2.0% | `store/snapshot/edgehandles.go` `readEdgeHandleProp` → `properties.go:1112` | Size measured. The likely holder is the 9th property, which `propBag.set` stores straight into the map without copying (`propbag.go:482-485`). This is inferred from the code. |
| 8 | Unattributed residue | 94.5 | 0.9% | — | — | See [Residue](#residue) |
| 9 | Adjacency / CSR | 80.1 | 0.8% | 1.9% | `graph/adjlist/adjlist.go:980-999`, `reverse.go:134` | Measured |
| 10 | Recovered indexes (hydrated by the Cypher engine) | 45.6 | 0.4% | 1.1% | `cypher` `hydrateRecoveredIndex`, `graph/index/hash/index.go:1159` | Measured |
| 11 | Other live allocations (labels, mapper, constraints) | 36.5 | 0.3% | 0.9% | various | Measured |

### Cause 1a: the load-time transient

`graphstore.Open` allocates 223,805 MiB (218.6 GiB) in 516.9 M allocations and runs 58 GCs during the
open. The `alloc_space` profile attributes **188.2 GiB (86.1%)** to `edgePropCols.set`
(`graph/lpg/edge_property_column.go:539-565`). That block is immutable and holds one block per
source node (file header, lines 14-23). Every per-pair property set clones the whole block of its
source node (`clone` :723, `cloneCol` :1156) and then inserts into the cloned columns. One set
therefore copies O(degree × keys) bytes, and replaying a source node copies O(degree² × keys).

| Allocation site (flat) | GiB |
|---|---:|
| `insertStr` `edge_property_column.go:2110` | 41.9 |
| `cloneStr` `:2008` | 39.0 |
| `(*edgePropCols).clone` `:723` | 28.7 |
| `cloneU64` `:2051` | 26.3 |
| `insertI32` `:2103` | 20.1 |
| `insertU64` `:2036` | 18.9 |
| `cloneI32Idx` `:2146` | 11.4 |

At the end of the open, HeapAlloc is 12,053 MiB, of which 7,914 MiB is garbage that has not yet been
collected. HeapInuse peaks at 13,052 MiB, and the process footprint peaks at 14,050,404,696 B
(`/usr/bin/time -l`). After GC, 3,859 MiB of free space remains scattered across spans that still
hold live objects, and 2,139 MiB of free pages cannot be returned (cause 3).

### Steady state against transient

| Measurement (run 1) | MiB |
|---|---:|
| Load peak HeapInuse | 13,052.3 |
| Load peak HeapAlloc | 12,052.3 |
| Peak footprint (`/usr/bin/time -l`) | 13,399.5 |
| HeapAlloc after `runtime.GC()` | 4,139.2 |
| HeapInuse after GC | 7,998.1 |
| HeapIdle after GC | 5,061.3 |
| HeapReleased after `debug.FreeOSMemory()` | 2,922.7 |
| Sys | 13,399.2 |
| Footprint while held | 10,571.0 |
| RSS while held | 13,244.0 |

## Bytes per entity

Graph inventory: 144,210 nodes and 1,967,993 edges. 1,941,380 edges (98.6%) are `GG_REL` with 9
properties each. There are 17,528,679 per-handle edge properties, 17,529,369 per-pair edge
properties and 1,783,570 node properties.

| Metric | Bytes |
|---|---:|
| Footprint per edge | 5,632 |
| Live heap per edge | 2,205 |
| Per-handle edge property, resident (cause 2) | 141.9 per property, 1,264 per edge |
| Per-pair edge property, resident (causes 4a + 4b) | 67.6 per property |
| Node property, resident (cause 4c) | 96.0 per property, 1,188 per node |
| Per-handle edge labels (cause 6) | 138.4 per edge |
| Adjacency (cause 9) | 42.7 per edge |
| Average edge property value on disk | 42.6 |

## Duplication on disk and in memory

Measured on 2026-11-12 (task #3129 work log) by a streaming parse of a copy of the snapshot. Format
source: `store/snapshot/edgehandles.go:1-30`, `store/snapshot/properties.go:3-40`.

* `edgehandles.bin` (975,373,067 B) repeats every edge property that `properties.bin`
  (1,301,056,352 B) already stores per pair. 1,967,618 of 1,967,628 pairs have exactly one handle,
  and for 1,967,394 of them the per-handle property multiset is identical to the per-pair one. Both
  files carry 746.8 MB of edge property values.
* The duplication carries over into memory. The same values are resident as per-handle bags (cause 2,
  2,372.8 MiB) and as per-pair columns plus decoded strings (causes 4a and 4b, 1,130.1 MiB). Replaying
  the per-pair copy also produces the load-time transient (cause 1a).

## Residue

Footprint 11,084,523,864 B minus Go-retained memory (`/memory/classes/total` 14,050,079,840 B minus
`/memory/classes/heap/released` 3,064,692,736 B, which gives 10,985,387,104 B) leaves **99,136,760 B
(0.9%)**. Of this, 89,820,064 B sits inside the `Untagged` (Go heap) region, whose dirty size is
11,075,207,168 B. The rest is page tables (7.1 MB) and image data. The cause of the 89.8 MB is not
established.

## Reproducibility and variance

Two full loads were run on fresh APFS clones (run 2 on a second clone):

| Measurement | Run 1 | Run 2 |
|---|---:|---:|
| HeapAlloc after GC (MiB) | 4,139.2 | 4,139.1 |
| HeapInuse after GC (MiB) | 7,998.1 | 7,917.4 |
| Heap free not released (MiB) | 2,138.6 | 2,075.4 |
| Sys − HeapReleased (MiB) | 10,476.5 | 10,326.8 |
| TotalAlloc during open (MiB) | 223,805 | 223,804 |
| Peak footprint (B) | 14,050,404,696 | 13,810,968,824 |

The live heap and the allocation volume are deterministic. Figures that depend on fragmentation vary
by 1-3% between runs.

Cross-check against the fractional loads of 2026-11-12: those loads extrapolated a 4.9 GB live heap.
The full load measures 4,139 MiB, 15.5% lower, because growth is sublinear. This refutes the numeric
criterion of the task's hypothesis. The mechanism it proposed is confirmed: most of the footprint is
fragmentation plus pages that are not returned.

## Follow-up: rmp #3130, per-pair column clone removed

Measured on 2026-11-23 with the same harness, built against the working tree that contains the fix
(a copy of the Groadmap module with a `replace` directive), on a fresh APFS clone, go1.27.3.

The fix: `ApplyPropertiesToGraph` (`store/snapshot/properties.go`) now hands the records of each
source node to `lpg.Graph.RestoreEdgeProperties` as one run. That method rebuilds the node's columnar
block once with `edgePropColsBuilder` (`graph/lpg/edge_property_column.go`), which copies each column
at most once and writes the rest of the run into that private copy. `edgePropCols.set` is now a
one-set builder run, so online writes keep the same copy-on-write path. The on-disk format is
unchanged.

| Measurement | Before (run 1) | After | Change |
|---|---:|---:|---:|
| TotalAlloc during open (MiB) | 223,805 | 29,060 | −87.0% |
| `edgePropCols` path, `alloc_space` cumulative | 188.2 GiB | 1.08 GiB | −99.4% |
| HeapAlloc after GC (MiB) | 4,139.2 | 4,199.9 | +1.47% |
| HeapInuse after GC (MiB) | 7,998.1 | 7,765.1 | −2.9% |
| Load peak HeapInuse (MiB) | 13,052.3 | 13,148.3 | +0.7% |
| Footprint while held (B) | 11,084,523,864 | 11,047,283,104 | −0.3% |
| Peak footprint (B, `/usr/bin/time -l`) | 14,050,404,696 | 14,271,097,416 | +1.6% |
| Open time (s) | 47 | 24.8 | −47% |

The footprint did not fall. Removing 86% of the open's allocations left the footprint, the load peak
and the free space inside spans where they were. The inference in cause 1, that this garbage source
produces the fragmentation, is therefore **refuted**. The remaining 29,060 MiB of `alloc_space` is:

| Allocation path (cumulative) | MiB |
|---|---:|
| Per-handle bags: `SetEdgePropertyByHandleID` → `pushHandlePropVersion` (`clonePropBag`, `propBag.set`, `promote`) | 9,656 |
| Snapshot decode: `ReadProperties` 5,827 and `ReadEdgeHandles` 3,678 | 9,798 |
| Edge labels: `ApplyLabelsToGraph` → `SetEdgeRelTypeAtSlotByID` → `adjlist.setEdgeLabelSlotsAtTx` | 5,132 |
| Per-pair edge properties: `ApplyPropertiesToGraph`, including `edgePropColsBuilder.set` 1,106 | 2,665 |
| `mvcc.NewCommitInfo`, one per direct write | 774 |

The decoded snapshot readback is held live for the whole apply phase. That it drives the 13.1 GiB
peak and the fragmentation is plausible but not measured differentially.

## Follow-up: rmp #3132, what holds the open peak and the post-open free space

Measured on 2026-11-23 at HEAD `531297bd` (the #3130 fix applied), go1.27.3, on fresh APFS clones of
the same graph copy. Every figure below comes from a run; nothing is attributed by reading code alone.
Each row is marked **measured** (a profile, a span probe or a differential run shows it) or
**inferred**.

### Method

* A scratch copy of the GoGraph tree adds a hook after each open phase: snapshot decode
  (`LoadSnapshot`), mapper and CSR, labels, properties, edge handles, WAL replay, the end of
  `recovery.openCodec`, and in Groadmap's `graphstore.Open` after `openWAL`, `NewStore` and the Cypher
  engine (index hydration). At each hook the harness records `runtime.MemStats`, `runtime/metrics` and
  a span probe. With `-gcphase` it also forces `runtime.GC()` and writes a heap profile.
* The span probe is a function added to a scratch copy of the go1.27.3 runtime. With the world
  stopped it walks every in-use span and reports, per span class, the pages, slots and allocated slots.
  It also counts free 8 KiB pages whose 16 KiB physical page partner holds an in-use span.
* Differential runs use the same binary, switched by environment variable in the scratch copy:
  D1 clears each snapshot readback after its apply; D2 skips the per-handle MVCC pre-image
  (`pushHandlePropVersion`) on the restore path; D4 copies restored per-handle string values;
  S streams `properties.bin` and `edgehandles.bin` in chunks of 65,536 records instead of materialising
  them; G sets `GOGC`; SC forces `runtime.GC()` every N streamed chunks.
* Noise floor, two baseline runs (N1, N2): HeapInuse after GC differs by 2.0%, stranded pages by 5.1%,
  peak HeapInuse by 2.8%. The live heap after GC is 4,199-4,202 MiB in every run, whatever the switch.

### The open, phase by phase

Natural run N1 (no forced GC). Peak HeapInuse is 13,739.5 MiB at t = 23.2 s, **inside the edge-handle
apply**. Peak footprint (`/usr/bin/time -l`) is 14,876,077,000 B.

| Phase end | t (s) | HeapAlloc MiB | HeapInuse MiB | Live after forced GC (run G1) MiB | In-span free after forced GC (G1) MiB |
|---|---:|---:|---:|---:|---:|
| Decode (`LoadSnapshot`) | 4.98 | 4,982.7 | 5,127.1 | 4,571.0 | 445.2 |
| Mapper and CSR | 6.11 | 5,629.5 | 5,788.4 | 4,679.1 | 519.4 |
| Labels | 7.94 | 8,276.1 | 8,765.2 | 4,702.6 | 554.6 |
| Properties | 16.73 | 6,835.8 | 7,155.8 | 6,014.5 | 563.5 |
| Edge handles | 23.99 | 9,532.0 | 11,721.0 | **8,636.1** | **2,500.3** |
| WAL replay | 24.02 | 9,557.0 | 11,743.7 | 8,636.1 | 2,500.1 |
| End of `openCodec` (readback dead) | 24.04 | 9,557.1 | 11,743.7 | **4,171.8** | **3,507.8** |
| Engine (index hydration) | 24.68 | 9,756.1 | 11,925.9 | 4,216.3 | 3,491.4 |
| After `runtime.GC()` | 25.17 | 4,202.2 | 8,010.2 | 4,200.6 | 3,491.4 |

The WAL replay costs 0.03 s and 24.9 MiB of allocation and adds no free space: the store is already
consolidated, and everything below is produced by restoring the snapshot itself.

### What holds the peak

At the peak the heap holds three things (run N2: peak HeapInuse 13,361.6 MiB, HeapAlloc 12,892.0 MiB):

| Holder | MiB | Share of peak HeapInuse | Location | Attribution |
|---|---:|---:|---|---|
| Live graph structures built so far | 4,172 | 31% | per-handle bags, per-pair columns, adjacency (see causes 2, 4, 6, 9 above) | Measured (G1 profile at the edge-handle hook, minus the readback) |
| **Snapshot readback, still referenced** | **4,464** | **33%** | `snapshot.LoadedSnapshot` held by `openCodec` (`store/recovery/recovery.go`) until it returns | Measured (G1: live heap falls by 4,464 MiB when `openCodec` returns) |
| — `ReadEdgeHandles`: one `map[string]PropertyValue` per record | 1,466.9 | | `store/snapshot/edgehandles.go:510` | Measured (G1 profile) |
| — `ReadProperties`: one value buffer per record | 917.9 | | `store/snapshot/properties.go:973` | Measured |
| — `ReadProperties`: the `[]EdgePropertyEntry` slice | 874.0 | | `store/snapshot/properties.go:941` | Measured |
| — of the readback above, the properties and labels readback held **past its last use** | 1,948.7 | | `ReadProperties` 1,899.6 + `ReadLabels` 49.1, still live at the edge-handle hook after their applies ended | Measured (G1 profile at hook 06) |
| Garbage not yet collected | ~4,256 | 32% | allocation churn of the edge-handle apply (see the in-span table) | Measured as peak HeapAlloc minus live heap at that phase |
| Free space inside in-use spans | ~470 | 4% | | Measured as peak HeapInuse minus peak HeapAlloc |

Clearing each readback right after its apply (D1) lowers the peak HeapInuse to 10,097.0 MiB (−3.3 GiB)
and the peak footprint to 11,078,803,808 B. **Measured.**

### What the open leaves behind

After the open and `debug.FreeOSMemory()`, the baseline process (`vmmap --summary`, run F0) has a
physical footprint of 10.8G (peak 13.9G) for a live heap of 4,199.6 MiB. `runtime/metrics`:

| Component | MiB | Needed by the live graph? |
|---|---:|---|
| `/memory/classes/heap/objects` | 4,199.6 | yes |
| `/memory/classes/heap/unused` (free space inside in-use spans) | 3,836.2 | no |
| `/memory/classes/heap/free` (free pages not returned) | 2,622.1 | no |
| span and other runtime metadata | 345.5 | partly; it scales with the span count |

**#3129 cause 3 is measured.** The span probe counts 333,212 free 8 KiB pages whose 16 KiB physical page
is shared with an in-use span: 2,603.2 MiB. MemStats at the same instant give
`HeapIdle − HeapReleased = 2,603.4 MiB`. Every unreturned free byte is one of these stranded pages, so
`debug.FreeOSMemory` cannot return them, however often it runs.

The free space inside in-use spans, by size class (N1 after GC, total 3,808.0 MiB), with the sites
whose freed objects fill each class (after-GC profile, `alloc_space − inuse_space` per object size)
and the differential that removes it:

| Size class | In-span free MiB | Share | Freed by (alloc − inuse, MiB) | Removed by | Attribution |
|---|---:|---:|---|---|---|
| 352, 384, 416, 448 B noscan | 1,912.8 | 50.2% | per-handle pre-image clones `clonePropBag` `graph/lpg/mvcc_props.go:256` (2,306); stream-tier rebuilds `propBag.set` `graph/lpg/propbag.go:487` (1,554) | D2 −999, D1 −472, S2 −1,374 (vs N2) | Measured |
| 16 B noscan | 431.9 | 11.3% | per-value decode buffers `readLenPrefixedValue` `store/snapshot/properties.go:973` from `ReadProperties` (700) and `ReadEdgeHandles` (549) | S1 −316; unchanged by D1 and D2 | Measured |
| 32 B scan | 382.4 | 10.0% | one `mvcc.NewCommitInfo` per restored write, `graph/mvcc/mvcc.go:98` (598 in the edge-handle apply) | D2 −328 | Measured |
| 288, 320 B noscan | 549.9 | 14.4% | decoded strings of the readback (`ReadEdgeHandles` 971, `ReadProperties` 501) and pre-image clones (491) | S1 −196, S2 −212 | Measured |
| 16 B scan | 146.7 | 3.9% | decode-time small objects | S1 −109 | Measured |
| all other classes | 384.3 | 10.1% | | | Not attributed |

**#3129 cause 7 is measured.** Copying each restored per-handle string value (D4) drops the in-use
bytes attributed to `ReadEdgeHandles` from 93.0 to 18.0 MiB; the 18 MiB left are boxed numbers
(`graph/lpg/property.go:121,124`). The holder is the per-handle property bags, which keep the values
the snapshot read decoded.

### Redesign options for a restore that leaves nothing behind

Requirement (user, 2026-11-23): when the restore ends, it must hold no memory the server does not
need. The target is a footprint close to the live heap (4.2 GiB). All runs below rebuild the same
graph: after the open, `WriteLabels`, `WriteProperties` and `WriteEdgeHandles` produce identical size
and CRC32C for the baseline and for the SG prototype.

| Option (prototype) | Open s | Peak footprint B | HeapInuse after GC MiB | Stranded MiB | Footprint held | Attribution |
|---|---:|---:|---:|---:|---:|---|
| Baseline (N2) | 24.3 | 14,476,307,112 | 7,851.6 | 2,470.9 | 10.8G (F0) | Measured |
| Drop each readback after its apply (D1) | 24.0 | 11,078,803,808 | 7,267.5 | 1,694.2 | | Measured |
| No pre-image clone on the unpublished graph (D2) | 22.0 | 11,620,573,896 | 6,483.6 | 1,532.2 | | Measured |
| Stream properties and edge handles (S1) | 23.6 | 7,812,945,944 | 5,983.2 | 711.1 | | Measured |
| `GOGC=25` for the whole process (G25) | 27.0 | 10,956,431,616 | 6,232.2 | 1,166.0 | | Measured |
| Stream + no clone (S2) | 20.9 | 6,628,807,888 | 5,334.7 | 314.0 | | Measured |
| **Stream + no clone + `runtime.GC()` every 4 chunks (SC4)** | **24.0** | **5,592,961,512** | **4,772.0** | **87.9** | | Measured |
| Stream + no clone + `GOGC=25` (SG) | 22.7 | 5,485,482,424 | 4,660.2 | 76.3 | 4.8G (F1) | Measured |
| Separate consolidation process | +~24 | ≥ 14.5 GB in the child, plus the parent's own load | unchanged | unchanged | unchanged | Inferred |

* **Separate process.** The store is already consolidated (WAL replay: 0.03 s, 24.9 MiB), so a child
  that checkpoints hands the parent the same kind of snapshot, and the parent's restore of it is the
  baseline above. A Go heap cannot be passed between processes; only a new on-disk format that the
  parent maps without rebuilding (for example an mmap-able image) would avoid the rebuild, and that is
  a format redesign. Cost: one more 2.2 GB snapshot write and read, the exclusive store lock
  (`graphlock.AcquireExclusive`) handed from child to parent, and a child peak equal to today's open.
  A child crash leaves the previous snapshot valid, because the snapshot publish is already a
  crash-atomic three-step swap. **Inferred**; not prototyped.
* **Forced page release.** Already in the baseline (`debug.FreeOSMemory`); it cannot return the
  stranded pages. **Measured.**
* **Arena or region allocation.** Go has no supported arena API. **Not measured.**
* **Streaming decode.** Keeps CRC32C verification over the whole file; a mismatch fails the open
  before the graph is returned, so atomicity holds because nothing is published. One read of each file,
  as today. **Measured** in the scratch prototype.
* **No pre-image on the unpublished graph.** During recovery no reader or transaction can see the graph,
  so the MVCC pre-image and its commit record have no consumer. The prototype skips the whole
  `pushHandlePropVersion` call; the production change must keep online writes on the versioned path,
  as #3130 did for per-pair columns. **Measured** effect; the safe scope is **inferred**.
* **GC pacing inside the restore.** A collection every 4 streamed chunks equals `GOGC=25` within 2.5%
  without changing a process-global setting; the library must not set `GOGC` on its caller's behalf.
  **Measured.**

**Recommendation:** the combination of streaming decode, no pre-image on the unpublished graph, and
GC pacing inside the restore. Measured result: post-open footprint 4.8G (−55%), peak 5.5 GB (−62%), open
time unchanged, re-serialised graph byte-identical. The remainder after it is 461 MiB of in-span free
space, mostly noscan 288-384 B and 16 B from the per-value decode buffers
(`store/snapshot/properties.go:973`) and the per-record property map
(`store/snapshot/edgehandles.go:510`), which still die between live objects; decoding into a reused
buffer would address it (**inferred**). Lowering the live heap itself is the subject of #3131
(edge properties held twice: per-handle bags and per-pair columns, 3.9 GiB live together).

### Residue

* In-span free space in size classes not listed above: 384.3 MiB of 3,808.0 MiB (10.1%), not
  attributed to a site.
* The process footprint was read with `vmmap --summary` at 0.1G resolution; the difference between the
  footprint and the `runtime/metrics` total was not re-measured in this follow-up (#3129 measured it at
  0.9%).
* The streaming prototype is a measurement vehicle, not an implementation: it bypasses the
  `fileSystem` abstraction, skips the pre-image unconditionally, and was checked for equivalence only
  by re-serialisation.

## Follow-up: rmp #3133, per-slot label column copy removed

Measured on 2026-11-23 with the same harness, built against the working tree that contains the fix,
on fresh APFS clones of the same graph copy, go1.27.3 (run r2). A second run built with go1.27.4 (r1)
gave the same allocation figures.

The cause: `ApplyLabelsToGraph` (`store/snapshot/labels.go`) called
`lpg.Graph.SetEdgeRelTypeAtSlotByID` once per per-slot record. Each call reached
`adjlist.setEdgeLabelSlotsAtTx` (`graph/adjlist/adjlist.go`), which copies the node's whole label
column, so a node of degree d cost O(d²) bytes during the open.

The fix: `ApplyLabelsToGraph` hands the consecutive per-slot records of each source node to an
unexported lpg restore as one run, through `internal/lpgrestore`. The restore resolves every record's
canonical ordinal and makes one adjacency write for the run: an unexported adjlist method, reached
through the same package, copies the label column once, applies the per-record rule (free slot: write;
same type: no-op; other type: spill to the pair's overflow list) and publishes once. The result equals
one `SetEdgeRelTypeAtSlotByID` per record in file order. Online label writes are unchanged, no API is
exported, and the on-disk format is unchanged.

| Measurement | Before (#3130 run) | After (r2) | Change |
|---|---:|---:|---:|
| `adjlist.setEdgeLabelSlotsAtTx`, `alloc_space` cumulative (MiB) | 5,131.9 | 0 | −100% |
| Label column copies in the new adjlist write (MiB) | — | 19.0 | — |
| Per-slot restore path, cumulative (MiB) | 5,184.9 | 80.3 | −98.5% |
| `ApplyLabelsToGraph`, cumulative (MiB) | 5,213.2 | 113.8 | −97.8% |
| TotalAlloc during open (MiB) | 29,059.7 | 23,919.7 | −17.7% |
| HeapAlloc after GC (MiB) | 4,199.9 | 4,199.9 | 0.0% |
| Load peak HeapAlloc (MiB) | 12,681.7 | 12,853.5 | +1.4% |
| Peak footprint (B, `/usr/bin/time -l`) | 14,271,097,416 | 14,438,034,064 | +1.2% |
| Open time (s) | 24.8 | 23.2 | −6.5% |

The live heap is unchanged, as expected for garbage that died at once. The load peak and the peak
footprint did not fall: the open ran one collection fewer (17 against 18), and the peak moves with GC
timing (**inferred**; one run per configuration). Of the 80.3 MiB that remain on the restore path,
54.7 MiB are the per-run record slices of the lpg restore.

## Follow-up: rmp #3134, #3135 and #3136, a restore that leaves nothing behind

Measured on 2026-11-23 with the #3132 phase harness (span probe in a scratch go1.27.3 runtime,
phase hooks removed), built against the working tree at each stage and against an export of HEAD
`1501f1ba` (the #3133 fix applied) for the baseline, on a fresh APFS clone of the same graph copy per
run. The footprint is read with `vmmap --summary` while the store is held, after
`debug.FreeOSMemory`; stranded pages come from the span probe at the same instant. Every figure below
is **measured** unless marked otherwise.

The changes, all on the open path; online writes and the on-disk format are unchanged:

* **Streamed restore (#3134).** Recovery loads the snapshot through an unexported loader of
  `store/snapshot` that reads every component except `properties.bin` and `edgehandles.bin`. Two
  unexported restore functions then read each file once through the snapshot `fileSystem`, decoding
  and applying one record at a time into reused storage. `store/recovery` reaches all three through
  the module-private package `internal/snaprestore`, where `store/snapshot` registers them; no API
  is exported. The CRC32C still covers the whole file. A
  mismatch is known only after the last record has been applied, so recovery discards the graph on any
  restore error and returns the empty diagnostic graph, as the materialising loader did by failing
  before any apply. Corruption is reported in preference to the apply error it may cause.
* **Allocation-free field decode (part of #3134).** `encoding/binary.Read` allocates a scratch slice on
  every call. On this store those tiny objects stayed live inside 16 B blocks next to live strings
  (5,144,652 live objects attributed to `binary.Read` after GC in run s2). The record decoders now read
  fixed-width fields through `bufio.Reader.Peek`.
* **Per-handle restore without undo copies (#3135).** Each `edgehandles.bin` record is restored as
  one versioned write through `internal/lpgrestore`: the instance's property bag is built once, at its
  final size, and the MVCC pre-image of a restored instance is the absent bag, so no bag is cloned.
  Before, every property after the first cloned the whole bag (`clonePropBag`) and rebuilt it one
  record larger, each in its own transaction.

| Measurement | Baseline b0 (HEAD) | #3134 s1 | #3134 + #3135 s2 | + field decode s2b (3 runs) |
|---|---:|---:|---:|---:|
| Peak HeapInuse (MiB) | 14,074.1 | 6,783.2 | 5,128.8 | 4,752.2-4,779.3 |
| HeapInuse after GC (MiB) | 8,086.5 | 5,574.5 | 4,481.5 | 4,308.9-4,311.8 |
| Live heap after GC (MiB) | 4,199.2 | 4,205.0 | 4,196.3 | 4,131.4-4,132.6 |
| Stranded free pages (MiB) | 2,659.0 | 656.8 | 228.9 | 76.3-89.6 |
| TotalAlloc during open (MiB) | 23,915 | 15,910 | 8,426 | 7,616-7,623 |
| Edge-handle restore, `alloc_space` cumulative (MiB) | 14,121.5 | 11,384.8 | 3,805.9 | |
| Footprint held | 10.9G | 6.3G | 4.8G | 4.4G |
| Peak footprint (vmmap) | 14.1G | 6.8G | 5.2G | 4.8G |
| Open (s) | 23.1 | 21.3 | 16.4 | 14.95-14.99 |

* The baseline edge-handle figure is `ApplyEdgeHandlesToGraph` (10,390.3 MiB) plus the
  `ReadEdgeHandles` decode (3,731.2 MiB); the later figures are the whole streamed restore, decode
  included. Of the 3,805.9 MiB in s2, the per-handle writes are 2,751.8 MiB.
* After GC, `WriteLabels`, `WriteProperties` and `WriteEdgeHandles` produce the same size and CRC32C in
  every run: labels 48,964,362 B `8fbbe0c9`, properties 1,301,056,352 B `4ead59bf`, edge handles
  975,373,067 B `43d6d7d2`.
* The live heap falls by 64 MiB with the field decode. The scratch slices of `binary.Read` that shared
  a tiny block with a live string kept that block alive.
* The post-open footprint is 4.4G for a live heap of 4,132 MiB. Of the 6.2 GiB the baseline open left
  behind that the live graph does not need (in-span free space and stranded pages), about 177 MiB of
  in-span free space and 76-90 MiB of stranded pages remain.

GC pacing inside the streamed restore (#3136) was prototyped, measured and rejected. The prototype
forced one `runtime.GC()` every N chunks of 65,536 records, measured on top of s2b with N fixed in a
scratch copy:

| Pacing | Open s | Peak HeapInuse MiB | HeapInuse after GC MiB | Stranded MiB | Footprint held / peak |
|---|---:|---:|---:|---:|---|
| none (s2b, 3 runs) | 14.95-14.99 | 4,752-4,779 | 4,308.9-4,311.8 | 76.3-89.6 | 4.4G / 4.8G |
| every 16 chunks (2 runs) | 15.66-15.76 | 4,966-4,967 | 4,294.7-4,294.8 | 182.0-183.5 | 4.5G / 5.0G |
| every 8 chunks (2 runs) | 16.30-16.69 | 4,703 | 4,261.7-4,262.4 | 77.4-77.5 | 4.4G / 4.7G |
| every 4 chunks (2 runs) | 17.97-17.98 | 4,569 | 4,240.4-4,241.0 | 27.2-27.3 | 4.3G / 4.6G |

Without pacing, the open already meets the #3136 memory targets (HeapInuse after GC ≤ 4.9 GiB,
stranded pages ≤ 150 MiB, footprint held ≤ 5.2 GB). Pacing every 8 chunks saves 47 MiB of HeapInuse
at +9 to +11% open time. Pacing every 4 chunks saves 69 MiB and 55 MiB of stranded pages at +20%.
Pacing every 16 chunks raises the stranded pages and the peak, reproducibly. The garbage that pacing
removed in the #3132 prototype came from the per-record maps, the per-value buffers and the bag
clones, which the open no longer allocates (**inferred** from the profiles). On this evidence the
user rejected pacing (2026-11-23): the restore forces no collection, and the pacing code was removed.

## Follow-up: rmp #3139, checkpoint verification streamed

Measured on 2026-11-23 with the same harness plus one step: after the open, a
`checkpoint.Checkpointer` wired as Groadmap's server wires it runs one `RunCheckpoint`, while
`runtime.MemStats` is sampled every 10 ms. HEAD `9fc3bea9` is compared against the working tree, on a
fresh APFS clone per run.

The change: `snapshot.VerifySnapshotReadable`, the check the checkpointer runs on each new snapshot
before it truncates the write-ahead log, now parses the snapshot with the streamed reader recovery
uses. `properties.bin` and `edgehandles.bin` are read record by record into reused buffers, with the
same structural checks and a CRC32C over each whole file, and are never decoded whole. A corrupt
snapshot is still refused before any truncation, and the publish swap is unchanged.

| Run | Checkpoint s | Peak HeapInuse MiB | Peak HeapAlloc MiB | TotalAlloc MiB |
|---|---:|---:|---:|---:|
| HEAD (2 runs) | 10.43-12.88 | 13,623.9-14,480.5 | 13,372.7-14,275.2 | 23,275.1 |
| Working tree (2 runs) | 9.28-9.55 | 12,652.8-13,419.9 | 12,391.2-13,158.8 | 16,174.6 |

The checkpoint's peak HeapInuse fell by 971-1,061 MiB, run by run. The verification phase alone fell
by 3,909 MiB, from 13,637.8 to 9,729.3 MiB, in phase-instrumented runs (a hook at capture start and
end, write end and verify end). The whole-checkpoint peak is now set by the capture phase: 12,987.5
MiB at HEAD and 12,673.4 MiB in the working tree, where the snapshot image is built in memory. During
the verification the heap still holds that image, about 4.2 GiB, on top of the live graph
(**inferred** from HeapAlloc levels, not profiled). Lowering the checkpoint peak further needs the
capture image released after the write, and the capture streamed to disk instead of built whole;
neither is in #3139's scope.

## Follow-up: rmp #3144 and #3044, the checkpoint capture and the label decode

Measured on 2026-11-23 with the #3139 checkpoint harness, on the working tree at `e69e50e2`, with a
hook at capture start, CSR built, capture built, write end and verify end. A forced GC and a heap
profile were taken at each hook, so the peaks are lower than in a natural run.

| Hook | t s | Peak HeapInuse since previous hook MiB | HeapAlloc after forced GC MiB |
|---|---:|---:|---:|
| Capture start | 0 | 4,311 | 4,132.6 |
| CSR built | 0.27 | 4,359 | 4,178.8 |
| Capture built | 7.90 | 11,310.5 | 6,517.5 |
| Write end | 9.12 | 7,775.4 | 4,132.6 |
| Verify end | 11.15 | 6,698.9 | |

* The capture leaves a live image of 2,338.7 MiB: `properties.bin` 1,290.6 MiB (the join of its
  in-memory chunks) and `edgehandles.bin` 1,048.6 MiB (held in a `bytes.Buffer`). **Measured.**
* At the end of the write the image is no longer referenced: a forced GC returns the heap to the
  4,132.6 MiB base. The ~4.2 GiB above the base seen during verification in the #3139 section is
  uncollected garbage, so that inference is **refuted**.
* The capture allocates 14,946.6 MiB. Of this, 5,533.5 MiB materialises every edge-property record
  before writing, 3,117.0 MiB materialises every edge-handle record, 2,098.3 MiB is the
  `bytes.Buffer` doubling, and 2,577.6 MiB is the chunks and their join. **Measured** (alloc_space
  difference between the two profiles).
* With a live heap of 4.13 GiB, the GC pacer (GOGC=100) lets the heap reach about 8.3 GiB before
  it collects. A capture that allocates more than about 3.4 GiB therefore peaks near or above that
  figure, whatever it keeps live. Lowering the checkpoint peak below 7.5 GiB needs that allocation
  cut by about 77%, or collections forced inside the capture (**inferred**; the options are recorded
  on #3144).

Label decode (#3044). The gograph `labels.bin` (48,964,362 B) holds 151 label strings, 144,211 node
records and 1,967,996 per-slot edge records; it holds no bitmaps. `snapshot.ReadLabels` decodes it in
121.8-126.7 ms (median 123.1 ms, 10 runs). Each decode allocates 197,014,224 B in 8,160,873 objects
and keeps a 51,500,032 B readback. That is 0.8% of the 15 s open and 1.2% of the live heap. The
readback is freed when recovery returns. **Measured.**

## Follow-up: rmp #3144, the checkpoint capture without transient copies

Measured on 2026-11-23 with the #3139 checkpoint harness (one checkpoint after the open), comparing
an export of `e69e50e2` with the working tree, on a fresh APFS clone per run.

The change keeps the capture in memory and keeps the rule that the MVCC horizon is released before
the snapshot is written. It removes the transient copies the #3144 profile attributed:

* Edge-property and edge-handle records are serialised straight into in-memory chunks as the walk
  reaches them; they are no longer materialised as record slices first. Edge-handle records name
  their labels and keys by provisional indices, which are rewritten in place to the sorted tables'
  indices once every name is known.
* No `bytes.Buffer` doubling, and no join of the chunks into one slice: the image is kept as chunks
  and written chunk by chunk.
* Edge handles are captured first, while the image is still empty.
* A `runtime.GC()` runs at each of the four component boundaries of a checkpoint's capture, and once
  more after the write, before the snapshot is verified. GOGC and GOMEMLIMIT are not changed.

| Run | Checkpoint s | Peak HeapInuse MiB | Peak HeapAlloc MiB | TotalAlloc MiB |
|---|---:|---:|---:|---:|
| `e69e50e2` (2 runs) | 9.80-10.39 | 12,658.5-12,666.2 | 12,396.3-12,404.9 | 16,174.6 |
| Working tree (2 runs) | 9.22-9.64 | 6,846.0-6,846.7 | 6,620.6-6,621.5 | 5,552.9 |

* The checkpoint's peak HeapInuse fell from 12.4 GiB to 6.69 GiB, below the 7.5 GiB target. The
  checkpoint got 4-7% faster. **Measured.**
* Each forced collection takes 200.6-245.2 ms at a live heap of 4.1-6.4 GiB, 1.07 s for all five.
  The checkpoint still got faster because it allocates 10,622 MiB less. **Measured.**
* The published snapshot is byte-identical: in both pairs of runs, all 44 manifest entries (9
  component files and 35 index payloads) have the same size and CRC32C, and every other manifest
  field except `created_at` is identical. **Measured.**

## Limits

* The heap profile is sampled (`MemProfileRate` default, 512 KiB). Its rows carry about ±1% error
  against the exact HeapAlloc.
* The harness measures right after the open. A long-running server also allocates per statement; that
  is outside this audit. The live server's footprint (10.3 GB, observed at 9 m 10 s uptime) matches
  the harness, so statement traffic did not change the picture in that window.
* Causes 1 (link to fragmentation), 3 (alignment mechanism) and 7 (holder) were attributed from code
  in #3129. The #3130 follow-up refuted cause 1's link; the #3132 follow-up measured causes 3 and 7.
* Measured on a real disk, not the RAM drive. Memory figures do not depend on the storage medium; the
  open time (47 s) does.

## Reproduce

Environment: Apple M4, 10 cores, 32 GiB RAM, 16 KiB pages, macOS 27.2.1, go1.27.3 (the toolchain
`rmp` v1.21.0 is built with). `GOGC`, `GOMEMLIMIT` and `GODEBUG` are unset, as in the live server.
A full load needs about 14 GB of free memory; check `memory_pressure` first.

```sh
W=/path/to/scratch          # any scratch directory on disk
mkdir -p $W/runs

# 1. An APFS clone of the graph. Never point the harness at ~/.roadmaps/<name>/graph itself.
cp -c -R ~/.roadmaps/gograph/graph $W/graphcopy

# 2. Groadmap v1.21.0 source (origin f5526d71). It requires GoGraph v0.17.2,
#    h1:E0A2wK9JME5yPm1o9uZHKrSCM0mSO5kYavOqq3EtTug=, the same module hash as the rmp binary.
#    The harness lives inside the module because graphstore is an internal package.
D=$(go mod download -json github.com/FlavioCFOliveira/Groadmap@v1.21.0 | sed -n 's/.*"Dir": "\(.*\)".*/\1/p')
cp -R "$D" $W/groadmap && chmod -R u+w $W/groadmap
mkdir -p $W/groadmap/cmd/gograph-memaudit-harness
# write main.go below into that directory, then:
(cd $W/groadmap && GOTOOLCHAIN=go1.27.3 go build -o $W/gograph-memaudit-harness ./cmd/gograph-memaudit-harness)

# 3. Full load. While READY is held, capture the process from another shell.
/usr/bin/time -l $W/gograph-memaudit-harness -dir $W/graphcopy -out $W/runs/full1 -hold 240s > $W/runs/full1.log 2>&1
#   vmmap --summary <pid>;  footprint <pid>;  footprint --json $W/runs/fp.json <pid>

# 4. Profiles.
go tool pprof -sample_index=inuse_space -top -nodefraction=0 $W/runs/full1/heap.pprof
go tool pprof -sample_index=inuse_space -top -lines -nodefraction=0 $W/runs/full1/heap.pprof
go tool pprof -sample_index=inuse_space -top -cum -nodefraction=0 $W/runs/full1/heap.pprof
go tool pprof -sample_index=alloc_space -top -lines -nodefraction=0 $W/runs/full1/heap.pprof
```

Harness (`cmd/gograph-memaudit-harness/main.go`):

```go
// Command gograph-memaudit-harness opens a Groadmap graph directory through
// the production open path (internal/graphstore.Open) and reports memory.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"runtime/pprof"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/FlavioCFOliveira/Groadmap/internal/graphstore"
)

const mb = 1 << 20

func ms(tag string) runtime.MemStats {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	fmt.Printf("%-16s HeapAlloc=%.1fMB HeapInuse=%.1fMB HeapIdle=%.1fMB HeapReleased=%.1fMB HeapSys=%.1fMB Sys=%.1fMB StackInuse=%.1fMB MSpanInuse=%.1fMB GCSys=%.1fMB OtherSys=%.1fMB HeapObjects=%d NumGC=%d TotalAlloc=%.1fMB Mallocs=%d\n",
		tag, f(m.HeapAlloc), f(m.HeapInuse), f(m.HeapIdle), f(m.HeapReleased), f(m.HeapSys), f(m.Sys),
		f(m.StackInuse), f(m.MSpanInuse), f(m.GCSys), f(m.OtherSys), m.HeapObjects, m.NumGC, f(m.TotalAlloc), m.Mallocs)
	return m
}

func f(v uint64) float64 { return float64(v) / mb }

func maxRSS() float64 {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return float64(ru.Maxrss) / mb // bytes on darwin
}

func dumpMetrics(path string) {
	descs := metrics.All()
	s := make([]metrics.Sample, 0, len(descs))
	for _, d := range descs {
		if d.Kind == metrics.KindUint64 {
			s = append(s, metrics.Sample{Name: d.Name})
		}
	}
	metrics.Read(s)
	fh, _ := os.Create(path)
	defer fh.Close()
	for _, x := range s {
		fmt.Fprintf(fh, "%s %d\n", x.Name, x.Value.Uint64())
	}
}

func main() {
	dir := flag.String("dir", "", "graph directory (a clone)")
	out := flag.String("out", "", "output directory")
	hold := flag.Duration("hold", 0, "keep the loaded store alive this long (for vmmap/footprint)")
	flag.Parse()
	_ = os.MkdirAll(*out, 0o755)
	fmt.Printf("pid=%d go=%s GOGC=%q GOMEMLIMIT=%q\n", os.Getpid(), runtime.Version(), os.Getenv("GOGC"), os.Getenv("GOMEMLIMIT"))

	// Load-time sampler: peak HeapInuse / HeapAlloc / HeapSys every 50 ms.
	var stop atomic.Bool
	var pkInuse, pkAlloc, pkSys uint64
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stop.Load() {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
			pkInuse, pkAlloc, pkSys = max(pkInuse, m.HeapInuse), max(pkAlloc, m.HeapAlloc), max(pkSys, m.HeapSys)
			time.Sleep(50 * time.Millisecond)
		}
	}()

	ms("before-open")
	t0 := time.Now()
	st, err := graphstore.Open(*dir)
	if err != nil {
		fmt.Println("open:", err)
		os.Exit(1)
	}
	el := time.Since(t0)
	stop.Store(true)
	<-done
	fmt.Printf("open-elapsed=%s liveOrder=%d\n", el, st.Graph().LiveOrder())
	fmt.Printf("load-peak HeapInuse=%.1fMB HeapAlloc=%.1fMB HeapSys=%.1fMB maxRSS=%.1fMB\n", f(pkInuse), f(pkAlloc), f(pkSys), maxRSS())
	ms("after-open")
	dumpMetrics(filepath.Join(*out, "metrics-after-open.txt"))

	runtime.GC()
	ms("after-GC")
	if fh, err := os.Create(filepath.Join(*out, "heap.pprof")); err == nil {
		_ = pprof.Lookup("heap").WriteTo(fh, 0) // reflects the GC just completed
		fh.Close()
	}
	debug.FreeOSMemory()
	ms("after-FreeOSMem")
	dumpMetrics(filepath.Join(*out, "metrics-after-free.txt"))
	fmt.Printf("maxRSS=%.1fMB\n", maxRSS())
	fmt.Println("READY")
	time.Sleep(*hold)
	ms("after-hold")
	runtime.KeepAlive(st)
}
```

The harness prints `MB` for binary megabytes (MiB). The process does not call `Close`, so the clone is
left as it was found; run 1's clone was verified to have the same file sizes and mtimes as the source
after the open.
