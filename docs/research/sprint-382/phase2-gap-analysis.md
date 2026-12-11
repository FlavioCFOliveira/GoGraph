# Sprint 382 — Phase 2, wave A: gap analysis for target architecture R1

Date: 2026-12-11. Branch `feature/382-disk-primary-storage-architecture-with-ram-as-cach`, HEAD `e261f929`. Toolchain go1.27.4 darwin/arm64 (module declares `go 1.26`). Host: 32 GiB RAM; `/Volumes/DataAUX` 49 GiB free; RAM drive `/Volumes/GGRam` 8 GiB.

Scope: analysis only. No repository file was changed. Ground truth is the source; documents are cited only where they record a decision, and are flagged when they disagree with the code.

Inputs: `phase1-neo4j.md` (P1; lessons §10.1–10.14), `phase1-prior-art.md` (P1b; synthesis §9, recommendation R1 §10, persistence framing §10.1). Clones under `/Volumes/DataAUX/research/sprint-382/clones/`.

Target R1 (user decision, restated): one off-heap exact-size page cache (per-frame atomic state/version word, array-indexed page table, CLOCK + scan ring buffers, typed exhaustion error, one shared memory budget for pages, versions and query memory); a paged data file replacing the whole-graph snapshot; co-located node records with small adjacency + per-node B+tree for dense nodes; a generic B+tree for indexes, id maps and counts; MVCC with the newest version in place and older versions in evictable pages, reclaimed past the oldest snapshot, keeping GoGraph's current isolation protocol; WAL-first, group commit, non-blocking fuzzy checkpoints; `csrfile` only as a read-only analytic export; migration from existing stores.

---

## 0. Executive summary

1. **Every byte of graph state is Go-heap resident today, in pointer-rich structures.** `lpg.Graph` (`graph/lpg/lpg.go:442-1132`) is a composition of 256-way sharded Go maps (`nodePropShard{m map[NodeID]propBag}` `lpg.go:291`, `nodeLabelShard` `:307`, `edgeLabelShard` `:352`, `nodeLifeShard` `mvcc_life.go:272`, `edgeCreateCountShard` `edge_create_count.go:30`), roaring64 bitmaps (tombstones `lpg.go`, label index `graph/index/label`), an adjacency of `[]unsafe.Pointer` slot arrays holding `*adjEntry` copy-on-write entries (`graph/adjlist/adjlist.go:147,285,464`), and an interning `graph.Mapper` (`graph/mapper.go:89`). None of it can be paged; R1 replaces the storage substrate underneath the whole engine. This is a rewrite of the storage engine, not an adaptation.
2. **MVCC visibility depends on a Go pointer.** Every version references a shared `*mvcc.CommitInfo` (`graph/mvcc/mvcc.go:59`); publishing a transaction is one atomic store into it. A pointer cannot live in an evictable page. R1 needs a commit-status table (txid → commit ts / aborted) and stamp resolution — the single most delicate change, because the atomic-visibility argument of `docs/isolation-design.md` rests on that pointer.
3. **Cypher traversal runs over a whole-graph CSR built per topology generation.** `exec.Expand` consumes `CSRAdjacency` (`VerticesSlice/EdgesSlice/HandlesSlice`, `cypher/exec/expand.go:81`); the engine builds a forward + reverse CSR pair with `csrPairFromGraphAt` (`cypher/api.go:27509`, O(V+E) RAM, cached by `cypher/csr_pair_cache.go`). The per-source alternative (`cypher/exec/live_adjacency.go`) is forward-only because the in-edge index is unversioned (`graph/adjlist/reverse.go:81`). R1 requires cursor-based Expand in both directions over versioned paged adjacency.
4. **Durability is snapshot + logical WAL.** The checkpointer captures the WHOLE graph in RAM at an MVCC instant (`store/checkpoint/checkpoint.go:1-36`, `:1020`), and recovery rebuilds the in-memory graph from snapshot + WAL replay (`store/recovery/recovery.go:1-20`); open is O(|G|) in time and RAM. The WAL framing, segment/control files and group commit (`store/wal`) are reusable; the payload semantics (logical ops keyed by user keys, applied to a fresh graph) are not sufficient for redo onto pages.
5. **Indexes are in-memory and, except the hash payload, rebuilt on open** (btree, BSI, relprop: "structure is rebuilt from the graph on open, design D7"; count store "derived, non-durable"). R1 needs them all as durable B+trees on the page cache, WAL-logged, with no open-time backfill.
6. **Every `search/` algorithm takes an in-RAM `*csr.CSR[W]`** (60+ entry points). Only `search/extern` (BFS, PageRank over `csrfile`) is semi-external, and it still keeps O(V) arrays in RAM.
7. **Reusable assets:** `store/wal` framing, segments, control file, `SyncGroup` group commit, `MarkCheckpoint`/`ReclaimSegments`; `internal/memtrack` (engine-wide Pool / statement / operator accounting — the seed of the shared budget); `graph/mvcc` timestamp space, `Horizon`, `Conflicts`, `Visible`; the retention budget and revocable readers (`graph/lpg/mvcc_retention.go`); `internal/crashpoint` + `internal/crashinject` harness; `internal/testfs` fault files; `store/csrfile` + `search/extern` as analytic export tier; `store/snapshot` streamed readers (`stream.go`, `stream_full.go`) for migration.
8. **Public API break is unavoidable:** most read methods of `lpg.Graph` and the `graph.Graph` interface return values with no `error` (`NodeProperties(n) map[...]`, `HasEdge bool`, `Neighbours iter.Seq2`), and several expose internals (`AdjList()`, `NodeIndex()`, `Mapper()`, `LoadEntry` slices, roaring bitmaps). A disk-primary read can fail (I/O error, checksum failure, cache exhaustion). Decision D2.

Wave B (2026-12-11): the user accepted every recommended option D1–D17 (§14); coverage gaps closed or converted to needs (§13, §16); the needs catalogue is rewritten in implementation order (§15): 112 needs. Sections 1–12 keep the wave A analysis; where they list decision options, §14 records the option taken.

---

## 1. In-memory engine `graph/lpg` and the public API

### 1.1 Current design
- `lpg.Graph[N comparable, W any]` (`graph/lpg/lpg.go:442-1132`), constructed by `lpg.New(cfg adjlist.Config)` (`lpg.go:2289`) with no codec and no directory. 254 exported methods on `*Graph`, 59 on `ReadView`.
- **Identity.** `graph.Mapper[N]` interns user keys to `graph.NodeID = idx<<8 | shard` (`graph/mapper.go:976-984`, 256 shards, `mapperShardBits = 8` `:60`), with a Swiss-table key index (`graph/mapper_index.go`), id reservations and "unborn" holes (`mapper_restore.go:254,305`, `mapper_watermark.go`). Generic N: any comparable Go type; persistence requires `txn.Codec[N]`.
- **Tokens.** `LabelRegistry` (`lpg.go` ~`:140-200`) and `PropertyKeyRegistry` (`graph/lpg/property.go:298`): copy-on-write immutable tables behind `atomic.Pointer`, lock-free reads.
- **Node labels / properties.** 256 stripes (`propMapShards = 256`, `lpg.go:284`): `map[NodeID]labelBag` (`labelbag.go:65`, 3 tiers) and `map[NodeID]propBag` (`propbag.go:805`, `unsafe.Pointer` byte stream + promotion map), each with a delta side map (`d map[NodeID]*nodeLabelDelta / *nodePropDelta`). `PropertyValue{v any; kind}` (`property.go:48`) boxes values.
- **Edges.** Edge = slot in the source's `adjEntry` (`adjlist.go:464`: `neighbours []NodeID`, `weights []W`, `handles []uint64`, `labels []uint32`, `aux AuxColumn`, `ver atomic.Pointer[adjVersion]`, `idx` per-entry handle index). Edge identity = global `handle` from `AdjList.NextHandle` (`handleSeq`); Cypher `id(r)` is that handle (`cypher/api.go:11515`). Edge properties are per-source columnar blocks carried as `AuxColumn` (`edge_property_column.go`, 2 750 lines). Per-instance stores (`edgeInstanceStores`, `shard_lazy.go:53`) for handle-addressed labels/props. In-edges: `revIndex` (`adjlist/reverse.go:81`), present-state only, unversioned.
- **Existence / deletion.** Tombstones = `atomic.Pointer[roaring64.Bitmap]` under `tombstoneMu`; node life records (`born/died` maps, `mvcc_life.go:272`); `unborn` map. Space is never reclaimed (`docs/design-space-reclamation.md`: design only).
- **Degree / counts.** `OutDegree*` scan the entry; `edgeCreateCountShard`; global atomics `nodesAddedCount` etc.
- **Per-transaction write state.** `writeCtx` (`mvcc_writectx.go:78`) holds `mvcc.TxState` + `Snapshot`; writes are applied eagerly, in place in the versioned structures, as uncommitted versions stamped with the txid ("claims"); `txWaitTable` (`txwait.go:147`) handles waiting on a claim; `commitApply` shards; `ApplyVersioned` (`lpg.go:1368`) holds the schema barrier shared; `ApplyAtomically` (`:1276`) is the DDL barrier.
- **Reads.** `BeginRead` (`snapshot.go:306`) pins a `Snapshot` (`:47`) registered in `mvcc.Horizon`; `ReadAt` returns a `ReadView` (`readview.go:74`); every accessor has an `AsOf` variant resolving the delta chains.
- **Test seams.** The struct carries ~12 `...HookForTest` function fields, i.e. tests are coupled to the exact in-memory interleavings.

### 1.2 What assumes RAM residency
All of it: Go maps, Go pointers inside versions, `unsafe.Pointer` slot arrays, COW publication of entries (immutability by reallocation), roaring bitmaps, `any` boxing. The GC is the reclamation mechanism for lock-free readers (COW entries, label tables, hash index tables — see memory note on `graph/index/hash`). Out-of-package code reaches into the internals: `.AdjList()` is called from 44 non-test files outside `graph/lpg` (cypher ×24, store ×17, graph/query, graph/io, internal), `.Mapper()` from 41, `.NodeIndex()` from 7, `LabelBitmapAsOf` from 4.

API surfaces that assume stable memory:
- `AdjList.LoadEntry/LoadEntryH/LoadEntryLabels/LoadEntryView/EntryViewAsOf/NeighboursAsOf` return internal slices (`adjlist.go`, method list).
- `csr.CSR.VerticesSlice/EdgesSlice/WeightsSlice/HandlesSlice` (`graph/csr/csr.go:609-629`).
- `LabelBitmapAsOf/LabelsBitmapAsOf` return `*roaring64.Bitmap` (`mvcc_index.go:406,990`).
- `TombstonedIDs*` return the whole set (`tombstone_committed.go:53`, `mvcc_life.go:1037`).
- `NodeIndex()`, `IndexManager()`, `AdjList()`, `Registry()`, `PropertyKeys()` return live internals (`lpg.go:2285-2373`).
- No read method returns `error`.

### 1.3 Required change under R1
- New storage layer below `lpg`: page cache (§8), paged file (§5), records (node, relationship/adjacency, property, overflow), B+tree (§3), MVCC version pages (§2). `lpg.Graph` becomes a thin transactional façade over a **storage-engine API of cursors** (node cursor, relationship-traversal cursor by direction/type, property cursor, label-scan cursor, index-seek cursor) plus tx state — the Neo4j kernel/storage split (P1 §7).
- **Identity.** Replace `graph.Mapper` with (a) an on-disk key → NodeID index (B+tree keyed by `Codec[N]` bytes) and (b) NodeID → key stored in the node record or a key store; NodeIDs allocated by an id allocator with reuse after the horizon (P1 §10.10). Decision D5 on keeping the shard-packed id layout.
- **Edges.** Relationship ids: keep global handles (needs handle → location B+tree) or adopt record-addressed relationship ids. Decision D6. Both directions of adjacency must be versioned (removes the unversioned `revIndex`).
- **Properties.** Encoded property records (inline in node record up to a budget, overflow pages for strings/lists/bytes/temporal/point). The columnar per-source edge-property tier and `edgePropCols` COW blocks are retired as a storage format (they may survive as an in-query vector representation).
- **Tombstones / life records.** Replaced by record-level existence + version header; bitmap of tombstones disappears; id reuse after horizon.
- **Write state.** Eager in-place uncommitted versions are R1-compatible only if pages may hold uncommitted data (decision D1). The claim/txWait protocol remains a RAM structure bounded by active transactions.
- **API.** Fallible reads (D2); removal or `internal/` relocation of internals-exposing methods; iterators that pin pages must be closed or scoped (`iter.Seq` with an error sink).
- **Test seams.** Every `...HookForTest` is tied to an in-memory interleaving; equivalents must be re-derived on the new paths.

### 1.4 Risks against the mandates
- TCK: every Cypher read/write path changes; the 3 897-scenario baseline (`cypher/tck/runner_test.go:2061`) is the regression gate and must stay green at each integration step.
- ACID: the atomic-visibility proof changes (§2); id reuse introduces ABA hazards for every cache keyed by NodeID (plan memo, `csr_pair_cache`, pattern verdict memo, `generation`).
- Concurrency: the current read path takes zero locks; a page-cache read path adds optimistic validation and retry. Hot pages (supernodes, B+tree roots, token-index heads) become contention points not present today.
- Efficiency: per-access decode cost replaces pointer dereference; in-RAM workloads will regress unless the cache-resident fast path is engineered and measured (bench gate needed, §9).

### 1.5 Dependencies
§2 (versions), §3 (B+tree), §5 (file/WAL), §8 (page cache, budget). Everything in §4, §6, §7 depends on the storage API defined here.

### 1.6 Open questions
D1 (uncommitted data in pages), D2 (fallible API), D3 (keep a pure in-memory engine?), D5 (NodeID layout), D6 (relationship id model).

---

## 2. MVCC (`graph/mvcc` and the lpg version stores)

