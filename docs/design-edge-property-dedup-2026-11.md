# Design: one representation for edge properties (rmp #3131)

Task: rmp #3131 (SPIKE), sprint #371. Date: 2026-11-23. Code base: `1501f1ba`.
Status: **draft, stages 1 and 2 complete.** Representation analysis: graph-theory-expert.
Storage, recovery and ACID review: storage-engine-auditor, in [Storage, recovery and ACID](#storage-recovery-and-acid).
The choice of option belongs to the user and is recorded on the task.

Every figure is marked **measured** (a run, a profile or a benchmark in this project produced it),
**derived** (arithmetic on measured figures) or **inferred** (reasoned from code or sources, not
measured).

## Question and answer

Every edge property of the gograph graph is held twice: per relationship (per-handle property bags)
and per endpoint pair (per-slot columns), in memory and on disk. Which single representation should
hold it?

**Recommendation: option A, slot-authoritative columns with a handle-to-slot index.** The per-slot
columnar block that already lives in every adjacency entry becomes the only home of edge properties:
the cell at a slot is the property of the relationship whose handle sits in that slot. The
per-handle bags are retired.

| Measured on the real graph | Today | Option A |
|---|---:|---:|
| Live heap after open and GC (MiB) | 4,199.1 | **1,757.4** (−58.1%) |
| Peak footprint during open (B) | 15,152,721,080 | **8,433,408,432** (−44.3%) |
| Open time (s) | 23.5 | 17.8 |
| Filter `r.gen = 1` over all relationships (ns/edge) | 111.1 | **10.1** |
| One property by handle, real graph (ns/edge) | 113.0 | 116.7 (linear find; the index brings hub reads below the bag in-cache) |
| Parallel reads of one hub, 10 goroutines (ns/op wall) | 170.9 | **17.5** |
| SET one property on a degree-610 source (ns/op) | 1,950 | 1,104 |

On disk the duplicate edge records of `properties.bin` (1,185.0 MB) disappear (derived).

## Evidence and method

* **Real-graph differential.** A scratch copy of `1501f1ba` adds two switches:
  `X3131_SKIP_HANDLE_PROPS=1` restores no per-handle property (the columns alone remain: option A's
  memory) and `X3131_SKIP_PAIR_EDGE_PROPS=1` restores no per-pair edge property (the bags alone
  remain: option B's memory). A harness opens a fresh APFS clone of the gograph graph through
  Groadmap's `internal/graphstore.Open`, records `runtime.MemStats` after `runtime.GC()`, writes a heap
  profile, and times read paths over all 1,967,993 relationships. One load at a time, go1.27.4.
* **Prototype read and write paths of option A** (`graph/lpg/x3131.go` in the scratch copy): a
  by-handle read through the slot (`XSlotPropByHandle`), a by-handle write of one slot
  (`XSetSlotPropByHandle`, same direct transaction, adjacency claim and atomic publish as
  `SetEdgeProperty`), and a column filter.
* **Micro-benchmarks** (`graph/lpg/x3131_bench_test.go` in the scratch copy): a hub source whose
  relationships carry the gograph `GG_REL` shape (3 int, 2 float, 4 string properties), written as
  Cypher writes them today (per-pair and per-handle). `-count=6`, Apple M4, GOMAXPROCS 10, medians
  from `benchstat`.
* Raw outputs: `t3129/t3131/runs/` in the session scratchpad. Work log: rmp #3131, comments
  1489-1497.

## Why both copies exist today

| Copy | Purpose | Where |
|---|---|---|
| Per-pair columns (`edgePropCols`) | Back the public per-pair API: `SetEdgeProperty`, `GetEdgeProperty`, `EdgeProperties` return one latest-wins map per `(src, dst)`, folding parallel edges. Introduced for memory and scan speed (sprint 222, `docs/columnar-edge-properties-design.md`). | `graph/lpg/edge_property.go:1-33`, `graph/lpg/edge_property_column.go:1-55` |
| Per-handle bags (`propBag` in `instMap`) | Give each parallel relationship its own type and properties under a delete-stable identity (#1684), because the per-pair store folds parallel edges onto one map. | `graph/lpg/edge_handle.go:1-53`, `store/snapshot/edgehandles.go:26-37` |

Four facts from the code decide the design:

1. **The columns are already per-slot.** A block holds one cell per adjacency slot, aligned to the
   `neighbours` array. Only a write rule, the *lockstep* rule, makes them per-pair: a per-pair write
   stores the value on every slot whose neighbour is `dst`, and a read coalesces the dst-matching slots,
   latest slot winning (`edge_property.go:18-26`).
2. **Handle and slot are in bijection inside an entry.** Each `AddEdgeH` appends one slot and stamps
   one handle on it; slot removal copies the surviving handles in order and never renumbers them
   (`graph/adjlist/adjlist.go:485`, `:1339-1365`). Every slot of the gograph graph carries a handle
   (1,967,993 of 1,967,993, measured).
3. **Cypher writes both copies and reads one.** `CREATE` writes per-pair and per-handle for every
   property (`cypher/exec/create_relationship.go:188-197`); `SET` does the same
   (`cypher/exec/set.go:569-584`); the WAL receives two frames per write (`cypher/api.go:23847-23871`,
   `:24092-24117`). Reads use the bag whenever the relationship has a by-handle record, which every
   Cypher-created relationship has (`cypher/api.go:17276-17330`, `cypher/exec/rel_instance.go:41-48`,
   `cypher/pattern_eval.go:1475-1497`). The per-pair columns serve Cypher only on the fallback (handle 0,
   or a relationship created through the Go API). **Inferred from code:** on the gograph graph the
   per-pair columns serve no Cypher read except those fallbacks.
4. **MVCC differs.** Columns are versioned with their adjacency entry: topology and properties are
   published by one atomic store and read by one atomic load. Bags are versioned by per-(pair, handle)
   pre-image chains (`sideVersions`), under a per-shard `sync.Mutex` taken by readers as well as writers
   (`graph/lpg/edge_handle_durable.go:421-492`).

The per-CREATE-ordinal store is not a third copy: the durable write path already retired it
(`cypher/api.go:24015-24049`) and recovery never rebuilds it.

## Requirements a single representation must meet

* **R1 Multigraph.** Every relationship has its own property map. Two parallel relationships between
  one pair may carry different properties.
* **R2 Identity.** A relationship is addressed by its stable handle, which survives the deletion of a
  sibling.
* **R3 Per-pair API.** `GetEdgeProperty` / `EdgeProperties` keep a defined per-pair result.
* **R4 Snapshot isolation.** A reader at snapshot *s* sees the properties of exactly the relationships
  that exist at *s*.
* **R5 Adjacency locality.** Expansion and per-node filters read properties in slot order.
* **R6 Restore without a per-set copy.** The open must not copy a property container per restored
  value (task note 1458: `pushHandlePropVersion` / `clonePropBag` allocated 9,656 MiB).
* **R7 Concurrency (mandate 3).** Reads must not serialise on one lock per hub.

## Shape of the gograph graph

Measured by a streaming parse of `edgehandles.bin` (`t3129/t3131/runs/ehstat.txt`).

* 1,967,638 handle records over 67,954 sources; 1,967,618 pairs with one handle, **10 pairs with two**.
* Out-degree per source: median 3, p99 842, max 2,259. **Edge-weighted: the median relationship sits
  on a source of degree 662; mean 609.8.** Hub cost dominates every per-source operation.
* 1,941,380 relationships carry 9 properties: `gen`, `ord`, `uid` (int64), `weight`,
  `confidence_score` (float64), `confidence`, `relation`, `source_file`, `payload` (string;
  `payload` averages 289 B and holds 560.7 MB of the 746.8 MB of values).
* 355 slots carry per-pair properties but no handle record (Go-API edges); option A serves them
  unchanged, from the same cells.

## Options

### S0 — today: per-pair columns plus per-handle bags

| Aspect | Value | Status |
|---|---|---|
| Live heap after GC | 4,199.1 MiB; per-handle store 2,378 MiB (142.3 B/property), per-pair edge store 1,142 MiB¹ | Measured |
| Disk | `properties.bin` 1,301.1 MB (1,185.0 MB edge records), `edgehandles.bin` 975.4 MB | Measured (#3129) |
| Write one relationship property | two in-memory writes, two WAL frames | Measured cost below; frames from code |

### A — slot-authoritative columns (recommended)

**Representation.** The cell of column *k* at slot *i* of source *u*'s block is property *k* of the
relationship whose handle is `handles[i]`. The lockstep rule is dropped for by-handle writes and kept
for the per-pair API:

* by-handle read: load the entry once (one atomic load), locate the slot of the handle, read the cell;
* by-handle write: copy-on-write of the block with one slot changed, published with the entry;
* per-pair write (`SetEdgeProperty`, Go API): unchanged, every dst-matching slot;
* per-pair read: unchanged, latest dst-matching slot wins;
* relationship delete: the slot's cells leave with the slot (`CompactSlot`, existing).

**Locating the slot.** The handle column is ascending in only 24,620 of 68,097 entries (measured),
so a binary search of the raw column is not valid. Three forms were weighed:

| Form | Read, deg 16 / 610 / 2,048 (ns/op) | Extra memory | Status |
|---|---:|---:|---|
| A1 linear scan of the handle column | 21.3 / 107.8 / 297.0 | none | Measured |
| **A3 handle-to-slot index: slot numbers sorted by handle, binary search** | **22.3 / 26.9 / 34.5** | 4 B per indexed slot; about 7.5 MiB if every gograph slot were indexed | Read measured; memory derived |
| A2 slot hint carried by the bound relationship, verified in O(1) | not measured | none | Inferred |
| (bag, for reference) | 21.8 / 32.7 / 36.3 | | Measured |

A3 is the recommended form for entries above a degree threshold, with A1 below it. The index is
derived data, immutable with its entry, rebuilt on append and remove (O(degree) per structural change,
**inferred**) or built lazily on the first by-handle read (**inferred**).

**Measured cost.**

| Aspect | Value |
|---|---|
| Live heap after GC | **1,757.4 MiB** (−2,441.7 MiB). Edge store 1,170.4 MiB¹ (70.0 B/property): 750.2 MiB decoded string values, 416.7 MiB column backings |
| Peak footprint / open time | 8,433,408,432 B / 17.8 s (this run still decoded the per-handle values it skipped) |
| Equivalence | bag value = slot value for `gen` and `payload` on all 1,967,993 slots: 3,882,760 equal, 0 different |
| Read one property, real graph | int 116.7, string 126.0 ns/edge (+1 allocation: the column boxes a `string` into a `PropertyValue` on read) |
| Read all properties, real graph | 408 ns/edge (bag 614) |
| Filter by key over all edges | **10.1 ns/edge** (bag 111.1) |
| Parallel reads of one hub (10 / 60 / 250 / 1,020 goroutines) | **17.5 / 19.2 / 51.4 / 52.3** ns/op wall (bag 170.9 / 166.9 / 169.9 / 180.8) |
| Write one property (deg 1 / 16 / 610 / 2,048) | 468 / 506 / 1,104 / 2,299 ns/op; 18.0 KiB/op at deg 2,048 (today 923 / 992 / 1,950 / 3,370) |

**What it costs.** A by-handle write copies the source's whole block: O(degree × columns) bytes. It is
always cheaper than today, because today's Cypher `SET` already rewrites that block through the
per-pair write; it is costlier than a bag write on hubs (option B: 573 ns at deg 2,048). The MVCC
version retained per write is the whole block (18 KiB at deg 2,048), not one bag (**inferred** from
the allocation per write).

**Semantics that change** (must be decided by the user):

1. On a pair with parallel relationships, `GetEdgeProperty` / `EdgeProperties` return the value of the
   latest dst-matching slot carrying the key, not the last value written by a per-pair write. Today
   Cypher fans every relationship `SET` out to every parallel slot, so the per-pair answer is "last
   relationship written"; under A it is "highest slot". 10 pairs of the gograph graph have two handles.
2. A per-pair `SetEdgeProperty` (Go API) on such a pair becomes visible to by-handle reads of every
   parallel relationship. Today it is invisible to Cypher wherever a bag exists. A makes the two views
   one.

**Requirements.** R1-R2: yes (bijection, measured equivalence). R3: yes, with the change above.
R4: by construction — the handle column and the block are fields of one immutable entry version, so a
reader at *s* resolves the handle and reads the cell from the same version. R5: yes (the column is
the adjacency order; filter 11× faster). R6: yes, see [Restore](#restore-without-a-per-set-copy).
R7: yes, reads are lock-free (measured scaling).

### B — handle-authoritative bags, per-pair view derived

**Representation.** The per-handle bag is the only home; the per-slot columns are retired. The
per-pair API becomes a coalesce over the bags of the pair's handles.

| Aspect | B (today's `propBag`) | B′ (`smallBagMax=16`, no map tier for 9 properties) | Status |
|---|---:|---:|---|
| Live heap after GC (MiB) | 3,098.6 | **1,679.8** | Measured |
| Per-handle store (MiB, B/property) | 2,328 (139.3) | 1,047.8 (62.7) | Measured (B′ also grew node bags by about 37 MiB, because the constant is shared) |
| Peak footprint (B) / open (s) | 12,606,285,184 / 14.9 | 11,624,522,392 / 14.5 | Measured |
| Read one int property, real graph (ns/edge) | 120.0 | 177.2 | Measured |
| Read one string property, real graph | 139.0 | 184.7 (+1 allocation) | Measured |
| Filter by key over all edges (ns/edge) | 114.0 | 161.7 | Measured |
| Write one property, deg 2,048 (ns/op) | 573 | not measured separately | Measured for B |
| Parallel reads of one hub | 167-181 ns/op wall, does not scale | same lock | Measured for B |

**What it gives.** The smallest heap measured (B′, 78 MiB below A) and O(1) writes at any degree.
Conflict granularity stays per (pair, handle), finer than A's per source node.

**What it costs.** The columnar fast paths go: per-key filters are 11-16× slower, and the Cypher
presence path (`EdgeHasProperty`) and per-pair API must be rebuilt over bags. Bag reads serialise on
the shard mutex; B needs an RWMutex or copy-on-write bags to meet R7 (**not measured**). B′ changes a
constant shared with node property bags; a dedicated edge-bag tier would be a new structure
(**inferred**).

### C — global per-key columns indexed by a dense relationship id (not prototyped)

The "D3" placement of `docs/columnar-edge-properties-design.md`. It needs a dense relationship id;
handles are monotone and never reused, so deletes leave holes, and the property is decoupled from
adjacency order (R5 lost). Rejected for the same reasons as in sprint 222 (**inferred**). Kùzu's design
is not C: it stores relationship-id and property columns in CSR order, per direction (below).

## Comparison

| Criterion | S0 | **A (A3)** | B | B′ |
|---|---:|---:|---:|---:|
| Live heap after GC (MiB) | 4,199.1 | **1,757.4** | 3,098.6 | **1,679.8** |
| Edge store, B/property | 142.3 + 68.3 | 70.0 | 139.3 | 62.7 |
| Filter by key (ns/edge) | 111.1 (bag) | **10.1** | 114.0 | 161.7 |
| By-handle read, hub in cache (ns/op, deg 2,048) | 36.3 | **34.5** | 36.3 | not measured |
| Parallel hub reads, 10 goroutines (ns/op) | 170.9 | **17.5** | 170.9 | same lock |
| Write, deg 2,048 (ns/op) | 3,370 | 2,299 | **573** | not measured |
| Write conflict unit | source node (per-pair write) | source node | **(pair, handle)** | (pair, handle) |
| Per-pair API | native | native | derived | derived |
| Edge bytes on disk | 2,160 MB | 975 MB | 975 MB | 975 MB |

¹ Heap-profile attribution: the samples under `ApplyPropertiesToGraph` minus those under
`SetNodeProperty`. Node-property strings are decoded on the same call path and the node bags in the
map tier keep them, so up to the 85.7 MB of node-property values (#3129 inventory) may be inside this
figure; the profile does not separate them. The live-heap totals are not affected.

Edge bytes on disk: S0 = 1,185.0 MB edge records + 975.4 MB `edgehandles.bin` (measured components);
A and B keep `edgehandles.bin` only (derived).

## Recommendation

**Option A with the handle-to-slot index (A3) for hub entries.**

* Memory: −2,442 MiB live, within 78 MiB (4.6%) of the smallest variant measured.
* It keeps, and extends to every relationship, the two properties only the columns have: an 11×
  faster per-key filter and lock-free reads that scale with cores (mandate 3).
* Isolation needs no new mechanism: properties ride the adjacency entry version that per-pair
  properties already use in production, and the handle-to-slot resolution reads the same version.
* Every write is cheaper than today. The price against B is the O(degree) block copy per hub write
  and its retained version.

Choose B′ instead if the expected workload is dominated by property writes on high-degree sources
and per-key filters are rare; it then also needs the shard-lock fix.

**Decisions for the user:** (1) option; (2) the per-pair semantics change on parallel pairs listed
under option A; (3) whether option A's per-source write-conflict unit is acceptable (it equals today's
for Cypher `SET`, which already claims the source).

**Storage review (stage 2):** the recommendation stands. A is certifiable with conditions C1-C9; B
and B′ are certifiable with conditions too. The review adds one weight on B's side: a simpler
migration. It does not outweigh A's memory, filter and concurrency results, but it replaces
stage 1's three-phase migration with a single gated release. See
[Verdict](#verdict).

## Decision (2026-11-23)

The user adopted **option A** and settled the three open migration choices:

| Question | Decision | Rejected |
|---|---|---|
| Representation | Option A: slot columns are the only edge-property store; the handle-to-slot index lives inside the immutable adjacency entry | B / B′ (bags only) |
| A pre-A store opened with a legacy WAL suffix | Replay it with the per-slot "has a by-handle record" bit, proven by a differential test against the pre-A binary | Refuse to open and require a checkpoint on the previous release |
| Gating old binaries out of a migrated WAL-only store | `wal.control` version 2; old binaries report "control file corrupt" | An empty v6 snapshot written at store creation |
| v1 restore of pairs that mix slots with and without by-handle records | Apply the v1 restore rule, and log and count each such pair; count them on the gograph graph first | Refuse to open |

Conditions C1-C9 of the [Verdict](#verdict) remain binding on the implementation.

## Restore without a per-set copy

* **A.** Edge properties are restored with the bulk per-source builder of #3130
  (`edgePropColsBuilder`, reached through `internal/lpgrestore`): one private copy of each column per
  source, one publish per source, no MVCC pre-image (the adjacency restore path writes no pre-image).
  `WriteEdgeHandles` emits records in adjacency-walk order, slot order within a source
  (`store/snapshot/edgehandles.go:275-300`, `graph/lpg/edge_handle_durable.go:325-350`), so the restore
  can map handles to slots with one forward cursor per source; a reader must still verify the handle
  and fall back to the index when the order does not hold (**inferred**). Measured on the optA run,
  with the old decode still in place: TotalAlloc during open 14,301 MiB (today 23,912), open 17.8 s
  (today 23.5 s).
* **B.** The bags are restored without a pre-image or per-set clone, which is what #3135 implements.

## Migration plan for option A

**Superseded by the storage review:** phases 1 and 3 cannot ship separately. See the
[migration plan in the storage section](#migration-plan-supersedes-migration-plan-for-option-a).

Each phase is shippable alone and measured before the next.

1. **In-memory representation, no format change.** By-handle reads and writes go to the slot; the bag
   store is no longer written; Cypher `SET` / `CREATE` write the slot only (no per-pair fan-out, which
   would overwrite parallel siblings). Snapshot writers derive both files from the columns:
   `edgehandles.bin` from the slots (byte-identical for the gograph graph, inferred from the
   equivalence run), `properties.bin` edge records from the per-pair coalesce. Restore of any existing
   snapshot: per-pair records first, then each handle record **replaces** its slot's whole set, which
   reproduces today's Cypher-visible state exactly.
2. **Snapshot format v2.** `properties.bin` stops carrying edge records for slots that have a handle
   record; `edgehandles.bin` is the edge-property home. Readers accept v1 and v2; the manifest version
   tells an old binary not to open v2.
3. **WAL.** One `OpSetEdgePropertyByHandle` frame per relationship write instead of two. Replay of
   legacy frames needs a rule; see the storage questions.

## Storage, recovery and ACID

Reviewed by storage-engine-auditor against `1501f1ba` (stage 2, rmp #3131 comments 1505-1507). Every
claim is **measured** (a test run in a scratch copy), **code** (read at the cited file:line) or
**inferred**. The scratch probe is `t3131/gograph-3131-sa/cypher/x3131_legacy_frames_test.go`.

### What today's binary writes (measured)

A WAL-backed engine records each Cypher relationship write as a per-pair frame and a by-handle
frame in the same transaction, for the same key: CREATE, SET (even to the value already held),
`SET r = {...}`, `SET r += {...}`, and REMOVE of a key the instance holds. **The pairing is not an
invariant.** Frames are gated on effect, store by store (`cypher/api.go:23170-23195`). Measured
counterexample: h3 is created without `y`, then a parallel h4 is created with `y: 7`. The lockstep
write puts `y` on h3's slot too. `REMOVE r.y` on h3 then commits as **one `OpDelEdgeProperty`
and no by-handle frame**, and Cypher still reads h4.y = 7, because reads go to the bag
(`cypher/api.go:17276-17303`: by-handle routing when the handle has a type record or a non-empty
bag).

### 1. Legacy WAL replay

* **Skipping a per-pair frame when its by-handle twin is present is not sound.** Under A, the lone
  frame above clears `y` on every dst-matching slot, h4's included. A transaction can carry a
  per-pair frame with no twin.
* **Exact rule (inferred from code; test required).** A compatibility replay keeps one bit per slot,
  "has a by-handle record". The bit is set by `OpSetEdgeLabelByHandle` or
  `OpSetEdgePropertyByHandle` and cleared by `OpRemoveEdgeInstanceByHandle` or
  `OpRemoveEdgeByHandle`; it is seeded from the v1 `edgehandles.bin`. A per-pair Set or Del writes
  only the dst-matching slots whose bit is clear. A by-handle frame writes its own slot. This
  reproduces what Cypher reads today without keeping bags, at one bit per slot for the length of the
  replay.
* **The new binary uses the compatibility rule only for a pre-A store** (control version 1 and no
  manifest, or manifest version 5 or lower). It replays the WAL suffix with that rule and then takes
  the migration checkpoint (below) before it accepts a write. The alternative is to refuse a pre-A
  store whose WAL holds frames above the redo position, with a typed error telling the operator to
  checkpoint it with the previous release. That costs less code but adds an operational step.
* **B differs:** bags carry the "has a record" notion natively, so a legacy per-pair frame can be
  routed to the handles without a record (or to a per-pair residue) with no extra state.

### 2. Snapshot v1 → v2 and gating old binaries

* **v1 restore rule (code-derived).** Labels, then properties, then edgehandles, as today
  (`store/recovery/recovery.go:1657-1678`). Per-pair records go to every dst-matching slot
  (`graph/lpg/edge_property.go:176-200`). Then **every** edgehandles record, including a label-only
  record with zero properties, **replaces** its slot's whole property set. A record whose handle has
  no slot is dropped. This equals the routing at `cypher/api.go:17276-17303`, with one exception: a
  pair that mixes record and no-record slots, where a slot was appended after the pair's last
  per-pair write, may differ. The migration must count such pairs and log them; their number on the
  gograph graph is **not measured**.
* **Crash safety.** The restore is in-memory only. The v2 snapshot is published by today's swap
  (`store/snapshot/full.go:880-935`): component fsync, staging directory fsync, rename of the live
  snapshot to `.bak`, rename of staging to live, parent fsync, then `.bak` is dropped. Recovery
  promotes a stranded `.bak` (`store/recovery/recovery.go:1370-1400`). A crash at any step leaves a
  complete v1 or v2 snapshot, and the WAL is truncated only after publication.
* **Gate 1: manifest.** Bump `ManifestVersion` to 6. Today's loader refuses anything above 5 with
  `ErrManifestUnsupported` (`store/snapshot/manifest.go:26-44`, `:680-682`). The bump is mandatory:
  an old reader **ignores** unknown files and does not refuse them (`store/snapshot/edgehandles.go:40-46`),
  so without it a v2 snapshot would open on an old binary with edge properties silently missing.
* **Gate 2: WAL.** The manifest does not cover a store that has only a WAL. Today's `decodeControl`
  refuses any control version other than 1 (`store/wal/control.go:155-160`). Writing control version
  2 at migration therefore refuses old binaries on every store. The repo already gates this way: the
  legacy seal is a version-2 frame so pre-segment builds refuse the directory (`store/wal/FORMAT.md`,
  Control records). The cost is that an old binary reports `ErrControlCorrupt`, a misleading name.
  The control file is written by temp file, fsync, rename and parent fsync, so the step is atomic.
* **Keep `properties.bin` and `edgehandles.bin` structurally at format version 1.** v2 is a change of
  content: which slots get records. A sub-file version bump would be refused as "corrupted"
  (`store/snapshot/properties.go:860-864`, `edgehandles.go:349-350`), which is the wrong diagnosis.
* **Downgrade:** refused by both gates, never silent. Returning to an older release requires an export
  and a reload.
* **B differs:** it needs the same two gates, because its v2 also drops per-pair edge records.

### 3. Atomicity of a multi-property CREATE

* **Durable:** recovery buffers a transaction and applies it only at its `OpCommit`, the last frame
  before the fsync. A torn transaction is discarded whole (`store/recovery/recovery.go:2193-2245`).
  Existing coverage of that path: `store/recovery/atomic_multiop_test.go`, `torn_tail_test.go`.
* **In memory:** each block copy is stamped with the transaction's record. A replacement of an entry
  by the transaction that produced the previous one is not linked (`graph/adjlist/mvcc_adj.go:149-160`).
  So 9 property writes leave one retained pre-image per entry, plus 8 unreachable intermediate blocks
  (O(degree × columns) each), invisible to every other reader.
* **Verdict:** atomic as designed. Carrying every property through the fused append
  (`GrowSlotWithValue`) is an efficiency improvement (mandate 4; 8 block copies saved per hub
  CREATE). It is not an ACID requirement.
* **Replay precondition:** under A, `applySetEdgePropertyByHandle` (`recovery.go:2766-2795`) must
  find the slot. In a committed WAL the slot always exists when the frame is applied (frames replay
  in commit order). The implementation must still define the missing-slot case as a counted no-op
  or a fail-stop, and pin it with a test.
* **B:** 9 bag sets, one bag pre-image per (handle, transaction) (`graph/lpg/mvcc_sidemap.go:165-183`),
  and no block copies.

### 4. MVCC retention under a long-running reader

* Chains are truncated only behind the first version at or below the oldest active reader
  (`graph/lpg/mvcc_reclaim.go:1-21`, `mvcc_gc.go:191-203`), and no bound exists on a reader's age.
  Under a pinned reader, each committed write to a hub keeps one whole entry version (topology plus
  block): O(commits since the reader began × degree × columns).
* **Not a regression.** Today's Cypher SET already rebuilds and versions the same block through the
  per-pair write (`graph/lpg/edge_property.go:116-131`), and also clones the bag
  (`graph/lpg/mvcc_edge_side.go:216-226`). Measured allocation per write at degree 2,048: today
  18.8 KiB, A 18.0 KiB (comment 1493).
* **Pre-existing gap, outside this task:** retention under a reader of unbounded age is unbounded in
  every store. That conflicts with the bounded-resources rule. Recorded as a follow-up below.
* **B:** one bag clone per write (O(properties of one relationship)), about 0.8 KiB measured. It is
  the smallest retention.

### 5. Write-conflict unit

* Today a Cypher SET claims the source node through the per-pair write
  (`graph/lpg/edge_property.go:81-107`, `noteExclusive`), and CREATE claims it through the append
  (`graph/lpg/mvcc_adjversion.go:429-440`, rmp #2445). **A changes nothing for Cypher.**
* Under A the claim is **mandatory**, not a choice: a by-handle write rebuilds an immutable entry and
  would otherwise embed another transaction's uncommitted arcs (rmp #2966, recorded at
  `edge_property.go:81-95`). The slot must be located inside the `UpdateEntryAux` callback, under the
  shard lock. The stage-1 prototype located it before the update and is valid for a single writer
  only.
* **Coarsened:** the direct Go-API `SetEdgePropertyByHandle`, today claimed per (pair, handle)
  (`graph/lpg/mvcc_edge_side.go:211-215`). Coarser claims are serialisable-safe; the cost is more
  retryable `ErrDirectWriteConflict` on hot hubs.
* **B:** Cypher SET becomes finer than today, per (pair, handle). CREATE stays per source.

### 6. Per-record limits (`store/txn/handle_record_count.go`)

* The 1 Mi cap stays while `edgehandles.bin` holds edge properties (`store/snapshot/lenguard.go:73`,
  `edgehandles.go:493-494`). A single frame per write changes neither the cap nor the transaction
  op count: one op per property, as today.
* **New gap under A.** A per-pair `OpSetEdgeProperty` fans out into every handled dst-matching slot,
  so it grows handle records. The guard simulates only the five by-handle kinds
  (`handle_record_count.go:185-205`, `:231-239`). Unchanged, it would let a per-pair write grow a
  record past the cap, which reopens the #2784 trap: committed, every checkpoint fails, and the WAL
  grows without bound. **Condition:** fold per-pair Set and Del, and `OpRemoveEdge`, over the pair's
  handled slots. A cap on columns per block would be simpler but over-restrictive, which that file
  treats as a defect.
* The base read (`EdgePropertiesByHandle`, `handle_record_count.go:295`) moves to the slot; its
  cost follows the A3 index.
* **B:** unchanged.

### 7. Handle-to-slot index and other indexes

* **The index must be a field of the immutable adjacency entry,** published by the same atomic store
  as topology and columns. It must not be a side map, which a reader could load at a different
  version than the entry. Being derived data, it may be built lazily and cached on the entry by
  compare-and-swap. Every entry rebuild leaves it unchanged or resets it:
  * per-pair `SetEdgeProperty` and every by-handle write (`UpdateEntryAux`, aux only): slots and
    handles are unchanged, so the index is shared;
  * append: handles are minted monotonically (`graph/lpg/lpg.go:2856-2875`), so the new handle is
    normally the largest; extend a copy, or reset;
  * slot removal (`CompactSlot`, `graph/adjlist/adjlist.go:1339-1365`): positions shift, so reset;
  * snapshot restore and CSR load: build or leave nil.

  It is never maintained across entries, so a reader resolves handle, slot and cell from one entry
  version. A1 (linear scan) remains the correct fallback.
* **Other indexes (verified):** no index or constraint consumes edge-property changes. Hash and B-tree
  `Concerns` answer node ops only (`graph/index/hash/index.go:2116-2130`,
  `graph/index/btree/bound.go:211-225`). The label index handles edge labels only
  (`graph/index/label/index.go:668-686`). Constraints are node-label-scoped
  (`cypher/exec/set.go:494-495`), and the straddle reader skips edge changes
  (`cypher/constraint_straddle_reader.go:28`). The per-pair semantics change alters no index or
  constraint, on commit or in recovery.

### 8. Crash-injection coverage

Existing (code):

* `store/recovery/edge_handle_prop_crashinject_test.go`, scenarios `edgehandle.setprop` and
  `.delprop.post-wal-sync` (`cmd/crashinject-helper/main.go:551-645`): WAL-only, typed API, a
  by-handle write on one of two parallel handles, sibling untouched.
* `edge_handle_delete_crashinject_test.go`, `edge_handle_durable_test.go`,
  `per_slot_reltype_durability_test.go`, `edge_property_recovery_test.go`,
  `edge_property_sparse_recovery_test.go`.
* The generic publish crashes: `snapshot_publish_crash_test.go`,
  `snapshot_promote_crashinject_test.go`, `checkpoint_crashinject_test.go`.

None covers Cypher-written parallel properties through a checkpoint, a legacy WAL, or a multi-key
torn transaction.

To add, each with an oracle of the per-relationship map Cypher returns:

1. **Legacy WAL differential.** A WAL written by today's code, including the lone-`OpDelEdgeProperty`
   case, recovered by the A binary, against the state recovered by today's binary. Plus a randomised
   multigraph workload (parallel pairs, REMOVE, `SET r =`, DELETE of siblings).
2. **v1 snapshot plus legacy WAL suffix,** same oracle, including label-only records and orphan
   records.
3. **Migration crash at each step:** after compatibility replay; after archive; after the publish
   rename and before the parent fsync; after publication and before WAL truncation; between the
   control write and the snapshot. Each reopen must be idempotent and equal to the oracle.
4. **Torn multi-property CREATE:** a crash after k of 9 property frames, before `OpCommit`. Neither the
   relationship nor any property may survive.
5. **v2 snapshot plus WAL** with by-handle writes, then deletion of a lower sibling (`CompactSlot`
   shift). The property must stay on its handle (R2), and the index must be rebuilt.
6. **Gates:** a v6 manifest refused by a loader capped at 5; a control-version-2 file refused by
   version-1 decoding.
7. **#2784 analogue:** a per-pair fan-out past the cap is refused at commit.
8. **Concurrent writers:** extension of `runConcurrentWriters` with by-handle writers on one hub
   source, with fsync latency injected.

### Migration plan (supersedes [Migration plan for option A](#migration-plan-for-option-a))

The stage-1 plan splits the in-memory change (phase 1) from the WAL change (phase 3). **That split
is not sound.** Once memory is slot-authoritative, a per-pair frame written by Cypher must not fan out
on replay. So from the first A release, Cypher must stop writing the per-pair frame for a handled
relationship, or replay would diverge from memory. A single release therefore carries:

1. **Read side.** The release reads v1 and v2 snapshots, control versions 1 and 2, and both WAL
   generations. A store counts as pre-A when control is version 1 and no manifest of version 6 or
   higher exists.
2. **Open of a pre-A store.** Restore v1 with the rule in 2; replay the WAL suffix with the bit rule
   in 1; count and log mixed pairs. Do not admit writes yet.
3. **Migration checkpoint.** Capture and write a v6 snapshot (`edgehandles.bin` from slots;
   `properties.bin` edge records only for handle-0 slots). Publish it with today's swap; truncate the
   WAL; write control version 2. Then admit writes. A crash anywhere before the control write
   leaves a pre-A store, and the next open repeats 2 and 3, which are deterministic. A crash after the
   control write leaves a v6 store whose redo position covers every legacy frame.
4. **Write side.** Cypher writes one `OpSetEdgePropertyByHandle` / `OpDelEdgePropertyByHandle` per
   relationship write. The Go-API per-pair write keeps `OpSetEdgeProperty`, with lockstep semantics in
   memory and on replay. The fold-count guard is extended (6).
5. **Retirement.** The compatibility replay (bit rule) and the v1 restore rule stay for the support
   window of pre-A stores. The bag store is not needed for either.

The peak memory of the migration open is not measured. By construction it is at most today's open
(no bags, one bit per slot), plus one checkpoint capture.

### Verdict

| Option | Verdict | Conditions |
|---|---|---|
| **A (A3)** | **Certifiable with conditions** | C1 compatibility replay with the record bit, or refusal of a pre-A WAL suffix; never a twin-skip rule. C2 the in-memory change and the WAL change ship together. C3 `ManifestVersion` 6 and control version 2, written by the migration checkpoint before the first write. C4 the v1 restore rule exactly as in 2, mixed pairs counted. C5 the slot located inside `UpdateEntryAux` under the source claim. C6 the index lives in the immutable entry. C7 the fold-count guard covers per-pair fan-out. C8 the missing-slot replay policy is defined and tested. C9 the crash tests 1-8 are green before merge. |
| **B / B′** | **Certifiable with conditions** | C3 (same gates); C4′ a v1 restore without per-set clone (#3135); legacy per-pair frames routed to record-less handles; a home for handle-0 slots; C9 adapted; and, for mandate 3, the shard-mutex read serialisation fixed (comment 1496; not an ACID condition). |
| S0 (today) | Not under review | Its lone per-pair frames are harmless only because reads are bag-authoritative. |

Neither option is **not certifiable**: each can meet every ACID property. A carries more migration
logic (C1, C4) and a mandatory per-source claim. B migrates more simply, because the record notion
already exists, and has the smallest MVCC retention.

### Decisions for the user (storage)

1. For a pre-A store with a WAL suffix: (a) compatibility replay with the record bit, or (b) refusal,
   with the operator checkpointing on the previous release. Recommended: (a).
2. The WAL gate: (a) control version 2 (old binaries report `ErrControlCorrupt`), or (b) a forced
   empty v6 snapshot at store creation, so the manifest alone gates. Recommended: (a); (b) leaves a
   WAL-only store ungated if its snapshot is lost.
3. Mixed record and no-record pairs found at migration: (a) log and apply the v1 rule, or (b) refuse
   until resolved. Recommended: (a), after counting them on the gograph graph.

### Unverified

* The number of mixed pairs on the gograph graph (a scan of `csr.bin` handles against
  `edgehandles.bin`).
* The bit-rule equivalence beyond the cases in the probe (differential test 1).
* Migration open peak and time (one measured run after implementation).
* Whether any embedder mixes Go-API per-pair and Cypher by-handle writes in one transaction (no
  public path found; not proven impossible).

## Prior art (source read at the commits named)

* **Neo4j** `2994b43b` (GPLv3, insight only). `RelationshipRecord`, 34 B, carries `next_prop_id`, the
  head of a chain of 41 B `PropertyRecord`s
  (`community/record-storage-engine/.../format/standard/RelationshipRecordFormat.java:31-35`,
  `PropertyRecordFormat.java:35-39`). One property chain per relationship; a parallel relationship is a
  separate record. No per-pair copy.
* **Memgraph** `300e3b8e` (BSL 1.1, insight only). One `Edge` per relationship with `gid`, one
  `PropertyStore`, its delta chain and an `RWSpinLock` (`src/storage/v2/edge.hpp:25-38`); vertex
  adjacency holds `(EdgeTypeId, Vertex*, EdgeRef)` (`vertex.hpp:29-30`). `properties_on_edges=false`
  (`config.hpp:47`) turns `EdgeRef` into a bare `Gid` (`edge_ref.hpp:33-36`) and `SetProperty`,
  `InitProperties` and `UpdateProperties` return `PROPERTIES_DISABLED` (`edge_accessor.cpp:190`, `:249`,
  `:303`). Properties once per relationship,
  fine-grained per-edge lock.
* **Kùzu** `89f0263c` (MIT). Relationship properties are columns in CSR order, next to `NBR_ID` and
  `REL_ID` columns (`src/include/storage/table/csr_node_group.h:162-163`,
  `src/storage/table/rel_table_data.cpp:85-105`) — option A's layout with the relationship id stored
  per slot. Kùzu keeps one set per storage direction; `BOTH` duplicates the property columns in FWD and
  BWD (`src/catalog/catalog_entry/rel_group_catalog_entry.cpp:148-158`), a configurable trade of bytes
  for backward-traversal locality. GoGraph stores out-direction properties only.

## Follow-ups noticed, outside this task

* Per-handle **labels** duplicate the per-slot label column the same way (#3129 cause 6, 259.8 MiB).
* String columns could use an offsets-plus-bytes layout and dictionary encoding (`payload` has
  970,690 distinct values in 1,941,380); not measured.
* Today's bag reads serialise on a per-shard `sync.Mutex` whatever option is chosen
  (rmp #3131 comment 1496).

## Limits

* Option A's read and write paths are prototypes: the write locates the slot before the update
  (single writer only); the index (A3) was measured as a lookup over a prebuilt index, not maintained
  across writes.
* The memory of A and B was measured by not restoring one copy, with the other copy's existing code.
  A production A would also stop decoding the second copy; its further open-time and peak savings are
  inferred.
* B′ changed a constant shared with node bags; its figure includes about +37 MiB of node-bag change.
* Micro-benchmark write rows at small degree vary by ±18-105% between samples; medians are reported.
* Disk figures for A and B are arithmetic on the measured file components of #3129; no v2 writer was
  built.
* One full load per configuration.

## Reproduce

```bash
S=<session scratchpad>/t3129
# Prototype tree: clean HEAD plus the #3131 switches and option-A helpers.
#   store/snapshot/x3131.go, graph/lpg/x3131.go, graph/lpg/x3131_bench_test.go
# Harness: $S/t3131/groadmap/cmd/gograph-3131-harness (Groadmap v1.21.0, replace => ../gograph-3131)
cp -c -R $S/graphcopy $S/t3131/gc-a
X3131_SKIP_HANDLE_PROPS=1 /usr/bin/time -l $S/t3131/harness3131 -dir $S/t3131/gc-a -out $S/t3131/runs/optA -bench -reps 3
# Micro-benchmarks
cd $S/t3131/gograph-3131
GOGRAPH_FSYNC_LATENCY=off go test -run '^$' -bench X3131 -benchmem -count=6 ./graph/lpg/
```
