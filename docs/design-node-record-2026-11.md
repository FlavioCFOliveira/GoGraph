# Design spike: a per-node record against two sharded hash maps (rmp #2405)

> **Historical (rmp task 3495, 2026-12-16).** This spike concerns the node representation of the in-memory engine, which sprint 382 removed (D642). It does not describe the current code. Nodes are now 128-byte records of nodes.bin: [`storage-format-v1.md`](storage-format-v1.md) §8.

Status: **spike — recommendation for the user's decision.** No implementation task exists. This
is an architecture change under CLAUDE.md's decision-autonomy rule.

Date: 2026-11-23. Code measured: HEAD `2d2a6614` (scratch copy), go1.27.4, darwin/arm64, Apple
M4 (10 cores), 32 GiB. Companion measurement: `docs/benchmarks/node-growth-peak-2026-11-23.md`
(rmp #2407). Raw output and the throwaway harness:
`docs/benchmarks/node-growth-peak-2026-11-23-raw/` (`proto2405_test.go.txt` is the harness. It
was compiled and run as `graph/lpg/proto2405_test.go` in the scratch copy only).

## 1. Objective

**Macro objective.** Hold a node's labels and properties at the smallest resident cost that
keeps every Compliance Mandate intact: the same per-stripe concurrency (no globally shared line
on the read path), the sparse MVCC side-maps, correct tombstoning on removal, and unchanged
snapshot and WAL formats.

**Micro objectives.** Point reads `hasLabel(id, lid)` and `getProp(id, key)`. Writes that add a
label or set a property under one stripe lock. Per-node bytes that do not swing with the swiss-map
load factor. No regression in write or read throughput at 1, 8 and 64 goroutines.

## 2. What is there today

* `graph/lpg/lpg.go:283` `propMapShards = 256`. `nodeLabelShard{m map[NodeID]labelBag; d …; mu}`
  (`lpg.go:307`) and `nodePropShard{m map[NodeID]propBag; d …; mu}` (`lpg.go:291`). The shard is
  `id & 255` (`lpg.go:2160-2165`).
* `labelBag` is 40 B (`labelbag.go:54`). `propBag` is 32 B: a byte stream plus a promotion map
  pointer (`propbag.go:330`).
* `graph.NodeID` is `idx<<8 | mapperShard` (`graph/mapper.go:919`). The lpg stripe therefore
  **equals** the Mapper shard, and inside a stripe `id>>8` is the Mapper's dense intra-shard
  index. The Mapper issues no id twice (`mapper.go:457`). Its `reverse` table is already a dense
  array indexed by that index, with holes and a paged tail whose pages are freed once every slot
  in them is a hole (`mapper.go:222-241`). A dense per-stripe record array therefore needs no new
  identity scheme. It mirrors a structure the Mapper already has.

**Baseline, measured.** `bench/memprobe` (`-tags=threeway`), 1,000,000 string-keyed nodes, live
heap delta: 1 label + one 9-char string property **327.71 B/node** (the 2026-08-11 audit measured
375.35). Label only: 210.94. Mapper only: 93.43. Heap profile: `setNodeLabelInfo` 101.87 MiB,
`setNodePropertyInfo` 94.81 MiB flat. The two maps are still about 63% of the node.

## 3. Prior art, read from source at pinned commits

| Engine (commit, licence) | Node layout | Evidence |
|---|---|---|
| **Memgraph** `3814651` (BSL 1.1) | One `Vertex` object, `static_assert(sizeof(Vertex) == 80)`: `gid`, `small_vector<LabelId>` labels, in/out edge `small_vector`s, a `PropertyStore` and an `RWSpinLock`. The delta pointer is packed with the deleted flag (`PointerPack<Delta,2>`). Vertices live in a skip list keyed by gid. | `src/storage/v2/vertex.hpp:32-73`. `small_vector` inline capacity is `sizeof(T*)/sizeof(T)` = 2 labels (`src/utils/small_vector.hpp:584,599-605`). `PropertyStore` buffer is `std::array<uint8_t, 4+8>` = 12 B (`property_store.hpp:201`). `SkipListDb<Vertex> vertices_` (`inmemory/storage.hpp:1031`). |
| **Neo4j** `2994b43` (GPLv3) | A fixed 15-byte node record, addressed by id (record id × size): in-use byte, next-rel, next-prop, 5 bytes of inlined labels, an extra byte. Properties are a separate chain of records. | `community/record-storage-engine/…/format/standard/NodeRecordFormat.java:31-32,55-70`. |
| **Kùzu** `89f0263` (MIT) | Node tables are columns in node groups of 2^17 rows, addressed by node offset (`offset >> NODE_GROUP_SIZE_LOG2`). MVCC version info is allocated lazily per vector, so it is sparse. | `CMakeLists.txt:126-128`, `src/include/storage/storage_utils.h:57-60`, `src/include/storage/table/version_info.h:58-61`. |

**What transfers.** All three address a node by a dense id or a pointer, and none of them hashes
per attribute family. Memgraph and Neo4j inline the dominant small-label case (2 labels and
5 bytes respectively). Kùzu shows that sparse, lazily allocated version information beside a
dense table is an established design.

**What does not transfer.** Memgraph's per-vertex spin lock and delta pointer (GoGraph stripes
its locks, and measured its read path free of shared lines). Neo4j's on-disk record and
page-cache premise (GoGraph's in-memory engine is `graph/lpg`). Kùzu's columnar batch premise.
No code was copied: Neo4j is GPLv3 and Memgraph is BSL. Only the structural idea is used.

## 4. Options and their measured cost

Four throwaway stores were built in one test file. They use the **real** `labelBag`, `propBag`
and `PropertyValue` code, and NodeIDs issued by the **real** `graph.Mapper` with the audit's
`__cx_<hex>` keys:

* **cur:** a faithful replica of today's layout. At N = 1M the replica measures 327.27 against
  327.71 for the real lpg.
* **(a) merged:** one 256-stripe `map[NodeID]struct{labelBag; propBag}` (72 B value).
* **(b) dense:** each stripe holds a segmented array of `struct{labelBag; propBag}`, indexed by
  `id>>8`. Segments are 8, 8, 16, …, 512 records, then 1024-record segments. Growth never copies a
  record.
* **(b′) compact:** the same array with a 40-byte record. The property stream is inline, the
  single label is inline, and an overflow pointer is allocated only for multi-label nodes or a
  promoted property map.

`TestProto2405_Equivalence` checks the four stores against each other: 5000 nodes, 1–12 labels,
1–20 properties, including promotion to a map. All four answer identically.

### 4.1 Per-node bytes (live heap, 2×GC + FreeOSMemory; 1 label + one 9-char string property)

The map stores swing with the load factor, so a single N misleads. N was swept from 1.0M to 2.0M
in 0.1M steps, which covers one full growth period. Attribute bytes are the total minus a
mapper-only run at the same N.

| Store | Attribute B/node, min–max | **mean** | vs cur | Whole node incl. mapper, mean | At N=1M |
|---|---:|---:|---:|---:|---:|
| cur (today) | 141.8–245.7 | **189.3** | — | 268.7 | 327.3 |
| (a) merged | 122.4–210.2 | **162.6** | −14% | 242.0 | 293.5 |
| (b) dense | 90.4–103.3 | **95.4** | −50% | 174.8 | 186.1 |
| (b′) compact | 57.4–64.4 | **60.0** | −68% | 139.4 | 151.6 |

* Label-only nodes at 1M (whole node): cur 210.4, merged **277.6** (worse than cur, because every
  node pays the empty propBag slot), dense 170.0, compact 135.6.
* Small graphs (attribute bytes for the whole store): at 256 nodes cur 173.1 KiB, merged 142.9,
  dense 129.1, compact 77.6. At 25,600 nodes 3679 / 3368 / 2999 / 1832 KiB. No option raises the
  per-graph floor.
* For context, Memgraph's measured figure for the same shape in the 2026-08-11 audit is 147.34
  B/node for a three-property node, and the compact record lands in that range for one property.
  That is a cross-engine comparison of different shapes, so it is **indicative only**.

### 4.2 Concurrent write and read throughput (benchstat, count=6, every Δ p=0.002 unless marked)

One op is 1 Mi nodes, split over G goroutines on disjoint id ranges (writes) or random ids
(reads and updates).

| ns per node | G1 | G8 | G64 |
|---|---:|---:|---:|
| **Fresh insert** (label + prop, growth included): cur | 292.7 | 93.5 | 84.4 |
| merged | 212.6 (−27%) | 77.3 (−17%) | 66.8 (−21%) |
| dense | 36.8 (−87%) | 22.8 (−76%) | 24.1 (−71%) |
| compact | 33.9 (−88%) | 18.7 (−80%) | 19.7 (−77%) |
| **In-place update** (preloaded, random, no growth): cur | 418.0 | 92.9 | 76.4 |
| merged | 314.5 (−25%) | 83.2 (−10%) | 65.3 (−15%) |
| dense | 231.5 (−45%) | 48.4 (−48%) | 39.1 (−49%) |
| compact | 228.1 (−45%) | 46.9 (−50%) | 38.7 (−49%) |
| **Read** (hasLabel + getProp, preloaded, random): cur | 207.7 | 50.2 | 46.1 |
| merged | 209.6 (~, p=0.065) | 45.2 (−10%) | 39.2 (−15%) |
| dense | 154.2 (−26%) | 32.9 (−34%) | 26.8 (−42%) |
| compact | 149.8 (−28%) | 31.3 (−38%) | 25.4 (−45%) |

Bytes allocated per 1 Mi fresh inserts: cur 430.0 MiB, merged 368.6, dense 97.6, compact 61.2.
The map stores allocate about 2.3× what they keep. Allocations per read are identical in all
four stores: one, the boxed `PropertyValue`, unchanged.

**No option costs concurrency.** All four keep the same 256 stripe locks. Merged, dense and
compact take one stripe lock for a label-plus-property write where cur takes two. Read and write
scaling from G1 to G64 is preserved or improved in every option.

**Limits of the prototype.** The stores carry the sparse `d` maps but never populate them. The
MVCC conflict test, delta push and index maintenance of the real write path are absent. They add
the same work to every option, so they shrink the relative gap without reversing it. That is
**inferred**: it was not measured.

## 5. MVCC side-maps, tombstones and durable formats under each option

| | (a) merged | (b) dense / (b′) compact |
|---|---|---|
| **MVCC side-maps** (`nodeLabelShard.d`, `nodePropShard.d`, `hasD`; `mvcc_labels.go`, `mvcc_props.go`) | Kept as sparse per-stripe maps. They could be merged into one map, but they stay sparse and nil until the stripe's first delta. Reclaim (`mvcc_reclaim.go:66,127`) and abort release (`mvcc_abort_release.go:149-157`) walk one stripe array instead of two. | Kept **unchanged** as sparse per-stripe maps keyed by NodeID. Memgraph's alternative is a delta pointer in every record (`vertex.hpp:65`). On a dense record that costs exactly +8 B per node (40 → 48 B for compact; **arithmetic, not measured**), paid by graphs that never write. Recommendation: keep the sparse maps, as the existing comments at `lpg.go:293-297,309-313` argue and as Kùzu's lazy `vectorsInfo` does. |
| **Tombstones / removal** (`lpg.go:5652` deletes the map entry once the bag is empty) | Same as today: `delete` on one map. Swiss maps never shrink, but freed slots are reused by later keys, so the footprint is bounded by peak live nodes. | Removal **zeroes the record in place**. Because the Mapper never reissues an id (`mapper.go:457`), a dense array grows with ids ever issued, not with live nodes. A create/delete churn workload would grow without bound unless fully dead segments are freed. That would violate the "no unbounded growth" mandate. **Requirement:** mirror the Mapper's tail policy (`mapper.go:232-241`), with a per-segment live count (4 B per 1024 records) and release of a segment when it reaches zero. Today the Mapper's own `reverse` table already pays 16 B per string-keyed hole, so this is not a new class of cost. |
| **Snapshot format** | Unchanged. Capture walks `Mapper().Walk` and reads each node through `NodeLabelsByID` / `NodePropertiesByIDFunc`, then sorts the records (`store/snapshot/labels.go:411,467`, `properties.go:528-534`). The format does not depend on the in-memory layout. | Unchanged, for the same reason. Restore re-applies through the same lpg setters. |
| **WAL format** | Unchanged: the WAL logs logical operations (the label and property setters), not map images. | Unchanged. |
| **Code blast radius** (non-test references to the shard arrays and accessors in `graph/lpg`) | 48 references in 12 files, each followed by one or more `.m` accesses (`lpg.go` 15, `mvcc_abort_reclaim.go` 6, `snapshot_read.go` 5, `mvcc_reclaim.go` 4, `introspect.go` 4, others 2 each). Every `sh.m[id]` becomes a field access on the merged value. | The same sites. Map lookup becomes `segOf(id>>8)`, and every "range over map" becomes a range over segments that skips zero records (`introspect.go`, reclaim sweeps). |

## 6. Recommendation (for the user's decision)

**Recommend option (b′), the compact dense record, with segment release on full death and the
MVCC side-maps kept sparse.**

* It is the only option that removes the swiss-map multiplier rather than shaving it. Attribute
  cost drops from 189 to 60 B/node on average (−68%), and the whole node from about 269 to
  139 B/node. The figure is flat in N, so it closes the lumpiness finding (audit F6) for the
  attribute store.
* Write throughput rises 4–9× on inserts and 2× on updates, and reads speed up by 26–45%, at 1, 8
  and 64 goroutines. The 256-stripe lock structure and its read-path properties are unchanged.
* Durable formats are untouched, so ACID recovery code is not in the blast radius. Correctness risk
  is confined to the 48 in-package accessor references (12 files) and the new segment-release path.
* Option (a) is not recommended. Its saving is small (−14%), it is **worse** for label-only nodes
  (+32%), and it buys only the one-lock-per-write gain, which (b′) also delivers.
* Option (b), dense with today's bags, is a stepping stone. It captures −50% with less new code,
  because the bag types are unchanged, and it can be refined into (b′) later.

**Decisions reserved to the user:**

1. Which option to implement: (b′) recommended, (b) the conservative alternative, or none.
2. Whether segment release (bounded memory under create/delete churn) is mandatory in the first
   delivery. It is recommended mandatory, because without it a churn workload grows without
   bound.

## 7. Not verified

* The prototypes omit the MVCC write path. Its effect on the relative gaps is inferred, not
  measured.
* The +8 B/node figure for an in-record delta pointer is arithmetic, not measured.
* The Memgraph comparison mixes shapes from a different audit and is indicative only.
* Measurements were taken on darwin/arm64 only. Linux and amd64 were not run.