### 2.1 Current design
- Timestamp space (`graph/mvcc/mvcc.go:1-43`): `ts < TxIDBase (1<<63)` committed; `>= TxIDBase` in-flight txid; `AbortedTS = ^0`. Encoding taken from Memgraph `mvcc.hpp`.
- `CommitInfo` (`mvcc.go:59`) is shared by every version a transaction writes; publishing = one atomic store. `Visible(ts, startTS, txID)` (`mvcc.go:159`), `Clock` (`:174`), `Conflicts(headTS, startTS, txID)` (`conflict.go:144`) = first-updater-wins at the chain head.
- Version stores are per substrate: node label deltas (`mvcc_labels.go`), property deltas (`mvcc_props.go`), adjacency versions (`adjVersions`, `mvcc_adjversion.go:268`; `adjEntry.ver`), edge side maps (`mvcc_sidemap.go`, `mvcc_edge_side.go`), node life (`mvcc_life.go`), constraint versions (`mvcc_constraintversion.go:164`), deferred index entries (`deferredIdx`, `mvcc_index.go:61`), label churn (`mvcc_label_churn.go:113`). All are Go maps of pointer chains.
- Horizon: 1 024 reader slots in pages of 64 (`horizon.go`, `horizon_pages.go`); watermark drives reclamation (`mvcc_reclaim.go`, `mvcc_gc.go`), background vacuum goroutine (`mvcc_vacuum.go:174`), abort withdrawal (`mvcc_abort_reclaim.go`, `mvcc_abort_sides.go`, `mvcc_abort_release.go`; design `docs/design-mvcc-abort-withdrawal.md`), retention byte budget with revocable readers (`mvcc_retention.go:90`, `ErrSnapshotTooOld`), depth histograms, write counters.
- Isolation level actually implemented: **snapshot isolation with first-updater-wins**, start timestamp = contiguous commit frontier (`docs/isolation-design.md:45-188`). Write skew is permitted and documented as legal (`docs/isolation-anomalies.md:59,76`). This is the "current protocol" R1 must keep.
- Clock restored on recovery from `MaxCommitTS` (`docs/design-mvcc-clock-recovery.md`; `RestoreMVCCClock` `mvcc_write.go:320`).

### 2.2 What assumes RAM residency
`*CommitInfo` inside every version; chains of Go pointers; GC-based safety for readers traversing chains concurrently with reclamation; per-store atomic counters as retention estimates (record counts × measured Go sizes).

### 2.3 Required change under R1
- **Record version header** in every versioned record (node record, adjacency slot or dense-tree entry, relationship record, property record): `{stamp uint64 (txid or commit ts), undoPtr (pageID, slot)}`. Newest version in place; before-images written to **version (undo) pages** managed by the page cache and charged to the same budget.
- **Commit-status table** replacing the `*CommitInfo` pointer: txid → {in-flight | commit ts | aborted}. In RAM for active and recent transactions; stamps rewritten lazily from txid to commit ts (PostgreSQL hint-bit / LeanStore pattern) so the table stays bounded; after restart every txid not committed in the WAL is aborted. Atomic visibility is preserved because a reader resolves every stamp of a txid through ONE table entry published with one atomic store — the same argument, moved from a pointer to a slot. This must be re-proved and re-certified (`docs/isolation-design.md` rewrite).
- **Conflicts** unchanged in logic (head stamp vs startTS), applied to the in-place header under the page's exclusive latch.
- **Reclamation**: vacuum/purge walks version pages in commit order (InnoDB history-list / LeanStore graveyard pattern), frees undo space past the horizon; also gates id reuse and dense-tree/index entry removal. The vacuum goroutine remains (bounded, goleak-verified).
- **Abort**: withdrawal = restore before-images from version pages (logical undo) — must itself be WAL-logged if pages may be stolen (D1).
- **Retention budget**: becomes disk-space bound (undo bytes are measured exactly, not estimated); revocable readers keep working; the RAM bound comes from the page cache, not from the budget.
- **Snapshot reads of adjacency at an instant in both directions** (fixes the forward-only limitation of `live_adjacency.go`).

### 2.4 Mapping current stores to on-disk versions
| Current store | R1 location |
|---|---|
| node label deltas | node record header + undo record (label set before-image) |
| node prop deltas | property record version + undo |
| adjacency versions (`adjVersion`) | per-slot stamps in the node record's inline adjacency / dense-tree entries (insert stamp, delete stamp) |
| edge side maps, edge instance stores | relationship record versions |
| node life (born/died) | node record header existence stamps |
| constraint versions | schema record versions (small, may stay in RAM + WAL) |
| deferred index entries | index entries with insert/delete stamps or heap recheck (D9) |
| label churn counters | count store deltas (§3) |

### 2.5 Risks
- Isolation: a stamp rewrite racing a reader; torn header reads under optimistic latching (decoders must validate the page version before acting).
- Durability: undo pages and stamp rewrites must obey WAL-before-data.
- Concurrency: purge contention with writers on hot pages; long readers pin undo growth on disk (bounded by retention budget + revocation).
- Efficiency: version reconstruction costs I/O for old snapshots; measure chain depth distribution (existing `DepthHist` instrumentation reusable).

### 2.6 Dependencies / open questions
Depends on §5 (WAL rules), §8 (page cache). Decisions D1, D4, D8 (stamp layout), D9 (index visibility).

---

## 3. Indexes, constraints, count store, statistics

### 3.1 Current design
- `index.Manager` (`graph/index/manager.go`) fans out change events from the Cypher write path at commit; raw lpg mutators refuse with `ErrIndexedRawWrite` once an index exists (`lpg.go` package doc).
- Kinds (`cypher/api.go:1431-1448`, wire `store/txn/txn.go:401-416`): node hash (`graph/index/hash`, sharded open-addressed table → roaring64 sets, lock-free reads via GC), node btree (`graph/index/btree`, in-memory B+tree, `bplus.go`), relationship hash/btree and LOOKUP (`graph/index/relprop`), BSI (`graph/index/bsi`), label index (`graph/index/label`, roaring64 per label), count store (`graph/index/count`: E(type), D(label,type,dir), T(labelA,type,labelB), "derived, non-durable"), planner statistics (`graph/index/stats`: HLL++ 4 096 registers, equi-depth 256-bucket histograms; rebuilt by `Engine.RefreshStatistics`, `cypher/stats_build.go`).
- Constraints: UNIQUE (`exec.ConstraintRegistry.ReserveSetProperty`, atomic test-and-reserve, `docs/isolation-design.md` §Concurrent MERGE), NOT NULL, property type (`ConstraintKindPropertyType`). Store-direct constraint set in lpg (`storeConstraints`).
- Index visibility: hash index holds the latest committed image; snapshot readers validated by `Manager.DescribesSnapshot` with a fallback label scan (`cypher/exec/index_snapshot.go`); deferred entries in `deferredIdx`.
- Durability: definitions are WAL ops (`OpCreateIndex`, `OpCreateConstraint`, …) and snapshot components (`store/snapshot/indexdefs.go`, `constraints.go`); hash payloads serialised in the snapshot and hydrated (`cypher/index_hydration.go`, `store/recovery/index_payloads.go`); btree/BSI/relprop/count rebuilt on open (O(|G|)).

### 3.2 What assumes RAM residency
All structures; the open-time backfill/hydration; the DescribesSnapshot fallback label scan (cheap in RAM, an O(label) scan on disk); roaring set values per key.

### 3.3 Required change under R1
- One **generic B+tree on the page cache** (variable-length keys, optimistic lock coupling or latch crabbing, WAL-logged structure modifications, sibling links for range scans, bulk-load, prefix compression optional). Prior art: Neo4j GBPTree (P1 §10.9), LeanStore/vmcache B-tree (MIT), bbolt node layout (MIT), PG nbtree (`_bt_doinsert` for unique checking).
- **Token (label / relationship-type) index**: B+tree keyed by `(tokenID, idRange)` with a 64-bit bitset value — Neo4j 5.26 `TokenScanKey{int tokenId; long idRange}` / `TokenScanValue{long bits}`, `RANGE_SIZE = 64` (`community/kernel/.../index/schema/TokenScanKey.java:27-28`, `TokenScanValue.java:26,32`). Replaces `graph/index/label` and the roaring tombstone/label bitmaps; bitmap intersection operators read decoded ranges.
- **Property indexes**: B+tree keyed by `(encoded value, entityID)`; hash index re-hosted as a B+tree on `(hash(value), value, id)` or dropped in favour of the ordered tree (decision D10). BSI: re-host bit planes as paged bitsets or retire (D10).
- **UNIQUE**: enforced in the B+tree leaf under the leaf latch (PG `_bt_doinsert` holds the buffer lock across `_bt_check_unique` and insert), keeping today's test-and-reserve semantics and the rollback that releases only own reservations.
- **Visibility of index entries** (D9): recommended entries carry no snapshot proof; every hit is rechecked against the record version at the reader's snapshot (PG heap recheck), entries removed only by vacuum past the horizon. This removes `DescribesSnapshot` fallback scans.
- **Count store**: durable B+tree of counters, updated by committed transactions, logged in the WAL, recovered by redo (Neo4j counts store, P1 §6). Exactness at a snapshot: counts are present-state; decide whether `count{}` rewrites need snapshot exactness (today `LabelCountExact` gates exist).
- **Statistics**: persist the HLL/histogram sketches in a metadata page or rebuild by sampling pages (bounded I/O) instead of a full scan.
- **No open-time rebuild**: all indexes recovered by WAL redo from the checkpoint.
- Index build (`CREATE INDEX` backfill, `cypher/exec/create_index.go`, parallel backfill) becomes a sequential scan with a ring buffer and a bulk-loaded B+tree, under the budget.

### 3.4 Risks
TCK index/constraint scenarios; uniqueness under concurrency (`cypher/merge_race_test.go`); B+tree concurrency is a classic source of latent corruption — needs a dedicated stress + crash battery; hot root/leaf contention under 1 024 goroutines.

### 3.5 Dependencies / decisions
§8 page cache, §5 WAL/recovery, §2 visibility. D9, D10.

---

## 4. Adjacency structures and `search/`

### 4.1 Current design
- `adjlist.AdjList` (`graph/adjlist/adjlist.go:147`): 256 shards aligned with the Mapper, `slotsRef atomic.Pointer[shardSlots]`, `slots []unsafe.Pointer` of `*adjEntry`; COW entry republish per write; `Compact`; exclusive build windows for bulk/recovery; `PinSnapshot`; versioned views (`mvcc_adj.go`, `mvcc_view.go`).
- Degree-adaptive ordering: `docs/design-degree-adaptive-adjacency.md`, `csr.OrderRuns` (`graph/csr/order.go:93`).
- `csr.CSR[W]` (`graph/csr/csr.go:34`): `vertices []uint64` sized MaxNodeID+1, `edges`, `weights`, `handles`; builders `BuildFromAdjList[Ctx|AsOf|Live]` (`csr.go:64-167`), `BuildReverse` (`:715`), `BuildSymmetric` (`:847`), `BuildSymmetricFromAdjList` (`symmetric_build.go:38`), intersection (`intersect.go`).
- `graph/generation`: refcounted CSR generations (example 33).
- `search/`: every algorithm takes `*csr.CSR[W]` (listing below). `search/extern`: `BFS`, `PageRank` over `csrfile.Reader` (mmap) with O(V) arrays in RAM. Note: CLAUDE.md "Algorithms accept a `graph.Graph` interface" is stale — no algorithm does.

### 4.2 Classification of `search/` under R1
| Class | Algorithms (file) | R1 policy |
|---|---|---|
| A. Local, frontier-bounded — runnable through a store cursor (RAM O(visited)) | BFS, DFS (`search.go`), BFSDirectionOpt (`bfs_do.go`, needs in-edges), BiBFS (`bibfs.go`), Dijkstra/DijkstraInto (`dijkstra.go`), BidirectionalDijkstra (`bidijkstra.go`), AStar (`astar.go`), BellmanFord (single source, but O(V·E) passes; `bellman_ford.go`), Yen / Eppstein / KShortestPathsLoopless (`yen.go`, `eppstein.go`, `kshortest_loopless.go`), PersonalisedPushPageRank (`centrality/ppr_push.go`), SSSP stateful (`sssp.go`) | Add an adjacency-source abstraction (cursor-backed implementation over a pinned snapshot) next to `*csr.CSR`; visited/distance maps charged to the budget, typed error on exhaustion |
| B. Whole-graph, vertex arrays only + edge streaming (semi-external) | PageRank (`centrality/pagerank.go`), WCC/WCCParallel, KCore, CountTriangles(Parallel) (needs ordered runs), LabelPropagation, Eigenvector, Katz, Diameter (BFS sweeps), TopologicalSort | Explicit projection: stream edges from the store or a `csrfile` export; O(V) arrays charged to budget or page-cache-backed arrays (D11) |
| C. Whole-graph, random access, super-linear state | TarjanSCC, HopcroftTarjanBCC, Hierholzer(Undirected), Betweenness(Parallel, Weighted), Closeness, Harmonic, Leiden, KruskalMST, PrimMST, TransitiveClosure, DijkstraAPSP/JohnsonAPSP(Parallel), FloydWarshall(Parallel), HopcroftKarp | Explicit in-RAM `csr.CSR` materialisation of a snapshot projection under the shared budget; typed error when it does not fit |
| D. Not graph-store based | `flow.*` (own `Network`), Hungarian, StoerWagner | Unchanged |

### 4.3 Required change
- Retire `adjlist` as the storage of record; adjacency lives in node records (sparse, inline, both directions, typed and versioned) and per-node dense B+trees keyed by `(type, dir, neighbour, relID)` (P1 §10.3; Neo4j threshold 255 rels per type — measure).
- `csr` stays as the **analytic projection** type: new builder `csr.BuildFromStore(ctx, snapshot, filter, budget)` streaming node order, charging the budget; `BuildReverse/BuildSymmetric` likewise budgeted.
- `csrfile` stays as the read-only export (Tier 2); add `export` from a snapshot of the paged store (streaming, no full in-RAM CSR) — today `csrfile.WriteToFile` needs a `*csr.CSR` in RAM.
- `graph/generation` survives for projections only.
- `search/extern` keeps working on exports; extend only if class B needs it (D11).

### 4.4 Risks
- Efficiency: class A over cursors is slower than over CSR for in-cache graphs; keep CSR projection available and let the planner/caller choose.
- Correctness: projections must be built at one snapshot (current `BuildFromAdjListAsOf` semantics).
- Concurrency: long projection builds pin a snapshot → undo growth (revocation applies).

### 4.5 Dependencies / decisions
§1 records, §8 budget. D11 (O(V) arrays policy), D12 (sparse/dense threshold and dense layout).

---
## 5. Persistence `store/`

### 5.1 Current design (package by package)
| Package | Lines (non-test) | Role today | R1 verdict |
|---|---|---|---|
| `store` (`db.go`, `open.go`) | 703 | `Open/OpenCtx` = recovery → clean gate → `wal.OpenWithSyncLatency` → `res.NewStoreCapped` → `compactAdjacency` (`open.go:266-347`); `DB.Close` order (checkpointer stop → WAL close, quiesce via `RunUnderCommitLock`) | **Keep the composition and teardown order; rewrite Open** (no graph rebuild; open = read control/checkpoint, redo WAL tail onto pages) |
| `store/wal` | 3 753 | Segmented log + durable control file, frame v4 header 36 B (magic `GGWA`, version, flags, length, position, prevLen, store id, CRC32C; `format.go:1-80`), `AppendRun` (`writer.go:899`), leader/follower `SyncGroup` (`:1142`), `MarkCheckpoint` (`:1336`), `ReclaimSegments` (`:1456`), `Truncate` (`:1522`), fsync policy (`docs/isolation-design.md:891`), parent-dir fsync, `O_NOFOLLOW`, file lock | **Reuse framing, segments, control file, group commit, reclamation.** New payload types (D4) and a monotonic LSN = logical position (already in every frame) |
| `store/txn` | 5 621 | `Store`/`Tx`: buffers `Op`s (`txn.go:1160-1190`, kinds `:209-368`), applies in memory as an uncommitted txn, appends one contiguous run + `OpCommit`, `SyncGroup`, then publishes; id reservations annex (`idreserve.go`, `annex.go`); codecs (`codec.go`, `weight_codec.go`) | **Keep the transactional surface and codecs; replace apply** (storage API + page writes) and the WAL payload (logical ops keyed by user keys are not idempotent on pages) |
| `store/snapshot` | 12 904 | Whole-graph snapshot directory (`manifest.json` + per-component files, CRC32C, `.tmp` + rename + dir fsync; `manifest.go:1-10`), capture at an MVCC instant (`capture.go`), streamed writers/readers (`stream_full.go`, `stream.go`) | **Remove as primary format**; keep the readers only inside the migration tool (§5.6) |
| `store/checkpoint` | 1 440 | Background goroutine: capture WHOLE graph under commit serialisation, write snapshot lock-free, `MarkCheckpoint`, reclaim segments (`checkpoint.go:1-36`; `csr.BuildFromAdjListAsOf` at `:1020`) | **Replace** by fuzzy page checkpoint (§5.4); keep goroutine lifecycle, triggers, `Stats`, crashpoints pattern |
| `store/recovery` | 5 825 | Load snapshot + replay WAL into a fresh `lpg.Graph` (`recovery.go:1-20`); legacy formats (`legacy_*.go`, `compat_replay.go`), index payload facts (`index_payloads.go`), id replay, clock restore | **Replace** by page-redo recovery (§5.5); legacy readers move to migration |
| `store/csrfile` | 1 906 | Immutable mmap CSR format v1 (`format.go`, `docs/csrfile-v1.md`) | **Keep as read-only analytic export** |
| `store/bulk` | 542 | WAL-bypassing CSR loader → csrfile | Keep (export/bench path) |
| `store/bulkimport` | 808 | Builds an `lpg.Graph` from records and publishes a snapshot (`bulkimport.go:1-25`, `publish.go:219`) | **Replace**: build the paged data file directly (§5.7) |
| `internal/lpgrestore`, `internal/snaprestore`, `internal/lpgbuild` | ~1 080 | Restore glue between snapshot and lpg | Remove after migration tool exists |

### 5.2 New data-file format (to design; none exists)
- One data file (or one per store kind: nodes, relationships/dense trees, properties/overflow, indexes, undo) — decision D7. Fixed page size, 8 KiB candidate (P1b §10 R1.1), 4 KiB to be measured.
- **Page header** (every page): page LSN (8 B, first field, as PG requires for FPI logic), CRC32C over the page, page type, format version, owner id (for B+tree pages), free-space fields.
- **File header / meta pages**: magic, format version, store id (match WAL control store id), page size, root page ids (token index, id maps, count store, schema), checkpoint redo LSN, clean-shutdown flag, high-water ids.
- **Free-space and id allocation**: per-store free page list or bitmap pages (WAL-logged); id allocators (node, relationship, property, overflow, undo) with crash-safe state and bounded in-RAM free-id caches; reuse only past the horizon (P1 §10.10). Today ids are never reused and per-shard reservations are WAL-logged (`docs/design-wal-v2.md` #3021 B) — that mechanism is reusable for high-water marks.
- **Checksums**: CRC32C (`hash/crc32` Castagnoli — already used by WAL and snapshot) verified on every page read from disk; mismatch = typed corruption error, fail-stop.
- **Torn pages**: APFS and ext4 do not guarantee atomic 8 KiB writes. Options D13: full-page images in the WAL on first modification after a checkpoint (PG: `needs_backup = (page_lsn <= RedoRecPtr)`, `src/backend/access/transam/xloginsert.c:604-625`, REL_18_7) vs a double-write file (InnoDB, insight only) vs shadow pages (Kùzu). Recommendation: FPI — reuses the WAL, no second write path.
- **Endianness/alignment**: little-endian fixed; records never straddle pages; arithmetic addressing `page = id / perPage` (P1 §10.2).
- **Security**: every length/offset decoded from a page is bounds-checked before use (existing precedent: `store/snapshot/lenguard.go`, `wal` `maxFrameSize`, `framePayloadEagerCap`); optimistic reads must not allocate from untrusted lengths before validation.

### 5.3 fsync ordering (WAL-before-data)
1. Commit: append txn run → `SyncGroup` → publish (unchanged ordering: durable then visible).
2. Page write-back (eviction or checkpoint): ensure WAL durable up to the page LSN (`SyncGroup(pageLSN)`) **before** `pwrite` of the page — new rule enforced in the page cache flush path.
3. Checkpoint: flush dirty pages with recLSN < target; `fsync` data file(s) (Go `os.File.Sync` uses `F_FULLFSYNC` on Darwin — `$GOROOT/src/internal/poll/fd_fsync_darwin.go:22`, verified go1.27.4); then write checkpoint record + `MarkCheckpoint(redoLSN)` (control file tmp + rename + parent-dir fsync, existing); then reclaim segments below redo LSN.
4. File creation/extension: parent-directory fsync after create (existing helpers `parent_fsync_unix.go`); `fallocate`/extension followed by fsync before pages beyond the old EOF are referenced from durable metadata.
5. fsync failure policy: unchanged — never retry, fail-stop (`docs/isolation-design.md:891-934`), now also for data-file fsync.

### 5.4 Checkpoint design (fuzzy, non-blocking)
Dirty page table in the page cache (frame → recLSN); checkpoint record holds redo LSN = min recLSN; background writer flushes with a rate limit and ring-buffer I/O; no commit lock (only the WAL append of the checkpoint record). Triggers: WAL bytes since last checkpoint, time, shutdown (`WithFinalCheckpoint`). Undo/version pages flushed like any page. Replaces the O(|G|) capture.

### 5.5 Recovery algorithm (decision D4 with D1)
- **ARIES (analysis → redo repeating history with page-LSN guard → undo losers with CLRs)** — required if pages may contain uncommitted data (steal) — PG-style physiological redo records + logical undo.
- **Redo-only** — possible if no uncommitted byte ever reaches a page (no-steal for uncommitted, or Neo4j-style apply-after-commit with tx state in RAM); simpler, but bounds transaction size by RAM/cache.
- **Neo4j undo-then-redo** (P1 §10.8) — only needed when derived structures compute updates from the store during apply; with B+trees WAL-logged physiologically it is not needed.
Recommendation: ARIES-lite: physiological redo, page-LSN idempotence, FPI torn-page repair, logical undo from version pages for losers. Recovery must also restore the MVCC clock (`MaxCommitTS`), id high-water marks, and rebuild the commit-status table as "everything committed in the WAL is committed; every other txid aborted".

### 5.6 Migration from existing stores
Existing store = WAL v2 directory + snapshot directory. A one-shot, offline, crash-safe migration tool: read the snapshot with the streamed readers (`stream_full.go`/`stream.go` avoid holding decoded components) + replay WAL tail, writing the paged file through the bulk builder (§5.7); publish by rename + dir fsync; refuse to open an old-format directory with the new engine except through the tool (format version gate). Gap: the WAL replay path still rebuilds an in-RAM `lpg.Graph`; streaming migration of a store larger than RAM needs the snapshot components merged with the WAL tail by key — to be designed (coverage gap G4).

### 5.7 Bulk import
Neo4j block importer pattern (P1 §8.2, §10.12): sequential node append; input-id → NodeID map on disk (page-cache backed); relationships externally sorted by source/target node id and applied per node in id order in memory-sized rounds; indexes bulk-loaded bottom-up; one fsync at the end; WAL bypass with a "built" marker so recovery never sees a half-built file. Replaces `store/bulkimport` + `cmd/gograph-import` internals; `store/bulk` (csrfile) unchanged.

### 5.8 Risks
Durability: WAL-before-data and FPI rules are new invariants — each needs crashpoints. Security: on-disk page parsing becomes the largest attack surface (poisoned store directory threat model already adopted by the project). Efficiency: FPIs inflate WAL after each checkpoint; measure.

---

## 6. Cypher execution (`cypher`, `cypher/exec`, `cypher/ir`)

### 6.1 Current design
- `cypher.Engine` over `lpg.Graph[string, float64]` (`cypher/api.go`, 28 525 lines), optional `txn.Store` (`EngineOptions.Store`, `api.go:851-…`). Writes apply eagerly with an in-memory undo log (`cypher/undo.go`, `undo_record.go`); durability through `txn.Tx`.
- Scans: `AllNodesScan` via `Mapper.Walk` (`cypher/exec/scan_all.go:6-93`), parallel scan windows (`parallel_scan_window.go:175`), label scan over roaring bitmaps (`scan_label.go`), index scans (`scan_index_hash.go`, `scan_index_btree.go`, `rel_index_scan.go`), count scans (`label_count_scan.go`, `all_nodes_count_scan.go`).
- Expand / VarLengthExpand / ShortestPath / ExpandIntersect / OptionalExpand over whole-graph `CSRAdjacency` (`expand.go:81,464`), built by `csrPairFromGraphAt` (`api.go:27509`) and cached per `TopoGeneration` (`csr_pair_cache.go`); per-source forward-only `liveOutAdjacency` for write transactions (`exec/live_adjacency.go`).
- Pipeline breakers: Sort, Top, Distinct, Eager, EagerAggregation, HashJoin (row and columnar), parallel aggregate, collect — bounded by row-count caps + `byteBudget` (`exec/byte_budget.go`) + `internal/memtrack` statement tracker (`EngineOptions.MemoryBudget`, `MaxStatementMemory`, `MemoryAdmissionWait`); exceeding → typed error. **No spilling anywhere** (no `spill` implementation in the module).
- ShortestPath keeps `map[uint64]...` predecessor/seen/dist maps (`exec/shortest_path.go:460,522,700,938-1015`).
- Planner: estimates from count store and stats; plan cache (`PlanCacheCapacity`), many optimisation switches (`EngineOptions` fields `Disable*`).
- Out-of-package reach into storage internals: 24 non-test files in `cypher/` call `.AdjList()`, plus `.Mapper()`, `NodeIndex()`, `LabelBitmapAsOf`.

### 6.2 Required change
- **Storage API port**: every access path in `cypher/` and `cypher/exec` moves to the cursor API (§1.3). Largest single refactor of the programme (api.go alone has 74 direct adjacency references).
- **Cursor-based Expand** (both directions, type-filtered, dense-node tree seek by type/dir) replacing CSR pair builds; retire `csr_pair_cache`, `liveOutAdjacency`, `liveTopoLog` journal (statement-level stability then comes from the snapshot + own-write visibility rules of the storage layer — must be re-proved for the "CREATE above an open traversal" case the journal handles).
- **ExpandInto / intersection** via neighbour-range seeks on dense trees or sorted inline runs.
- **AllNodesScan**: sequential node-page scan with ring buffer; morsels = page ranges.
- **Label scan / intersection**: token-index range cursors; bitmap ops on 64-bit ranges.
- **Count rewrites**: durable count store.
- **Shortest path / varlen**: frontier state charged to the budget; bidirectional search over cursors; typed error or spill when exceeding (D14).
- **Spill-to-disk** for Sort (external merge), HashJoin/Aggregation (radix partitioning, DuckDB `TemporaryMemoryManager` pattern, P1b §9.2), Distinct, Eager, collect — or explicit decision to keep typed-error-only (D14). Temporary files under the store dir or a configured temp dir, deleted on close, charged to a disk quota.
- **Undo log** → storage-level abort (MVCC withdrawal); constraint journal adjustments.
- **Plan cache**: unchanged in structure; cache keys that embed NodeIDs must handle id reuse.
- **Statistics**: read from persisted sketches / count pages.
- **Index hydration / payload logic** (`index_hydration.go`): removed (indexes durable).
- **Result materialisation**: `Result.materialize` and `MaxResultBytes` unchanged; results stream (`docs/result-streaming-design.md`).

### 6.3 Risks
TCK (3 897 scenarios), especially ordering-sensitive scenarios that today rely on CSR run ordering (`csr.OrderRuns`, "ordered by (destination, handle)" in `live_adjacency.go`) — openCypher result order is unspecified unless ORDER BY, but the TCK checks with `in any order` vs `in order`; verify every `in order` scenario does not depend on adjacency order. Performance regressions for in-cache graphs.

---

## 7. Bolt, observability, configuration, cancellation, backpressure

### 7.1 Current design
- `bolt/server` (8 228 lines) uses `cypher.Engine`; `bolt/server/entity_struct.go` imports `lpg` for value conversion; shutdown drains connections then closes `store.DB` via `Options.Closer`; errors mapped (e.g. `mvcc.ErrSerializationConflict` → `Neo.TransientError.Transaction.Outdated`).
- Metrics: `internal/metrics` (no-op default, Prometheus backend via `metrics.SetBackend`), `metrics/` facade; MVCC stats (`mvcc_stats.go`), WAL/checkpoint/csrfile counters.
- Configuration: `store.Options[N,W]` (`open.go:68-111`: Codec, WeightCodec, ReplayMaxTxnOps, MaxTxnOps, ResumeTxnSeq, CloseOptions, AllowUnclean, SyncLatency), `adjlist.Config` (`MaxShardCapacity`, `Weightless`), `cypher.EngineOptions` (≈35 fields incl. memory budgets), `internal/memlimit` (reads GOMEMLIMIT / cgroup, never sets).

### 7.2 Required change
- **Options**: `PageCacheBytes`, `MemoryBudgetBytes` (shared: pages + versions + query), `PageSize` (fixed at create), `DirectIO`/`NoCache` (Linux `O_DIRECT`, Darwin `F_NOCACHE`), `CheckpointWALBytes`/`CheckpointInterval`, `EvictionReserve`, `TempDir`/`SpillQuota`, `UndoRetentionBytes` (replaces retention budget estimate) — budget split per D17. `adjlist.Config` retired. `lpg.New` gains a store-backed constructor (D3).
- **Context and cancellation**: every blocking page fault, eviction wait, WAL wait and spill I/O honours `ctx`. Today many read methods take no ctx (`NodeProperties(n)`); with I/O they become blocking — API change (D2).
- **Backpressure**: typed errors `ErrCacheExhausted` (all frames pinned/latched after bounded eviction laps, P1 §10.4), `ErrMemoryBudget` (existing memtrack sentinels reused), `ErrDiskFull` (ENOSPC → fail-stop for WAL; typed for spill), mapped to Bolt `Neo.TransientError.General.MemoryPoolOutOfMemoryError` / `TransientError` codes (Bolt mapping to verify with the Bolt specialist).
- **Metrics**: page cache hits, misses (faults), evictions (clean/dirty), flushes, bytes read/written, cooperative-eviction count, exhaustion errors, pinned frames, dirty ratio, checksum failures, FPI count/bytes, checkpoint duration/redo distance, undo bytes, purge lag, budget used per consumer (pages/versions/query/spill), spill bytes. Goroutines (evictor, checkpointer, vacuum/purge, prefetcher) labelled with `pprof.SetGoroutineLabels` per CLAUDE.md observability rules.

---

## 8. Memory budget and platform facts

### 8.1 What stays in RAM regardless, and its bound
| Structure | Bound |
|---|---|
| Page frames (arena) | = `PageCacheBytes` exactly (anonymous `mmap`, pointer-free; P1b §8.1, `syscall_bsd.go:528`) |
| Frame metadata (state/version word, page id, usage count) | ≈16 B × frames (Go memory, atomics, visible to `-race`; P1b §8.3) |
| Page table (page → frame), dense per-file arrays, 2-level lazy | ≈8 B per **file page** (P1b §9.2: 0.1 % of DB at 8 KiB) — grows with the database, not the cache; must be counted in the budget |
| Tokens (labels, types, property keys), schema (constraint/index defs) | O(vocabulary), small |
| Commit-status table, active tx state, claim/txWait table, horizon (1 024 slots) | O(active transactions + recent commits) |
| Free-id caches, dirty page table | bounded constants |
| WAL writer buffer | bounded constant |
| Query memory (memtrack Pool) | `MemoryBudget` share; spill or typed error beyond |
| Plan cache, regex/filter caches, stats sketches | capacity-bounded (existing options) |
| Count-store deltas since checkpoint (if not paged) | O(distinct counters touched) |

### 8.2 GC-free memory in Go
Anonymous `MAP_ANON|MAP_PRIVATE` region outside the Go heap; never holds Go pointers; accessed via `unsafe.Slice`/offsets; `GOMEMLIMIT` does not see it (`internal/memlimit` must add it explicitly to derived ceilings). `github.com/edsrzf/mmap-go` is already a dependency; `golang.org/x/sys/unix` too.

### 8.3 Platform consequences
- **Race detector is blind to mmap memory** (`$GOROOT/src/runtime/race_arm64.s:150-170`, P1b §8.3): genuine races on page bytes are invisible. Mitigations: latch words in Go memory; a build tag that allocates frames from the Go heap so `-race` sees page accesses (Pebble `useGoAllocation` pattern); deterministic interleaving tests for latch protocols; checksum-on-read in debug builds.
- **Darwin `MADV_DONTNEED`/`MADV_FREE` are hints** (P1b §8.2): a fixed-size arena (cache = mapping) is the only deterministic RSS bound on Darwin; no vmcache 1:1 mapping on Darwin.
- **Buffered I/O double caching**: the OS page cache is not part of RSS but competes for RAM; Darwin `F_NOCACHE`, Linux `O_DIRECT` (aligned) or `posix_fadvise(DONTNEED)` — D7/option.
- **`fsync` on Darwin = `F_FULLFSYNC`** (verified above): expensive; group commit and checkpoint batching matter more on Darwin.

---

## 9. Tests and tooling impact (test work listed separately per user rule)

| Suite | Size today | Impact |
|---|---|---|
| `graph/lpg` | 645 tests, 57 benches | Most tests target in-memory internals and `...HookForTest` seams — rewrite or retire; behavioural tests (API contracts) reusable after API change |
| `graph/adjlist` | 135 / 21 | Retired with the package (keep only if adjlist survives for projections) |
| `graph/mvcc` | 98 / 10 | Primitives survive; add commit-status table tests |
| `graph/csr` | 75 / 11 | Survive; add `BuildFromStore` tests |
| `graph/index/*` | 287 / 53 | Re-target to B+tree-backed indexes |
| `store/wal` | 116 / 10 | Mostly survive (framing); add new payload/FPI tests |
| `store/txn` | 148 / 4 | Re-target apply path |
| `store/recovery` | 224 / 3 | Replaced; legacy tests move to migration tool |
| `store/snapshot` | 368 / 6 | Retired except migration readers |
| `store/checkpoint` | 64 / 5 | Replaced |
| `store/csrfile`, `store/bulk` | 80+20 | Unchanged |
| `store/bulkimport` | 19 | Replaced |
| `cypher` (incl. TCK) | 4 791 / 267 | Must stay green; internals-coupled tests (csr pair cache, live adjacency, hydration) retire |
| `search` | 492 / 56 | Unchanged for CSR; add cursor-source parity tests |
| `bolt` | 596 / 38 | Mostly unchanged; new error mappings |
| `internal/crashinject` + `cmd/crashinject-helper` | 31 tests, ~20 scenarios (`main.go:180-213`) | Scenario set rewritten for page-flush, checkpoint, FPI, undo, purge, bulk build, migration crashpoints |
| `internal/sim` (DST) | 1 096 tests, 107 k lines | Large adaptation: simulators drive lpg internals and snapshot/recovery paths |
| `internal/isolationtest`, `internal/invariants`, `internal/shapegen` | — | Re-target to new storage API |
| Examples | all 37 import internals (csr/adjlist/snapshot/recovery/csrfile/generation/AdjList()) | Adapt; `05_out_of_core`, `18_oocore_pipeline` stay valid as export-tier demos; new larger-than-RAM example needed |
| `bench/perf`, `bench/*` | many tasks touch lpg/mvcc/durability | Re-baseline; new page-cache benchmarks |

New test families required: page-cache concurrency (latch protocol, optimistic read validation, eviction under 1 024 goroutines), `-race` heap-frame build, B+tree property tests (rapid) + crash tests, torn-page injection (`internal/testfs` extension: partial page writes at sector granularity), WAL-before-data assertion tests, cache-exhaustion backpressure tests, larger-than-RAM acceptance (§11), migration round-trip, goleak on all new goroutines.

**RAM-drive rule conflict**: CLAUDE.md mandates the RAM drive for test data. Larger-than-RAM tests cannot place their data on a RAM drive (it consumes the RAM the test must exceed) — they need the real-disk exception, and the 8 GiB `/Volumes/GGRam` cannot host them.

---

## 10. Documentation and ADRs
No ADR folder exists (`docs/decisions`, `docs/adr` absent). Required:
- New: storage architecture (R1) ADR set (page cache, file format, record formats, MVCC re-host, recovery algorithm, checkpoint, indexes, API break, memory budget), `docs/storage-format-v1.md` (byte layout), `docs/page-cache.md`, migration guide, larger-than-RAM operations guide.
- Rewrite: `docs/persistence.md`, `docs/isolation-design.md` (visibility argument moves from `CommitInfo` pointer to commit-status table), `docs/design-mvcc-*.md` (delta chains, vacuum, abort withdrawal), `docs/count-store-design.md`, `docs/statistics-design.md`, `docs/design-schema-indexes-376.md`, `docs/design-bulk-import.md`, `docs/tier2.md`, `docs/csrfile-v1.md` (role: export only), `docs/test-layers.md` (real-disk exception), `docs/metrics.md`, `docs/maxnodeid.md`, `docs/acid-audit.md`.
- Retire/mark historical: `design-node-record-2026-11.md`, `design-node-memory.md`, `design-space-reclamation.md`, `columnar-edge-properties-design.md` (as storage), `design-wal-v2.md` (partially), snapshot-centred sections.
- README (line 4 claims scaling "to graphs that exceed RAM" — today true only for the Tier 2 adjacency-only path), `doc.go:4,36`, CLAUDE.md "Intended Architecture" table and "Algorithm conventions" (stale: algorithms take `*csr.CSR`, not `graph.Graph`), package docs of every changed package, godoc concurrency contracts for every new exported type.
- Stale doc noticed: `cypher/api.go:89-95` says a concurrent reader can observe an open transaction's uncommitted writes ("read-uncommitted for readers"), which contradicts `docs/isolation-design.md` (versioning makes them unobservable). Out of scope; reported in §16.

---

## 11. Larger-than-RAM acceptance

Goal statement to prove: with a page cache of C bytes and total budget B, every write, read and search on a store of size S ≫ C completes correctly, RSS stays ≤ B + fixed overhead, and nothing fails except with a typed error.

Proposed protocol:
1. **Cache-ratio tests (portable, CI-sized)**: C = 32–64 MiB, S ≥ 16×C (e.g. 1–2 GiB store on real disk), workloads: point reads, 1–3 hop expands, label scans, index seeks, writes with concurrent readers at 1/8/64/256/1024 goroutines, checkpoint during load, kill -9 + recovery. Assertions: correctness oracle (shadow model or replay comparison), `RSS ≤ B + overhead` sampled via `proc_pid_rusage` `ri_phys_footprint` (Darwin) / `/proc/self/status VmRSS` (Linux), page-fault and eviction counters > 0 (proves the data did not fit), no `ErrCacheExhausted` under budgeted concurrency, goleak clean.
2. **Hard-limit tests (Linux)**: cgroup v2 `memory.max` = B + overhead; the process must not be OOM-killed; GOMEMLIMIT set to the Go-heap share. Darwin has no cgroup; `RLIMIT_AS`/`RLIMIT_DATA` enforcement for mmap on Darwin is **UNVERIFIED** — do not rely on it; Darwin acceptance uses (1).
3. **Physical larger-than-RAM run (manual, soak/nightly layer)**: store > 32 GiB RAM on `/Volumes/DataAUX` (49 GiB free → ~40 GiB store feasible, tight) with `F_NOCACHE` so the OS page cache does not mask I/O; LDBC SNB-like workload; report latency vs hit ratio (Neo4j publishes no such numbers — P1 §6 doc gap).
4. **Open-time bound**: open of an S-sized store touches O(WAL tail + metadata) pages — assert page-read count at open ≪ S/pageSize.
5. **Search**: class A algorithms over cursors on S ≫ C; class B/C return a typed budget error when projection exceeds budget, and succeed when budget allows.

---
## 12. Existing assets that already move toward R1

| Asset | Location | Helps? |
|---|---|---|
| WAL framing, segments, control file, store id, group commit, segment reclamation, fsync-failure policy | `store/wal` | **Yes, directly** — LSN = frame position already exists |
| Transactional surface, codecs, id-reservation annex, commit contiguity | `store/txn`, `docs/design-wal-transaction-contiguity.md` | Yes (surface and codecs); apply path replaced |
| Crashpoint hooks + subprocess kill harness | `internal/crashpoint`, `internal/crashinject`, `cmd/crashinject-helper` | Yes, the harness; scenarios rewritten |
| Fault-injecting files (partial writes, ENOSPC, fsync failure/delay) | `internal/testfs` | Yes; extend with sector-granular torn writes |
| Seeded fsync latency | `internal/synclatency`, `store.Options.SyncLatency` | Yes |
| Engine-wide memory accounting (Pool / Stmt / Local, admission queue) | `internal/memtrack`, `internal/memlimit`, `exec/byte_budget.go` | Yes — base of the shared budget |
| MVCC primitives (timestamp space, Visible, Conflicts, Clock, Horizon, DepthHist, WriteCounters) | `graph/mvcc` | Yes; `CommitInfo` pointer replaced |
| Retention budget + revocable readers + `ErrSnapshotTooOld` | `graph/lpg/mvcc_retention.go` | Yes (policy) |
| Streamed snapshot readers | `store/snapshot/stream.go`, `stream_full.go` | Yes, for migration |
| Tier 2 csrfile + semi-external BFS/PageRank + bulk CSR loader | `store/csrfile`, `search/extern`, `store/bulk` | Yes as analytic export tier; **not** a primary store (immutable, adjacency only, `docs/csrfile-v1.md`) |
| Length guards for untrusted on-disk lengths | `store/snapshot/lenguard.go`, `wal` `maxFrameSize` | Yes (pattern) |
| In-memory B+tree | `graph/index/btree/bplus.go` | Algorithmic reference only (pointer-based nodes) |
| CSR generation swap | `graph/generation` | Yes for projections |
| Token registries (COW, lock-free) | `lpg.LabelRegistry`, `PropertyKeyRegistry` | Yes, kept in RAM; persistence added |
| Off-heap / mmap dependency | `github.com/edsrzf/mmap-go`, `golang.org/x/sys` in `go.mod` | Yes |

No existing code implements a page cache, a paged record store, a disk B+tree, physiological WAL records, or spilling.

---

## 13. Wave B — gap analyses

### 13.1 G1 — write-path claim/wait protocol and its mapping onto D1a record stamps

**Current protocol, as read** (HEAD `e261f929`):
1. **Begin.** `Graph.beginWrite` (`graph/lpg/mvcc_write.go:138`) acquires a `writeCtx` (`mvcc_writectx.go:357`, pooled) with `startTS` = contiguous commit frontier (`Clock.ReadTS`) and a fresh txid (`Clock.NextTxID`, `mvcc_txn.go:109`). Bounded transactions (durable store commits, `Graph.ApplyDurable`, `lpg.go:1472`) carry a txid recognised by `mvcc.IsBoundedTx` (`graph/mvcc/mvcc.go:763`) and are entered in the `txWaitTable` before they can write (`txwait.go:17-28`).
2. **Claim = write.** Every write installs an uncommitted version at the head of the object's chain, stamped with the txid; the version IS the claim, held until commit or abort (`txwait.go:47-51`). Before installing, the store reads its head stamp (`nodeLabelShard.headStamp` `mvcc_writectx.go:586`, `nodePropShard.headStamp` `:601`, `nodeLifeHeadFor`/`nodePropHeadFor`/`nodeLabelHeadFor` `mvcc_node_conflict.go:51-73`) and calls `writeCtx.conflicts(head)` (`mvcc_writectx.go:463`) = `mvcc.Conflicts(headTS, startTS, txID)` (`conflict.go:144`): refuse unless the head is the writer's own or committed at or before `startTS` (first-updater-wins; Memgraph `PrepareForWrite`).
3. **Unit of conflict = the node** (`mvcc_node_conflict.go:20-36`): each store claims first under its own shard lock, then cross-checks the other per-node stores' heads (`crossCheckNodeLife` `:88`); a race refuses at least one side. Adjacency claims at the source entry's version (`adjVersion`); the in-edge index is not claimed (unversioned).
4. **Doom.** The first conflict is CAS-recorded (`conflictErr`, `mvcc_writectx.go:501`); every later write of the transaction is refused (`conflicts` returns true when doomed, except while unwinding its own inverses, `w.undoing`).
5. **Wait.** A refused writer ends its own attempt (holding nothing), then parks FIFO on the blocking txid's entry (`txWaitTable.wait`), bounded by its budget/deadline; on the holder's end the queue is handed to the first live waiter with the rest behind it (`txwait.go:17-28`, `direct_tx.go:150-226`). No deadlock because waiters hold nothing; explicit (client-held) transactions are refused at once.
6. **Commit.** Durable path: commit ts allocated before the WAL fsync (`AllocateCommitTS`, `mvcc_write.go:671`) so the WAL record and the visible instant are the same number; after fsync `endWrite` (`:808`) stores the ts into the shared `CommitInfo` then publishes on the clock (`PublishCommit`); the frontier advances contiguously. Aborted/doomed: `abortRecord`, withdrawal by vacuum, allocated ts abandoned so the frontier never stalls (`:830-870`).

**Mapping onto D1a (in-place newest version, stamped txid, steal allowed):**
| Current element | R1 element |
|---|---|
| Uncommitted head version = claim | Record header `{stamp=txid, cid, undoPtr}` written in place under the page's exclusive latch; before-image appended to an undo page first (WAL-logged) |
| Per-store head stamps + node cross-check | One header per node record (D8b) → the cross-check disappears: labels, properties, existence and inline adjacency share one stamp. Same unit of conflict (node), no race window, simpler |
| `Conflicts(head, startTS, txID)` | Unchanged predicate; `head` = header stamp resolved through the commit-status table (txid → commit ts / in-flight / aborted) |
| Doomed transaction | Unchanged (`writeCtx` stays in RAM) |
| `txWaitTable` FIFO hand-off on txid | Unchanged, RAM, keyed by txid; release on commit-status publication |
| `CommitInfo.Commit(ts)` + `PublishCommit` | Commit-status slot store (one atomic) + `PublishCommit`; stamps lazily rewritten txid → ts (logged as a hint, no WAL needed if idempotent — decide in N2/N11) |
| Abort withdrawal by vacuum | Undo-apply of before-images (CLR-logged, D4a), then status = aborted |
| Dense adjacency entries | Per-entry stamps (an entry is a record of the dense tree, consistent with D8b); inserting into a dense node does not claim the node header — no hub contention |
| Sparse inline adjacency (both directions) | Covered by the node header: an edge A→B claims **both** A and B records. Today only A's adjacency entry is claimed. **Behaviour change: more conflicts on concurrently-connected low-degree targets** → measured by N5, user decision D19 |

Latching rule (new, required): header check + undo append + in-place write of one record happen under one exclusive page latch; a latch is never held across a wait, an fsync or a second page's latch acquisition except in a fixed order (B+tree crabbing order; for an edge A→B, lower page id first). To be reviewed by N7.

### 13.2 G2 — `cypher/api.go` storage touchpoints, grouped by surface
660 functions; 112 contain direct storage access (`.AdjList()`, `.Mapper()`, `.NodeIndex()`, label bitmaps, `csr.*`, `LoadEntry*`, `InNeighbour*`, `OutDegree*`, `HasEdge*`, `WalkNodeIDs`, `LiveNodeFilter`, `TopoGeneration`). Groups and their target need (§15):

| Surface group | Functions (api.go) | Need |
|---|---|---|
| Mutator adapters (write surface of the engine) | `lpgMutatorAdapter.*` and `walMutatorAdapter.*` (AddNode, AddEdge, AddEdgeH, RemoveEdge, RemoveEdgeByHandle, RemoveAllEdgesFrom, RemoveNode, SetNodeLabel, RemoveNodeLabel, SetNodeProperty, DelNodeProperty, SetEdgeLabel, NodePropertyInTx, HasEdge, HasEdgeHandle, EdgeHandles, OutDegree, OutDegreeInTx, OutNeighbours, InNeighbours, InNeighboursInTx, HasInNeighbourInTx, ResolveNodeID, ResolveNodeLabel, resolveID, countMarkFresh, WalkNodeIDs), `txViewRelMutator.HasEdge`, `newMutatorRowSchema` | N67 |
| Node enumeration and label resolution | `lpgNodeWalker.{WalkNodeIDs,NextNodeIDs,StreamsNodeIDs,NodeIDUpperBound,LiveNodeCount,LiveOrderHint}`, `lpgLabelWalker.WalkNodeIDs`, `walkMutatorNodeIDs`, `morselChunkSubplan.RebindMorsel`, `lpgLabelResolver.ResolveLabel(s)BitmapContext`, `useParallelScanForRows`, `parallelScanLeaf`, `tryBuildAllNodesCountScan`, `buildOpts.forWorker` | N68 |
| Entity materialisation (nodes) | `buildNodeValueFromID`, `upgradeNodeIDToValue`, `upgradeNodeIDToValuePartial`, `buildPartialNodeValueForFn`, `buildScalarPropertyFiller`, `buildScalarPropertyChunkFiller`, `scalarPropFills.fillRow`, `scalarPropChunkFills.fillChunk`, `rowNodeID` | N69 |
| Entity materialisation (relationships, paths) — slot/handle model replaced by relationship ids (D6b) | `buildRelationshipValueFromRow`, `resolveHopRel`, `decodeVLEHops`, `relStoredInverted`, `pathHopStoredInverted`, `slotHoldsHandle`, `relHasHandleSlot`, `edgePropsByHandleToExprMap`, `orientHandleEndpoints`, `fillSlotLabs`, `forEachResolvedSlotType`, `resolveSourceSlotTypes` | N69 |
| Whole-graph CSR pair | `csrPairFromGraph`, `csrPairFromGraphAt` (+ `csr_pair_cache.go`) | N70 (retired) |
| Neighbour helpers | `storedOutNeighbours`, `storedInNeighbours`, `inArcSourcesInTx` | N73 |
| Engine plumbing, schema, explain | `NewEngineWithOptions`, `ensureIndexManager`, `registerRecoveredConstraints`, `execUnderBarrier`, `runDDL`, `ListIndexes`, `scanLabelProperty`, `compilePlanCacheEntryContext`, `explainInputsForCtx`, `buildReadPhysicalNotes`, `buildOperatorRec`, `buildIRProjection`, `finalizeResult`, `ConstraintDef.kind`, `init` | N75 |

Other `cypher/` files with storage access (non-test, `.AdjList()`/`.Mapper()`/`NodeIndex()`): `pattern_eval.go`, `pattern_eval_varlen.go`, `pattern_verdict_memo.go`, `live_adjacency.go`, `labelled_hop_count.go`, `degree_rewrite.go`, `count_maintenance.go`, `lazy_node_list.go`, `entity_cell.go`, `constraint_check.go`, `stats_build.go`, `rel_index.go`, `reltype_instance.go`, `reltype_column.go`, `undo_record.go`, `index_binding.go`, `index_hydration.go`, `bsi_index.go`, `seek_set_plan.go`, `range_seek_plan.go`, `expand_dst_label_plan.go`, `csr_pair_cache.go`; and `cypher/exec`: `expand.go`, `expand_intersect.go`, `revtofwd.go`, `varlen_expand.go`, `shortest_path*.go`, `live_adjacency.go`, `scan_all.go`, `scan_index_hash.go`, `reltype_admit.go`. Assigned to N70–N74 by surface (§15).

### 13.3 G4 — migration of a store larger than RAM (design)
Input: a WAL v2 directory with a published snapshot (`manifest.json` + `csr.bin`, `mapper.bin`, `nodeids.bin`, `labels.bin`, `properties.bin`, `edgehandles.bin`, `tombstones.bin`, `indexdefs.bin`, `constraints.bin`, index payloads) and a WAL tail after the snapshot's redo position R.

Constraints observed in the readers: `ReadLabels` (`labels.go:631`), `ReadProperties` (`properties.go:1048`), `ReadEdgeHandles` (`edgehandles.go:375`) and `reader.Open` (`reader.go:29`, CSR) return whole readbacks; only properties and edge handles have streamed variants (`stream.go`, rmp #3134). Record order inside `properties.bin`/`edgehandles.bin` is not guaranteed by the code read (UNVERIFIED), so the design does not rely on it.

Pipeline (bounded memory = sort buffer + page cache; scratch disk ≈ 2–3× edge data):
1. **Gate and staging.** Refuse unless the old store is clean (`IsClean`); create `<dir>.migrating/`; the source directory is never modified.
2. **Streaming decode** of every component with new record-at-a-time readers (N80) verifying CRC as today (CRC known only at end → a mismatch aborts the migration, nothing published).
3. **External sort into per-kind runs** keyed for the bulk builder: nodes by NodeID (labels, properties, key from mapper), relationships by handle (CSR slots `src,dst,weight,handle` + type/properties from labels/edgehandles), adjacency entries by (src) and (dst) for both directions; tombstoned nodes dropped.
4. **Identity preservation.** Keep every NodeID (old `idx<<8|shard` values are valid dense-allocator ids under D5b; holes and tombstoned ids go to the free-id list) and use every edge handle as the relationship id (D6b), so `id(n)`/`id(r)` survive migration.
5. **Bulk build** through the paged bulk builder (N79): node store, relationship store, adjacency (dense threshold applied), key index, token index, property indexes from `indexdefs.bin` (payloads ignored; rebuilt by bulk load), constraints (validated during build; violation aborts), count store, statistics by sampling; one final fsync per file.
6. **WAL tail replay.** Open the built store with the new engine and replay the old frames after R through a compatibility decoder of WAL v3/v4 op records (N81) as ordinary transactions (same commit ts order, clock floor = max commit ts); bounded by the tail size.
7. **Publish.** Clean checkpoint, fsync, rename `<dir>` → `<dir>.v2-backup` and `<dir>.migrating` → `<dir>`, parent-dir fsync; format gate: the new Open refuses an old-format directory with a typed error naming the tool.
Crash at any step: the source is intact; restart from step 1 (idempotent; staging removed).

### 13.4 G5 — Bolt status codes for the new typed errors
GoGraph negotiates Bolt up to 5.6 (`bolt/proto/handshake.go:32`) and sends no GQLSTATUS (no `gql_status` in `bolt/`). Codes below follow Neo4j 5.26.35 `Status.java` (`community/common/.../kernel/api/exceptions/Status.java`) and `GqlStatusInfoCodes.java` (`community/neo4j-gql-status/...`); GQLSTATUS is recorded for when the server adopts the GQL error format (Bolt 5.7+, to be confirmed by the Bolt specialist, N10).

| GoGraph error (new) | Neo4j status code | Classification | GQLSTATUS (Neo4j 5.26) |
|---|---|---|---|
| `ErrCacheExhausted` (all frames pinned after bounded eviction laps) | `Neo.TransientError.Request.ResourceExhaustion` (`Status.java:100`) | Transient (retry) | `51N66` "resource exhaustion" (`GqlStatusInfoCodes.java:4566`) |
| Shared budget exceeded (engine-wide) | `Neo.TransientError.General.MemoryPoolOutOfMemoryError` (`:650`) — already used by `bolt/server/errors.go:288` | Transient | `51N36` "out of memory" (`:4297`) — pairing UNVERIFIED |
| Statement/transaction budget exceeded | `Neo.ClientError.General.TransactionOutOfMemoryError` (`:608`) — already used | Client (no retry) | UNVERIFIED |
| I/O read/write failure, checksum mismatch (corruption), decoder bounds failure | `Neo.DatabaseError.General.UnknownError` (`:626`) | Database | `50N42` "unexpected error" (`:3969`) |
| Store poisoned after fsync failure / fail-stop | `Neo.TransientError.General.DatabaseUnavailable` (`:655`) | Transient (driver retries; server stays unavailable until reopen) | UNVERIFIED |
| Disk full on spill/data extension (WAL ENOSPC stays fail-stop) | `Neo.TransientError.Request.ResourceExhaustion` | Transient | `51N66` |
| `ErrSnapshotTooOld` (revoked reader; exists today) | `Neo.TransientError.Transaction.Outdated` (pattern already used for conflicts) | Transient | UNVERIFIED |
Status: closed for Neo4j codes; GQLSTATUS pairings marked UNVERIFIED go to N10.

### 13.5 G6–G7 — `internal/sim` and `bench/perf` dependency maps
`internal/sim` (339 files): importers per package — `cypher` 60, `graph/lpg` 46, `graph/adjlist` 34, `graph/csr` 34, `search` 34, `store/wal` 22, `store/txn` 21, `store/snapshot` 16, `store/recovery` 14, `store/csrfile` 9, `store/checkpoint` 8, `graph/index` 8, `graph/mvcc` 5, `store/bulkimport` 3, `store/bulk` 3, `internal/snaprestore` 2. Families by file prefix: search 22, bolt 10, mvcc 6, surface/index 4 each, crossrelease/constraint/concurrent 3, wal/snapshot/checkpoint/bulkimport/codec/merge/ddl/schema/oracle/metrics/wire 2 each, others 1. The persistence simulator backs WAL, snapshot, csrfile, recovery, checkpoint and bulkimport with one in-memory `SimDisk` through per-package FS seams (`internal/sim/diskfs.go:21-65`, `store/wal/writer_vfs.go`).
Adaptation: (a) the data files must expose the same kind of FS seam (`ReadAt/WriteAt/Sync/Truncate/Size`) so `SimDisk` can back them, including torn page writes and loss of unsynced pages (N16 impl + N92 test); (b) snapshot/recovery/checkpoint/bulkimport families re-targeted to the new durability path; (c) lpg/adjlist/csr-coupled families re-targeted to the storage API; (d) search/bolt/cypher families mostly unchanged (they go through the engine); (e) crossrelease family gains old-format → migration cases.

`bench/perf/tasks` imports: analytics, paths, structure → `search` only (unchanged); tier2 → csr/csrfile/bulk/search (unchanged except export path); durability → adjlist/csr/lpg/checkpoint/recovery/snapshot/txn/wal (rewrite); execution → cypher/csr/lpg/query; frontend, wire → cypher/adjlist/lpg; graphcore → adjlist/csr/generation; indexes → adjlist/index/lpg; interchange → adjlist/io/lpg/bulkimport/txn; lpgmvcc → adjlist/lpg/mvcc (rewrite); portalbase → cypher/adjlist/csr/lpg/search/bulkimport/checkpoint/txn; quality → cypher/adjlist/csr/search; observability, observatory, selftest → no storage imports. Adaptation per task in N100.

### 13.6 G10 — storage of the generic weight type `W`
Today: `adjEntry.weights []W` (absent when `adjlist.Config.Weightless`), WAL through `txn.WeightCodec[W]` (`store/txn/weight_codec.go:25`, variable-length `Encode/Decode`), snapshot through `csr_weight_codec.go` (fixed widths validated by `validCSRWeightSize`, else codec bytes with offsets). The Cypher engine fixes `W = float64`; Cypher never exposes the weight.
R1 design: the weight lives in the relationship record (D6b). The file header records the weight encoding: `none` (weightless), `fixed(width)` for pointer-free fixed-size W (detected at create from the codec's first encode width + a declared `FixedWidth()` capability; width ≤ 16 B), or `codec` (length-prefixed bytes in the record, overflow pages beyond the inline budget). Reopening with a different W encoding is refused (typed error). Whether a fixed weight is also copied into adjacency entries (so cursor-based weighted search avoids a relationship-record read per edge) is decision D18, measured in N3.

### 13.7 G11 — statement-level traversal stability under cursors
Today: an operator's adjacency is frozen at its `Init` (CSR pair at that instant); for write transactions the per-source live path journals the Init-instant state of anything the statement later writes (`cypher/exec/live_adjacency.go:1-35`, `liveTopoLog`). Required property: a read cursor opened at instant *i* of a transaction never observes that transaction's writes made after *i* (Halloween protection), while observing its writes made before *i*.
Mechanism under R1 (PostgreSQL `CommandId` / Memgraph `command_id` pattern): every write of a transaction takes a monotonically increasing per-transaction write sequence **cid** stored in the record header next to the txid stamp (and in undo records); a cursor captures the transaction's current cid at `Init`. Visibility for own writes: visible iff `cid < captured`; otherwise follow the undo chain to the before-image (D1a always writes it). Deletions are stamps (delete txid, cid) until commit/purge, never physical removal, so a deleted-after-Init entry stays visible to the earlier cursor.
Proof sketch: (1) any own write after Init has cid ≥ captured → invisible, its before-image reachable through undoPtr → the cursor sees the Init-instant state, as the journal does; (2) any own write before Init has cid < captured → visible, as today; (3) other transactions' writes are governed by the snapshot exactly as before; (4) inline adjacency is versioned as a block (D8b) whose before-image is the whole block, so a per-source run is reconstructed atomically. The journal, `csr_pair_cache` and the Init-time CSR freeze are then unnecessary. Equivalence is proved by test N91 using the existing live-topology tests as oracle. The header layout gains 4 B (cid), sized in N3.

### 13.8 G14 — `graph/query` and `graph/io` port
Touchpoints (non-test): `graph/query/query.go` (AdjList ×4, Mapper ×4, NodeIndex, Mapper.Walk), `graph/query/index_seek.go` (AdjList, Mapper); writers `graph/io/csv/writer.go`, `dot/writer.go`, `graphml/writer.go`, `jsonl/writer.go` (Mapper.Walk + `AdjList.LoadEntry`), `graphml/writer_props.go`, `jsonl/writer.go` (NodeLabels/NodeProperties); readers `csv/reader.go`, `graphml/reader.go`, `jsonl/reader.go` (AddNode/AddEdge/SetNodeLabel/SetNodeProperty per element).
Port: writers iterate a node cursor and relationship cursors at one pinned snapshot (consistent export, streaming, errors propagated per D2b); readers batch elements into transactions of bounded size through `txn.Store` (one implicit transaction per element would be one WAL commit each) or, for empty stores, through the bulk builder; `graph/query` seeds from the token index and expands through relationship cursors. Need N76.

---
## 14. Decisions (taken 2026-12-11) and new decisions raised by wave B

| Id | Decision taken | Consequence in the catalogue |
|---|---|---|
| D1 | a — uncommitted newest version in place, stamped with the txid; steal allowed after the WAL covers the page | Undo pages, CLRs, loser undo at recovery (N31, N44, N64) |
| D2 | b — point reads `(T, error)`; iterators `iter.Seq*` + `Err()`; `graph.Graph` v2 | N49 |
| D3 | a — one engine; in-memory mode = paged engine over an anonymous/temporary file, no fsync | N51 |
| D4 | a — ARIES-lite: physiological redo, page-LSN guard, FPI, logical undo with CLRs | N27, N29, N64 |
| D5 | b — dense NodeIDs from an allocator with reuse past the horizon; key index separate | N33, N41; migration keeps old ids (§13.3) |
| D6 | b — relationship records addressed by id; adjacency entries carry (nbr, type, relID) | N40, N69 |
| D7 | b — one file per store kind | N25 |
| D8 | b — stamp + undo pointer per record; inline adjacency versioned as a block; dense-tree entries are records with their own stamps; header adds cid (§13.7) | N37–N39, N42 |
| D9 | a — candidate index entries + recheck at the reader's snapshot; removal by purge | N55 |
| D10 | a — one ordered B+tree kind serves hash and range; BSI served by range scans | N55, N57 |
| D11 | a — O(V) state of whole-graph algorithms charged to the budget; typed error | N84 |
| D12 | a — per-type threshold (measured), dense nodes as sub-trees of one multi-root B+tree | N3, N39 |
| D13 | a — full-page images in the WAL | N29 |
| D14 | a — typed error under the shared budget; **spilling deferred to a later phase, not this sprint** | N74 (no spill) |
| D15 | b — measure 4/8/16 KiB, default 8 KiB | N4 |
| D16 | a — build beside the current engine; switch when TCK + crash battery are green; then retire | ordering of N51/N83/N86/N87 |
| D17 | a — one budget; page cache fixed at open; remainder shared by query memory and RAM metadata | N23 |

**New decisions (need the user):**

**D18 — Weight copy in adjacency entries** (§13.6). a) Weight only in the relationship record (smaller adjacency; weighted cursor search reads one relationship record per edge). b) Fixed-width weights (≤ 8 B) also copied into adjacency entries (faster weighted search; larger entries; two copies updated together). c) Copy only when the store is created weighted and W is fixed-width ≤ 8 B, chosen by an option. **Recommendation: decide after N3 measures entry size and Dijkstra cost on cursors; default a) if the measured slowdown of weighted cursor search is below 20 %, else c).**

**D19 — Conflict granularity of sparse inline adjacency** (§13.1). Under D8b an edge A→B claims both node records, where today only A's adjacency is claimed. a) Accept node-level conflicts (simplest; more retries on concurrently-connected low-degree targets). b) Per-slot insert/delete stamps for inline adjacency only (D8a for adjacency; inserts never conflict; larger slots). c) Keep D8b but route edge insertion into a node whose inline block is claimed by another in-flight transaction to the dense tree (treat as dense); conflicts only for updates/deletes. **Recommendation: decide after N5; adopt a) if the measured conflict-rate increase on examples 27/37 workloads is ≤ 1 percentage point, else b).**

---
## 15. Needs catalogue (rewritten for D1–D17, implementation order)

Order rule (user): Phase 0 spikes, reviews and the format freeze → Phase 1 ALL implementation in one code pass guaranteeing compilation only → Phase 2 tests written/adapted → Phase 3 documentation. Within each phase, rows are in dependency order. Kind ∈ {spike, impl, test, doc}; reviews are spikes whose deliverable is a specialist's written verdict. "Was" = wave A id.

### Phase 0 — spikes, reviews, format freeze
| N | Title | Area | Surface | Method / required change | Exit criterion | Deps | Kind | Size | Was |
|---|---|---|---|---|---|---|---|---|---|
| N1 | Darwin and Linux platform measurements | Page cache | scratch harness under `/Volumes/DataAUX` | Measure: `RLIMIT_AS`/`RLIMIT_DATA` enforcement on anonymous `mmap` (Darwin); `F_NOCACHE` pread/pwrite cost and OS-cache bypass on APFS; `madvise(MADV_FREE/DONTNEED)` vs `mmap(MAP_FIXED)` RSS release and cost; `F_FULLFSYNC` latency per 8 KiB page batch; Linux `O_DIRECT` alignment | Table of numbers; defaults for NoCache/DirectIO and frame-release strategy chosen | — | spike | S | G8 |
| N2 | Undo storage and reclamation study | MVCC | clones `leanstore`, `postgres-REL_18_7` (heap/undo-less), InnoDB insight only | Read LeanStore version/graveyard code and paper; design undo page layout, history list, purge order, stamp rewrite (logged or hint), interaction with FPI | Written design adopted into N11 | — | spike | M | G9 |
| N3 | Record sizing, header layout, sparse/dense threshold, weight placement | Records | prototype encoders over statistics of Portal BASE, LDBC SF1, RMAT stores | Compute bytes/node and bytes/edge for candidate layouts (header with stamp+cid+undoPtr); microbench expand over inline vs dense at thresholds 32–512 per type; weighted Dijkstra with/without weight copy | Header layout, per-type threshold, D18 recommendation fixed | — | spike | M | G12, D8b, D12a |
| N4 | Page size | Page cache | prototype pread-based record reader, cold and warm cache | Compare 4/8/16 KiB on point reads, 1–3 hop expands, scans, B+tree seeks; FPI volume per checkpoint | Page size fixed (default 8 KiB unless measured worse) | N1 | spike | S | D15b |
| N5 | Adjacency conflict granularity | MVCC | instrument current engine on examples 27, 37 and `bench/contention` | Count transactions that would conflict if edge creation also claimed the target node | Conflict-rate delta; D19 decided | — | spike | S | D19 |
| N6 | Operator memory profile and TCK order dependence | Cypher | `cypher/exec` breakers, `internal/memtrack`; TCK runner | Profile per-operator retained bytes on fixtures; run the TCK with a build that shuffles adjacency run order to detect scenarios depending on adjacency order | Operator budget table; list of order-dependent scenarios (each fixed in N70 or proven order-free) | — | spike | M | G3 |
| N7 | Review — concurrency-architect | Page cache, MVCC | design of N12–N14, N19–N21, N43, N45, N63 | Page latch protocol (optimistic/shared/exclusive), latch ordering for multi-page writes, eviction/checkpoint/purge/prefetch goroutines and their bounds, hot-page contention at 1–1024 goroutines | Written verdict; required changes folded into N11 | — | spike | S | G13 |
| N8 | Review — graph-theory-expert | Records, search | N3 results; `search/` classes B/C | Adjacency encoding (ordering of entries, both directions, dense sub-trees) and out-of-core alternatives for whole-graph algorithms | Written verdict; adopted into N11 and N84 | N3 | spike | S | G13 |
| N9 | Review — go-elite-developer | Page cache | design of N12, N13, N15, N22 | `unsafe` arena access, pointer-free invariants, bounds-checked decoders, race-visible build | Written verdict; adopted into N11 | — | spike | S | G13 |
| N10 | Review — Bolt specialist | Bolt | §13.4 table | Confirm Neo4j codes and the GQLSTATUS pairings marked UNVERIFIED; confirm the Bolt version that carries GQL errors | Final mapping table | — | spike | S | G5 |
| N11 | Format freeze — storage-format-v1 design | File format | new `docs/storage-format-v1.md` (draft) | Byte-exact layouts: file headers, page header, node/relationship/property/overflow/undo/B+tree pages, WAL v5 records, weight encoding; constants from N1–N4; reviews N7–N9 | Draft approved; constants frozen | N1–N9 | spike | M | N17 (part) |

### Phase 1 — implementation (one pass; compiles; tests come in Phase 2)
| N | Title | Area | Surface | Required change | Deps | Kind | Size | Was |
|---|---|---|---|---|---|---|---|---|
| N12 | Page-cache arena | Page cache | new `store/pagecache` | Anonymous `mmap` pointer-free arena of exactly `PageCacheBytes`; frame index addressing; unmap on Close | N11 | impl | M | N1 |
| N13 | Frame latch protocol | Page cache | `store/pagecache` | 64-bit state/version word per frame in Go memory (atomics): optimistic read + validate, shared, exclusive, dirty, pin count | N12 | impl | L | N2 |
| N14 | Page table | Page cache | `store/pagecache` | Per-file 2-level lazily allocated arrays page → frame (atomics); size charged to budget | N12 | impl | M | N3 |
| N15 | Page header and codec | File format | new `store/pagefile` | Page LSN, CRC32C, type, version, owner; bounds-checked field accessors | N11 | impl | S | N13 |
| N16 | Filesystem seam for data files | File format | `store/pagefile` | `ReadAt/WriteAt/Sync/Truncate/Size` interface satisfied by `*os.File`, `internal/testfs`, and `internal/sim.SimDisk` (pattern of `store/wal/writer_vfs.go`) | N15 | impl | S | new (G6) |
| N17 | Page I/O layer | Page cache | `store/pagecache` | `pread/pwrite` through N16, file extension + fsync, NoCache/DirectIO per N1, CRC verify on read, typed corruption error | N13, N14, N16 | impl | M | N6 |
| N18 | Dirty page table | Page cache | `store/pagecache` | recLSN per dirty frame; min-recLSN | N13 | impl | S | N7 |
| N19 | Eviction | Page cache | `store/pagecache` | CLOCK + usage counter; background evictor with reserve; cooperative eviction; bounded laps → `ErrCacheExhausted` | N17, N18, N28 | impl | L | N4 |
| N20 | Scan ring buffers | Page cache | `store/pagecache` | Bulk-read, bulk-write, vacuum strategies | N19 | impl | M | N5 |
| N21 | Sequential prefetch | Page cache | `store/pagecache` | Bounded prefetcher goroutine for scans | N20 | impl | S | N9 |
| N22 | Race-visible frame build | Page cache | `store/pagecache` | Build tag allocating frames on the Go heap | N12 | impl | S | N10 |
| N23 | Shared memory budget | Memory | `internal/memtrack`, `internal/memlimit`, `store/pagecache` | One budget (D17a): page cache fixed at open; remainder for query memory, RAM metadata (page table, commit-status, caches); arena added to memlimit ceilings | N12 | impl | M | N8 |
| N24 | Page-cache metrics | Observability | `store/pagecache`, `internal/metrics` | Hits, faults, evictions, flushes, pinned, exhaustion, checksum failures; goroutine labels | N19 | impl | S | N11 |
| N25 | Data files and meta pages | File format | `store/pagefile` | One file per store kind (D7b): nodes, relationships, properties/overflow, dense/B+tree, undo; headers with store id, version, page size, roots, clean flag, high-water ids, weight encoding | N15, N17 | impl | M | N12 |
| N26 | Page allocator | File format | `store/pagefile` | WAL-logged free-page bitmap per file; growth policy | N25, N27 | impl | M | N14 |
| N27 | WAL payload v5 | WAL | `store/wal`, `store/txn` | Physiological redo records (file, page, op), commit record with commit ts, CLR, checkpoint record; framing, segments, group commit unchanged; frame version 5 | N11 | impl | L | N27 |
| N28 | WAL-before-data | WAL | `store/pagecache` | Flush calls `SyncGroup(pageLSN)` before `pwrite` | N17, N27 | impl | S | N28 |
| N29 | Full-page images | WAL | `store/wal`, `store/pagecache` | FPI on first modification after the redo point (D13a; PG `xloginsert.c:604-625`) | N27, N15 | impl | M | N16 |
| N30 | Commit-status table | MVCC | `graph/mvcc` | txid → in-flight/commit ts/aborted, one atomic publication; bounded by lazy stamp rewrite; replaces `*CommitInfo` | N11 | impl | L | N34 |
| N31 | Undo pages | MVCC | new `store/undo` | Before-image records (with txid, cid), chain pointers, history list per N2, WAL-logged | N25, N26, N27 | impl | L | N35 |
| N32 | Generic B+tree | Structures | new `store/btree` | Variable keys, latching per N7, WAL-logged SMOs, sibling links, range cursors, bulk load, multi-root sub-trees | N13, N26, N27 | impl | XL | N23 |
| N33 | Id allocators | Structures | `store/pagefile` | Dense node/relationship/property/overflow/undo ids (D5b); crash-safe high-water; bounded free-id cache; reuse gated by purge horizon | N26, N45 | impl | M | N15 |
| N34 | Persistent tokens | Structures | `store/record`, `lpg` registries | Labels, relationship types, property keys persisted; RAM COW tables kept | N27 | impl | S | N25 |
| N35 | Schema store | Structures | `store/record` | Constraint and index definitions in pages | N32 | impl | S | N26 |
| N36 | Property store | Structures | new `store/record` | Encoding of every `lpg.PropertyKind` + overflow pages; replaces `propBag`/`edgePropCols` as storage | N15, N25 | impl | L | N22 |
| N37 | Node record | Structures | `store/record` | Fixed size per N3; labels inline + overflow; inline properties; header {stamp, cid, undoPtr}; existence; dense flags | N30, N31, N36 | impl | L | N18 |
| N38 | Sparse inline adjacency | Structures | `store/record` | Both directions grouped by type; entries (nbr, type, relID[, weight per D18]); block versioned by the node header (D8b; D19 may add per-slot stamps) | N37 | impl | L | N19 |
| N39 | Dense adjacency | Structures | `store/record` | Multi-root B+tree sub-trees keyed (type, dir, nbr, relID); entries with own stamps; concurrent sparse→dense transition | N32, N38 | impl | L | N20 |
| N40 | Relationship records and weights | Structures | `store/record` | Record (src, dst, type, properties, weight per §13.6, header); ids = old handles after migration | N33, N36 | impl | L | N21, G10 |
| N41 | User-key store | Structures | `store/record`, replaces `graph.Mapper` for stored graphs | key → NodeID B+tree via `txn.Codec[N]`; NodeID → key; unborn semantics | N32, N33 | impl | L | N24 |
| N42 | Visibility | MVCC | `store/record`, `graph/mvcc` | Resolve every record kind at (snapshot, txid, cid) through header + undo chain; own writes by cid (§13.7); both directions | N30, N31, N37–N40 | impl | L | N36, G11 |
| N43 | Conflict detection and claim/wait | MVCC | `graph/mvcc`, `graph/lpg/txwait.go` successor | FUW on header under exclusive latch; doom; FIFO wait on txid unchanged; latch order for two-record edge writes (§13.1) | N42 | impl | M | N37, G1 |
| N44 | Abort via undo | MVCC | `store/undo` | Restore before-images with CLRs; status aborted; never-born ids released | N31, N27 | impl | M | N39 |
| N45 | Purge | MVCC | `store/undo`, vacuum successor | Reclaim undo past horizon; trigger id reuse and index-entry removal; bounded goroutine | N31, N47 | impl | L | N38 |
| N46 | Retention budget | MVCC | `mvcc_retention.go` successor | Exact undo bytes; revocable readers; `ErrSnapshotTooOld` | N45 | impl | S | N40 |
| N47 | Horizon and clock | MVCC | `graph/mvcc` | Horizon unchanged; clock floor from recovery; max commit ts in checkpoint record | N30 | impl | S | N41 |
| N48 | Storage cursor API | Storage API | new `store/kernel` | Node, relationship-traversal (dir/type), property, label-scan, index-seek, count cursors at (snapshot, cid); pooled | N37–N42 | impl | XL | N43 |
| N49 | Fallible read API | Public API | `graph/graph.go`, `graph/lpg`, `ReadView` | D2b: `(T, error)` point reads; `iter.Seq*` + `Err()`; `graph.Graph` v2 | N48 | impl | L | N45 |
| N50 | Context and typed errors | Public API | blocking public APIs | `ctx` on blocking calls; `ErrCacheExhausted`, `ErrMemoryBudget`, I/O/corruption, disk-full, unavailable | N19, N49 | impl | M | N47 |
| N51 | `lpg.Graph` over the storage API, in-memory mode | Storage API | `graph/lpg` | Re-implement writes, AsOf reads, sessions, `WriteTx`, `ReadView`, `ApplyVersioned/ApplyAtomically/ApplyDurable`; in-memory mode over an anonymous/temp file (D3a); built beside the current engine (D16a) | N48, N43 | impl | XL | N44, N48 |
| N52 | Schema validator hook | Storage API | `graph/lpg/schema`, `lpg/validator.go` | Invoke on the new write path | N51 | impl | S | N50 |
| N53 | Space reclamation and id-reuse safety | Storage API | `store/record`; NodeID-keyed caches in `cypher` (plan memo, verdict memo) | Free deleted records; epoch guard against ABA | N45, N33 | impl | M | N51 |
| N54 | Token index | Indexes | replaces `graph/index/label` and edge label index | B+tree `(tokenID, idRange) → 64-bit bitset` for labels and relationship types | N32 | impl | M | N52 |
| N55 | Property indexes | Indexes | replaces `graph/index/btree`, `graph/index/hash` | Ordered B+tree `(encoded value, id)` serving hash and range kinds (D10a); candidate entries + snapshot recheck (D9a) | N32, N42 | impl | L | N53 |
| N56 | Relationship indexes | Indexes | replaces `graph/index/relprop` | Property and LOOKUP | N54, N55 | impl | M | N54 |
| N57 | BSI on the ordered index | Indexes | `graph/index/bsi`, `cypher/bsi_index.go` | BSI kind kept in DDL and wire format; served by range scans + aggregation (D10a) | N55 | impl | S | N55 |
| N58 | Constraints | Indexes | `cypher/exec/constraints.go`, `label_constraints.go`, `constraint_property_type.go` | UNIQUE in the B+tree leaf under latch, test-and-reserve kept; NOT NULL, property type on the new write path | N55 | impl | M | N56 |
| N59 | Durable count store | Indexes | replaces `graph/index/count` | B+tree counters, WAL-logged, redo-recovered | N32, N27 | impl | M | N57 |
| N60 | Statistics | Indexes | `graph/index/stats`, `cypher/stats_build.go` | Persist sketches; refresh by page sampling | N54 | impl | S | N58 |
| N61 | Index maintenance and builds | Indexes | `graph/index/manager.go`, `cypher/index_*`, `cypher/exec/create_index.go` | WAL-logged maintenance at commit; remove hydration and open-time backfill; CREATE INDEX = ring-buffer scan + bulk load | N55, N62 | impl | L | N59 |
| N62 | Commit path re-host | Durability | `store/txn` | Apply through the storage API; log records; contiguous run + group commit; commit ts allocated before fsync; publish via N30 | N27, N30, N51 | impl | L | N29 |
| N63 | Fuzzy checkpoint | Durability | `store/checkpoint` (rewrite) | Dirty-page flush with rate limit; checkpoint record; `MarkCheckpoint(redoLSN)`; `ReclaimSegments`; no commit lock | N18, N27, N28 | impl | M | N30 |
| N64 | Recovery | Durability | `store/recovery` (rewrite) | Analysis, redo (page-LSN, FPI), undo losers with CLRs; clock and id restore; commit-status rebuild; checksum fail-stop | N27, N29, N30, N44 | impl | L | N31 |
| N65 | Open/Close and goroutine lifecycle | Durability | `store/open.go`, `store/db.go` | O(WAL tail) open; unclean/read-only path; quiesce; Close order: stop prefetch/purge/evictor/checkpointer → final checkpoint → flush → WAL close; format gate for old stores | N63, N64 | impl | M | N32, N79 |
| N66 | Options | Configuration | `store.Options`, `lpg` constructors | PageCacheBytes, MemoryBudgetBytes, PageSize, NoCache/DirectIO, checkpoint triggers, EvictionReserve, UndoRetentionBytes; retire `adjlist.Config` | N23 | impl | S | N76 |
| N67 | Cypher write surface | Cypher | `cypher/api.go` mutator adapters (§13.2), `exec/create_*`, `set*`, `remove`, `delete`, `detach_delete`, `merge*`, `cypher/undo*.go`, `constraint_journal.go` | Storage-API writes; rollback via MVCC abort; relationship ids (D6b) | N51 | impl | L | N66 |
| N68 | Cypher node enumeration, label resolution, scans | Cypher | §13.2 group 2; `exec/scan_all.go`, `parallel_scan_*`, `scan_label.go`, `label_count_scan.go`, `all_nodes_count_scan.go` | Page-sequential node scan with ring buffer; morsels = page ranges; token-index ranges replace roaring bitmaps; counts from N59 | N54, N59, N20 | impl | M | N63 |
| N69 | Cypher entity materialisation | Cypher | §13.2 groups 3–4 | Node/relationship values from records; path hop decoding by relationship id | N48, N40 | impl | L | new (G2) |
| N70 | Cursor-based expand family | Cypher | `exec/expand.go`, `optional_expand.go`, `expand_intersect.go`, `revtofwd.go`, `reltype_admit.go`; retire `csrPairFromGraph*`, `csr_pair_cache.go`, `live_adjacency.go`, live-topology journal | Both directions over inline/dense adjacency; statement stability via cid (§13.7); fix order-dependent scenarios from N6 | N48, N42 | impl | L | N61 |
| N71 | Var-length and shortest path | Cypher | `exec/varlen_*.go`, `shortest_path*.go`, `pattern_eval_varlen.go` | Cursor-based; frontier state charged to the budget; typed error | N70, N23 | impl | L | N62 |
| N72 | Index seeks | Cypher | `exec/scan_index_*.go`, `rel_index_scan.go`, `join_index_nested_loop.go`, `merge_search.go`, seek/intersect plans | B+tree cursors; drop `DescribesSnapshot` fallback (D9a) | N55, N56 | impl | M | N64 |
| N73 | Remaining Cypher storage access | Cypher | `storedOutNeighbours`, `storedInNeighbours`, `inArcSourcesInTx`; files listed in §13.2 (pattern_eval, verdict memo, labelled_hop_count, degree_rewrite, count_maintenance, lazy_node_list, entity_cell, constraint_check, rel_index, reltype_*, index_binding, seek plans) | Port to cursors/count store | N48, N59 | impl | L | N60 |
| N74 | Pipeline breakers under the shared budget | Cypher | `exec/byte_budget.go`, breakers | Bind operator accounts to the shared budget (D17a); typed error only, no spill (D14a) | N23 | impl | S | N65 |
| N75 | Engine plumbing, planner inputs, construction | Cypher | §13.2 group 7; `cypher/estimate.go`, `count_estimate.go`; `EngineOptions` | Store-backed engine opened from the data file; schema from N35; estimates from N59/N60; id-reuse-safe plan cache keys | N65, N35, N59, N60, N53 | impl | M | N67, N68 |
| N76 | `graph/io` and `graph/query` port | Interchange | §13.8 files | Writers: cursors at one snapshot, streaming, errors; readers: bounded batched transactions or bulk builder; query: token index + cursors | N48, N49 | impl | M | N49, G14 |
| N77 | Budgeted CSR projection | Search | `graph/csr` | `BuildFromStore(ctx, snap, filter, budget)`; budgeted reverse/symmetric | N48, N23 | impl | M | N69 |
| N78 | Cursor adjacency source, class-A algorithms | Search | `search` BFS, DFS, BFSDirectionOpt, BiBFS, Dijkstra, BiDijkstra, AStar, BellmanFord, Yen, Eppstein, KShortestLoopless, SSSP; `centrality/ppr_push.go` | Adjacency-source interface + store implementation; state charged to budget | N48, N23 | impl | L | N70 |
| N79 | Paged bulk builder | Bulk | replaces `store/bulkimport`, `cmd/gograph-import` | Sequential node append; on-disk key map; external sort of relationships; per-node application in budget-sized rounds; bulk-loaded indexes and counts; final fsync; built marker; accepts preserved ids | N37–N41, N54–N59 | impl | L | N74 |
| N80 | Streaming snapshot readers | Migration | `store/snapshot` (`labels.go`, `reader.go` CSR, `mapper.go`, `nodeids.go`, `tombstones.go`) | Record-at-a-time readers with CRC for every component (properties/edgehandles already streamed) | — | impl | M | new (G4) |
| N81 | WAL v3/v4 compatibility decoder | Migration | new in migration tool; reuses `store/txn` op decoding | Decode old op records after redo position R into storage-API transactions | N62 | impl | M | new (G4) |
| N82 | Migration tool | Migration | new `cmd/gograph-migrate` | Pipeline §13.3: gate, stream, external sort, bulk build with preserved ids, WAL tail replay, publish by rename | N79, N80, N81 | impl | L | N75, G4 |
| N83 | Retire snapshot runtime path | Migration | `store/snapshot` writers, `store/checkpoint` capture, `internal/lpgrestore`, `internal/snaprestore`, `internal/lpgbuild` | Remove from runtime after switch-over (D16a); readers stay for N82 | N82, N65 | impl | M | N33 |
| N84 | Class B/C algorithms via projection | Search | remaining `search/*` | Typed budget errors (D11a); out-of-core options from N8 recorded, not implemented | N77 | impl | S | N71 |
| N85 | Streaming csrfile export | Search | `store/csrfile`, `store/bulk` | Export from a store snapshot without an in-RAM CSR | N48 | impl | M | N72 |
| N86 | Retire `adjlist` as storage | Structures | `graph/adjlist`, `graph/generation` | Remove storage role; keep only what projections need | N51, N70 | impl | M | N73 |
| N87 | Remove internals exposure | Public API | `lpg.AdjList/NodeIndex/EdgeIndex/Mapper`, `adjlist.LoadEntry*`, bitmap/tombstone returns | Delete or move to `internal/` | N67–N76, N86 | impl | M | N46 |
| N88 | Bolt error mapping | Bolt | `bolt/server/errors.go`, `entity_struct.go` | Codes per §13.4 / N10; conversion off lpg internals | N50, N10 | impl | S | N78 |
| N89 | Storage metrics | Observability | `internal/metrics`, `metrics` | Checkpoint duration/redo distance, FPI bytes, undo bytes, purge lag, budget per consumer | N24 | impl | S | N77 |

### Phase 2 — tests (written or adapted after the implementation pass)
| N | Title | Area | Surface | Deps | Kind | Size | Was |
|---|---|---|---|---|---|---|---|
| N90 | Page-cache unit, concurrency and backpressure tests; `-race` runs with heap frames | Page cache | `store/pagecache` | N12–N24 | test | L | N80 |
| N91 | MVCC tests: visibility, cid equivalence against the live-topology oracle (§13.7), FUW, wait hand-off, abort, purge, retention; `internal/isolationtest`, `internal/invariants` re-target | MVCC | `graph/mvcc`, `store/undo`, `store/record` | N30–N47 | test | L | N83, G11 |
| N92 | `SimDisk` data-file adapter (torn pages, unsynced loss) and `internal/sim` adaptation per §13.5 families | Tooling | `internal/sim` | N16, N65 | test | XL | N89, G6 |
| N93 | B+tree property (rapid), concurrency and crash tests | Structures | `store/btree` | N32 | test | L | N81 |
| N94 | Record and property codec tests; fuzzing of page decoders | Structures | `store/record`, `store/pagefile` | N25–N41 | test | M | N82 |
| N95 | WAL v5, FPI, WAL-before-data tests; torn-page injection in `internal/testfs` | WAL | `store/wal`, `internal/testfs` | N27–N29 | test | M | N84 |
| N96 | Crash-injection battery rewrite (flush, checkpoint, FPI, undo, purge, bulk build, migration) | Durability | `internal/crashinject`, `cmd/crashinject-helper` | N63, N64, N79, N82 | test | L | N85 |
| N97 | Recovery tests | Durability | `store/recovery` | N64 | test | L | N86 |
| N98 | `graph/lpg` suite triage | Storage API | `graph/lpg` | N51 | test | XL | N87 |
| N99 | `cypher` suite triage; TCK 3 897 green | Cypher | `cypher` | N67–N75 | test | L | N88 |
| N100 | `bench/perf` adaptation per §13.5 (durability, lpgmvcc, portalbase, execution, frontend, wire, graphcore, indexes, interchange, quality) and new page-cache/I-O benches at 1/8/64/256/1024 goroutines | Tooling | `bench/*` | N51, N67 | test | M | N93, G7 |
| N101 | Cursor-vs-CSR parity tests for class-A algorithms | Search | `search` | N78 | test | M | N90 |
| N102 | Larger-than-RAM acceptance suite (§11) incl. RSS sampling, Linux cgroup job, real-disk exception | Acceptance | new test package, `docs/test-layers.md` | N12–N89 | test | L | N91 |
| N103 | Migration round-trip tests (old store → new store equality, crash at every step) | Migration | `cmd/gograph-migrate` | N82 | test | M | new (G4) |
| N104 | Examples adaptation (37) + new larger-than-RAM example | Tooling | `examples/*` | N51, N67 | test | L | N92 |
| N105 | goleak for new goroutines; metrics tests | Observability | new packages | N65, N89 | test | S | N94 |
| N106 | Bolt error mapping tests | Bolt | `bolt/server` | N88 | test | S | new (G5) |
| N107 | `graph/io` and `graph/query` test adaptation | Interchange | `graph/io/*`, `graph/query` | N76 | test | S | new (G14) |

### Phase 3 — documentation
| N | Title | Surface | Deps | Kind | Size | Was |
|---|---|---|---|---|---|---|
| N108 | Storage format v1 final | `docs/storage-format-v1.md` | N11, Phase 1 | doc | M | N17 |
| N109 | Isolation proof rewrite (commit-status table, undo, cid) | `docs/isolation-design.md` | N42–N47 | doc | M | N42 |
| N110 | ADR set for D1–D19 | new `docs/decisions/` | §14 | doc | M | N95 |
| N111 | Rewrite persistence, MVCC, index, count, statistics, bulk, tier2, csrfile role, test-layers, metrics, acid-audit docs; README, `doc.go`, CLAUDE.md architecture and algorithm conventions; retire obsolete designs | docs, README, CLAUDE.md | all | doc | L | N96 |
| N112 | Migration and operations guide | docs | N82, N66 | doc | S | N97 |

**Counts.** Kind: spike 11 (6 measurements/studies, 4 reviews, 1 format freeze) · impl 78 · test 18 · doc 5 · **total 112**.
Implementation by area: page cache, memory and its metrics (N12–N14, N17–N24) 11 · file format and WAL (N15, N16, N25–N29) 7 · MVCC (N30, N31, N42–N47) 8 · structures (N32–N41, N86) 11 · storage and public API (N48–N53, N87) 7 · indexes (N54–N61) 8 · durability and configuration (N62–N66) 5 · Cypher (N67–N75) 9 · interchange and search (N76–N78, N84, N85) 5 · bulk and migration (N79–N83) 5 · Bolt and metrics (N88, N89) 2 = 78.

Every wave A need maps to a "Was" entry; wave A N65 (spilling) is reduced to N74 under D14a and wave A N48 (in-memory mode) is merged into N51 under D3a.

---
## 16. Wave B closure

| Gap | Status | Where |
|---|---|---|
| G1 write-path claim/wait protocol | **Closed** by reading; mapping to D1a stamps in §13.1; raised D19 | §13.1 → N43, N5, D19 |
| G2 `cypher/api.go` touchpoints | **Closed**: 112 of 660 functions, 7 surface groups, plus file list | §13.2 → N67–N75 |
| G3 per-operator memory profile, TCK order dependence | **Converted** to spike | N6 |
| G4 migration larger than RAM | **Closed** (design) | §13.3 → N80–N83, N103 |
| G5 Bolt/GQLSTATUS codes | **Closed** for Neo4j status codes; GQLSTATUS pairings partly UNVERIFIED → review | §13.4 → N88, N10, N106 |
| G6 `internal/sim` map | **Closed** | §13.5 → N16, N92 |
| G7 `bench/perf` map | **Closed** | §13.5 → N100 |
| G8 Darwin mmap/rlimit/F_NOCACHE | **Converted** to spike | N1 |
| G9 LeanStore reclamation | **Converted** to spike | N2 |
| G10 weight type W | **Closed** (design); raised D18 | §13.6 → N40, N3, D18 |
| G11 statement-level traversal stability | **Closed**: cid mechanism specified and proof sketch; equivalence test | §13.7 → N42, N70, N91 |
| G12 bytes per node/edge | **Converted** to spike (with D8b, D12a) | N3 |
| G13 specialist reviews | **Converted** to review needs | N7 (concurrency-architect), N8 (graph-theory-expert), N9 (go-elite-developer), N10 (Bolt specialist) |
| G14 `graph/query`, `graph/io` | **Closed** | §13.8 → N76, N107 |
| D8b / D12a / D15b measurements | **Converted** to spikes | N3, N4 |

Remaining open points, stated plainly:
- Record order inside `properties.bin` and `edgehandles.bin` was not verified; the migration design (§13.3) sorts externally and does not depend on it.
- GQLSTATUS pairings for the memory-pool, transaction-memory, unavailable and snapshot-too-old cases, and the Bolt version that first carries GQL errors, are UNVERIFIED (N10).
- Whether the lazy txid → commit-ts stamp rewrite must be WAL-logged (hint vs logged change, interaction with FPI and page checksums) is not settled (N2).
- The latch order proposed for two-record edge writes (lower page id first) has not been reviewed (N7).
- `cypher/exec` storage touchpoints are assigned to needs by file, not inventoried per function (only `cypher/api.go` was inventoried per function).
- Two new user decisions are open: D18 (weight copy in adjacency) and D19 (conflict granularity of inline adjacency), each gated by a spike (N3, N5).

---

## 17. Out-of-scope observations (reported, not acted on)
- `cypher/api.go:89-95` package doc says readers can observe an open transaction's uncommitted writes ("read-uncommitted for readers"); `docs/isolation-design.md` states versioning makes them unobservable. One of the two is stale.
- CLAUDE.md "Algorithm conventions" says algorithms accept `graph.Graph`; every `search/` entry point takes `*csr.CSR[W]`.
- CLAUDE.md mandate says transactions "behave as if serialised"; the implemented and documented level is snapshot isolation with write skew permitted (`docs/isolation-anomalies.md:59,76`). R1 preserves the protocol; the wording gap remains.
- `README.md:4` claims scaling to graphs that exceed RAM; today only the adjacency-only Tier 2 path does.

## 18. Decisions taken (recorded by the coordinator, 2026-12-11)

* **D1–D17:** the user accepted every recommended option (D1a, D2b, D3a, D4a, D5b, D6b, D7b, D8b, D9a, D10a, D11a, D12a, D13a, D14a, D15b, D16a, D17a). Spilling (D14) is deferred to a later phase; this sprint raises a typed error.
* **D18:** the edge weight stays only in the relationship record if spike N3 shows weighted cursor search slows by less than 20%; otherwise it is copied into adjacency entries as an option.
* **D19:** two-record conflict granularity is accepted if spike N5 shows at most 1 percentage point more conflicts; otherwise inline adjacency gets per-slot version stamps.
* **D20 — retirement phase:** the order is spikes → implementation (compile-only) → tests → retirement → docs. Deleting old code and retiring the old in-memory engine wait for the TCK, crash battery, examples and benchmarks gates.
* **D21 — oversized index keys:** a fixed-size prefix plus a hash of the full value, rechecked against the record.
* **D22 — tokens:** stored in an on-disk B+tree; token creation is never undone.
* **D23 — user-key index entries:** carry version stamps.
* **D24 — counts:** each counter keeps its last-change timestamp, so counts are exact at a snapshot or the exact path is used.
* **D25 — schema changes:** commit or roll back with their DDL transaction through undo records.
* **D26 — migration code:** lives in the new package `internal/migrate`.
* **D27 — checkpoint rate:** new option `CheckpointRateBytesPerSec`.
* **D28 — larger-than-RAM acceptance test:** lives in `internal/largerthanram`.
* **D29 — open-time threshold:** opening a store reads fewer than 1% of its pages.
* **D30 — `lpg.New`:** kept, building the in-memory paged engine, with a storage-neutral `lpg.Config` replacing `adjlist.Config`.

Each decision is also recorded, with the options rejected, as a `DECISION` comment on rmp sprint 382. The tasks derived from §15 are listed in `phase3-task-map.md`.
