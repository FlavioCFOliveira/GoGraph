# Sprint 382 — Phase 1: How Neo4j handles data volumes larger than RAM

Research only. Neo4j is GPLv3: everything below is **insight to re-implement**, never code to copy.

## 0. Sources and method

| Source | Version / location |
|---|---|
| Neo4j source, record engine + page cache + GBPTree + kernel | tag `5.26.35` (commit `d2f9c0e18a03a288258ace4297b4b983dddc24b2`), clone `/Volumes/DataAUX/research/sprint-382/clones/neo4j-5.26.35` |
| Neo4j source, **block storage engine** (open-sourced in community by this tag) | tag `2026.11.0` (commit `60ecacb5367523cd13217e86342047e25c557632`), clone `/Volumes/DataAUX/research/sprint-382/clones/neo4j-2026.11.0`, module `community/block-storage-engine` (GPLv3 header confirmed in `Stores.java`) |
| Operations Manual — store formats | https://neo4j.com/docs/operations-manual/current/database-internals/store-formats/ |
| Operations Manual — memory configuration | https://neo4j.com/docs/operations-manual/current/performance/memory-configuration/ |
| Neo4j 2.3.0 release notes (object cache removal) | https://neo4j.com/release-notes/database/neo4j-2-3-0/ (via search summary) |
| Page cache warmup | Operations Manual "Disks, RAM and other tips" (via search summary); warmer implementation is Enterprise-only, not in the public repository |

Paths below are relative to `community/` of the stated tag. "5.26" = tag 5.26.35; "2026.11" = tag 2026.11.0. Claims that rest only on documentation are marked **[doc]**; claims I could not verify in source or docs are marked **UNVERIFIED**.

---

## 1. Core strategy in one paragraph

Neo4j does **not** hold the graph in memory. Every store (nodes, relationships, properties, tokens, schema, id free-lists, counts, native indexes) is a file of fixed 8 KiB pages accessed **only** through one shared, bounded, off-heap page cache (Muninn). Records are addressed by `id → (page = id / recordsPerPage, offset = (id % recordsPerPage) × recordSize)`, so lookup needs no in-memory index. Writes go WAL-first (group-committed, fsynced tx log), then are applied to pages in the cache; dirty pages are written back lazily by eviction or by checkpoints, and a checkpoint only flushes and records a log position. Reads walk pointers record-by-record through cursors that pin pages optimistically. When the working set exceeds the cache, the clock sweep evicts and the cost is page faults (I/O), not failure. Since 2.3 the page cache is the **only** data cache (the object cache was removed).

---

## 2. Page cache (Muninn)

### 2.1 Structure
- Page size: `PageCache.PAGE_SIZE = 8192` — `io/.../pagecache/PageCache.java:49` (5.26), `:51` (2026.11). One global size for all files; each `PagedFile` may use a smaller *file page size* (`MuninnPagedFile`).
- Page memory and metadata are **off-heap**, allocated once at start-up. Per-page metadata is 32 bytes — `PageList.META_DATA_BYTES_PER_PAGE = 32` (`io/.../muninn/PageList.java:54`, 5.26; class renamed `PageMetadata` in 2026.11):
  - 8 B sequence lock word, 8 B pointer to page memory, 8 B last-modified tx id, 8 B binding = 40-bit file page id | 21-bit swapper (file) id | **3-bit usage counter**.
- File-page → cache-page translation is per file: `MuninnPagedFile.translationTable` is `int[][]`, chunks of 2^12 entries (`TRANSLATION_TABLE_CHUNK_SIZE_POWER = 12`, `MuninnPagedFile.java:73-76`). Entries are cache page ids or `UNMAPPED_TTE = -1`; reads/writes are volatile; the outer array only grows (copy-on-resize under a resize lock). Comment at `MuninnPagedFile.java:194-209`.
- Concurrent faults on the same page are de-duplicated by `LatchMap` ("only one thread actually does the faulting", `LatchMap.java:29-34`), with double-checked lookup after taking the latch.
- Memory overhead: `MEMORY_USE_PER_PAGE = PAGE_SIZE + META_DATA_BYTES_PER_PAGE` (`MuninnPageCache.java:127`) → 0.39 % metadata. The translation tables are on-heap (`int` per file page of every mapped file); the default-size heuristic caps page cache at 70× heap partly for this reason (`kernel/.../pagecache/ConfiguringPageCacheFactory.java:150-178`).

### 2.2 Eviction: CLOCK with a 3-bit usage counter
- `PageList.MAX_USAGE_COUNT = 4` (`PageList.java:58`); `incrementUsage` on access skips the write when already saturated ("avoid cache sloshing", `PageList.java:294-300`); `decrementUsage` returns true when the counter reaches 0 → eviction candidate.
- **Background evictor**: a dedicated job (`EvictionTask`, scheduled at `MuninnPageCache.java:720-722`) runs `continuouslySweepPages()` (`:1046`), parks until free pages fall below `keepFree`, then sweeps the clock arm (`evictPages`, `:1100-1131`) and pushes freed pages to a lock-free free list (CAS on `freelist` head, `addFreePageToFreelist`, `:1158-1171`).
- `keepFree` = a percentage of pages, ≤ 50 %, lower bound 30 pages, capped at 100 000 (`calculatePagesToKeepFree`, `:539-546`).
- **Cooperative eviction**: a faulting thread that finds the free list empty unparks the evictor and runs its own clock sweep from a random arm position (`grabFreeAndExclusivelyLockedPage` → `cooperativelyEvict`, `:904-997`). After `cooperativeEvictionLiveLockThreshold = 100` full laps without success it throws `CacheLiveLockException` (`:134-137, 999-1003`) — i.e. "every page is pinned/locked" is surfaced as a typed error, not a hang.
- Initial fill: the free list starts as an `AtomicInteger` counter handing out never-used pages sequentially (`:935-944`).
- Eviction of a dirty page: `PageList.tryEvict` → exclusive lock → if modified, `swapper.write(...)` then clear binding (`PageList.java:441-501`). An I/O error during eviction is stored in `evictorException` and re-thrown to faulting threads (`assertHealthy`, `:864-866`).

### 2.3 Latching protocol (per-page lock word)
`OffHeapPageLock` (`io/.../muninn/OffHeapPageLock.java`) packs into one 64-bit word: flush bit, exclusive bit, modified bit, 17-bit concurrent-writer count, 44-bit sequence:
- **Optimistic read** (`tryOptimisticReadLock` returns `state & SEQ_MASK`; `validateReadLock` compares against `CHK_MASK`). Readers take **no pin count and no shared lock**. Any write/exclusive unlock bumps the sequence and invalidates the read.
- **Write lock**: try-only, CAS increments writer count and sets MODIFIED; multiple concurrent writers on one page are allowed ("assuming that writes are always non-conflicting") — the record layer guarantees disjointness via entity locks.
- **Exclusive lock**: try-only; used for page faults and eviction.
- **Flush lock**: try-only, single holder; does **not** invalidate readers or block writers; MODIFIED is cleared on release only if no writer overlapped the flush.
- Read cursor (`MuninnReadPageCursor.java`): `next()` pins (records stamp), caller reads, then `shouldRetry()` validates every linked cursor's stamp; if invalid, re-pins (page may have been evicted and re-bound: `isBoundTo` check) and the caller re-reads. The record read loop is `do { read } while (cursor.shouldRetry())` — `record-storage-engine/.../store/CommonAbstractStore.java:789-799`.
- Why this is safe: page memory is never freed while the cache is open, so a reader racing with eviction reads stale-but-mapped memory and discards it on validation; cursors bounds-check offsets and raise a cursor exception rather than reading out of the page.

### 2.4 Flushing and dirty tracking
- Dirty = MODIFIED bit in the lock word. `flushAndForce` walks the translation table chunk by chunk, takes flush locks on modified pages, **coalesces adjacent pages into vectored writes** (`MERGE_PAGES_ON_FLUSH`, optional temporary buffer `server.memory.pagecache.flush.buffer.enabled`, default false, 128 pages) and then forces the file (`MuninnPagedFile.java:503-660`). Flush is concurrent with readers and writers.
- IO throttling: `IOController.maybeLimitIO` after each vectored write (checkpoint I/O limit).

### 2.5 Pre-fetch and warmup
- **Scan prefetch** (community): `PreFetcher` (`io/.../muninn/PreFetcher.java`) is a background job that "weakly" observes a sequential scan cursor and touches pages ahead of it, adapting distance and pause to scanner speed and detecting direction. Setting `server.memory.pagecache.scan.prefetchers`, default 4 (`configuration/.../GraphDatabaseSettings.java:621`).
- **Active warmup** (Enterprise only, code not public): periodic profiles of which pages are resident (`db.memory.pagecache.warmup.profile.interval`, default 1m; `db.memory.pagecache.warmup.enable`, default true), replayed at start-up; or `db.memory.pagecache.warmup.preload` to prefetch whole files (`GraphDatabaseSettings.java:650-675`). **[doc]** Profiles are useful mainly when the store is smaller than the cache; 2026.03 added `db.memory.pagecache.warmup.order` for block format. Profile file location: **UNVERIFIED** for current versions.

### 2.6 Direct I/O vs OS cache
- Default is **buffered I/O** through the OS page cache (double caching accepted). `server.memory.pagecache.directio` (default false) is "supported only on Linux and only for a subset of record formats that use platform aligned page size" (`GraphDatabaseSettings.java:676-678`; enforced in `io/.../impl/SingleFilePageSwapper.java:140-142`). Docs advise leaving 1 GB+ for the OS and disabling swap **[doc]**.

---

## 3. Store formats on disk

### 3.1 Record format (`standard` / `aligned`; `standard` deprecated since 5.23 **[doc]**)
Fixed-size records, id = slot number (`record-storage-engine/.../store/format/standard/`):

| Store | Record size | Content (from field comments) |
|---|---|---|
| Node | 15 B (`NodeRecordFormat.java:31-32`) | in_use, next_rel_id, next_prop_id, 5-byte inline labels, extra |
| Relationship | 34 B (`RelationshipRecordFormat.java:31-35`) | first_node, second_node, type, **first_prev/first_next/second_prev/second_next** rel ids, next_prop, first-in-chain flags |
| Relationship group | 25 B (`RelationshipGroupRecordFormat.java:38`) | type, next group, firstOut, firstIn, firstLoop, external-degree flags |
| Property | 41 B = header + 4×8 B blocks (`PropertyRecordFormat.java:34-39`) | linked list of property records; long values in dynamic string/array stores (120 B blocks) |

- **Id → offset**: `RecordPageLocationCalculator.pageIdForRecord = id / recordsPerPage`, `offsetForId = (id % recordsPerPage) × recordSize`; `recordsPerPage = (filePageSize − reserved) / recordSize` (`CommonAbstractStore.java:320-325, 374-390`). `standard` truncates the file page to a multiple of the record size; `aligned` (`format/aligned/PageAligned*.java`) uses the full 8 KiB page so records never straddle pages (`BaseRecordFormat.getFilePageSize`, `:108-110`) — prerequisite for direct I/O.
- Id widths: nodes/relationships 35 bits, properties 36 (`StandardFormatSettings.java:28-39`).
- **Relationship chains**: each node points to its first relationship; each relationship sits in **two doubly-linked lists** (one per endpoint). Expansion = pointer-chase record by record, each hop potentially a different page.
- **Dense nodes**: above `db.relationship_grouping_threshold` (default 50, `GraphDatabaseSettings.java`) a node points to a chain of relationship-group records, one per type, each with separate out/in/loop chains; degrees for dense nodes live in a separate GBPTree degrees store (`RecordRelationshipTraversalCursor.java:180-230` documents the state machine). If a sparse node turns dense mid-traversal, the reader throws `TransientTransactionFailureException.outdatedRead()` (`:165-170`) — the record format cannot give a consistent read in that case.

### 3.2 Block format (default in Enterprise since 5.22; GA 5.16; default for new Community databases from 2026.11 **[doc]**)
Source: `block-storage-engine/src/main/java/org/neo4j/internal/blockformat/` (2026.11). Files (`BlockDatabaseFile.java`): `block.x1`, `block.node.xd`, `block.relationship.xd`, `block.relationship.dense`, `block.big_values`, `block.relationship.degrees`, `block.relationship.map`, `block.huge`, tokens, schema, counts, metadata, vectors.

- **x1 store** (`SharedStore.java`): one fixed record **per node id** = node part + relationships part; default 64 B + 64 B = 128 B → 64 nodes per 8 KiB page (`Stores.DEFAULT_RECORD_SIZES`, `Stores.java:126-128`). The node part inlines labels and properties (`NodeFormat.java` header: label size, property size, flags "has huge properties", "has link to dynamic bigger record"). The relationships part inlines the node's **sparse relationships including their properties** (`NodeRelsFormat.java`, `SparseRelationshipsFormat.java`: groups by type, then per relationship direction, other-node id, local rel id, optional properties, all variable-length encoded).
- **xd stores** (`DynamicStore`, `BareBoneSingleFileStore`): when inline data overflows, the record links to a dynamic record that is a multi-unit allocation ("size of this id allocation, i.e. how many IDs it has"); "No records in this store can span over page boundaries" (`BareBoneSingleFileStore` javadoc).
- **Dense relationships**: when a type exceeds `MAX_SPARSE_RELS_PER_TYPE = 0xff` (255) or the record overflows, the type is moved to the dense store (`MutableRelationships.java:80, 623-645`). The dense store is a `MultiRootGBPTree<NodeIdKey, DenseKey, DenseValue>` — one sub-tree per node — keyed by `(type, direction, neighbourNodeId, compactRelationshipId)` with variable-size encoding (`dense/MultiRootDenseRelationshipStore.java:49-51`, `dense/DenseKey.java`).
- **Huge entities** (`huge/HugeEntityStore.java`): properties too big for x/xd move to a GBPTree-backed store; big values in `big_values`.
- **Relationship ids** (`RelationshipId.java`): a *local* id encodes `[scheme | node id | type | local id within node]`, so a relationship is found from its id **without a relationship store**; ids that cannot be encoded go through `RelationshipIdMapStore`. Deleted local ids are reserved by `Tombstones` until no transaction can still see them.
- **Read consistency without locks**: "store updates are made such that used pointer target is visible before the pointer and … pointer is removed before pointer target is removed. This makes it possible to make consistent reads by only relying on `PageCursor#shouldRetry()`" (`BlockNodeCursor.java:308-320`). x1 and xd reads are nested optimistic-retry loops (`:334-444`).
- **Why** (doc): "Properties are stored in blocks with their nodes and relationships", reducing pointer chasing and page loads; designed to add features without store migration **[doc]**. Limits in Enterprise: nodes 2^48, relationships and properties unlimited **[doc]**.
- An optional `multiversion` block variant (MVCC pages) exists in the code paths: `Stores.MVCC_RECORD_SIZES` (81 B + 65 B, "only 8176 bytes per page available (2 longs reserved)", `Stores.java:131-137`), page cache `MULTI_VERSIONED` option, `VersionStorage` interface (`io/.../muninn/VersionStorage.java`). The `VersionStorage` implementation is **not** in the public repository; its semantics and availability are **UNVERIFIED**.

### 3.3 Id allocation and reuse
- Each store has an id file: `IndexedIdGenerator` (`id-generator/.../indexed/IndexedIdGenerator.java:85-89`) — a **GBPTree used as a bit-set** of id ranges with three bit-sets per range (commit/used, reuse/free, reserved; `IdRange.java:31-42`), plus an in-memory cache of free ids filled by `FreeIdScanner`. Crash-safe because it is only updated from committed data and is a checkpointed GBPTree.
- Deleted ids are not reused immediately: `BufferingIdGeneratorFactory` frees them "at safe points in time, after all transactions which were active at the time of freeing, have been closed" (`BufferingIdGeneratorFactory.java:52-56`), buffering pending ids on disk (`id-buffer.tmp`, `DiskBufferedIds`).
- High-id = file growth; files are preallocated by default (`db.store.files.preallocate`, true).

---

## 4. Native indexes: GBPTree

`index/src/main/java/org/neo4j/index/internal/gbptree/` (5.26).
- B+tree **directly on the page cache, no cache in between** (`MultiRootGBPTree` javadoc). Nodes are pages; leaf/internal siblings linked both ways for concurrent readers.
- **Node layout** (dynamic-size keys, `LeafNodeDynamicSize` javadoc): 86-byte header [node type, type, generation, key count, right sibling, left sibling, successor, alloc offset, dead space] followed by a key-offset array growing right and key/value data growing left (slotted page) with dead-space defragmentation; oversized entries go to an offload store (`OffloadStoreImpl`). Sibling/child pointers are `GenerationSafePointerPair`s.
- **Crash consistency = generations + shadow paging, not WAL**: each checkpoint increments the generation; a node that survived a checkpoint (stable) is copied-on-write to the unstable generation before modification; every pointer holds two slots (stable, unstable); after a crash, `CrashGenerationCleaner` removes pointers of the crashed generation and the tree returns to the last checkpoint. Writes since the last checkpoint **must be replayed from the tx log** (javadoc ASCII timeline, `MultiRootGBPTree.java`). Two alternating state pages A/B hold root/generation (`TreeStatePair.selectNewestValidState`).
- **Checkpoint** (`MultiRootGBPTree.checkpoint`, `:1139-1186`): drain writers and switch them to eager flushing; `flushAndForce`; drain again, flush the free list, force; bump generation; write state page; force. Writers are blocked only for the two short drain sections.
- **Concurrency**: readers (`SeekCursor`) are lock-free optimistic (page `shouldRetry`), read-committed per entry; entries only move right during structural changes so readers never miss keys (`package-info.java`). Writers: default **parallel writers** with "Better Latch Crabbing" — optimistic read latches down, upgrade at leaf, fall back to pessimistic write latches on contention or split/merge (`LatchCrabbingCoordination.java` javadoc; latches are in-memory `LongSpinLatch` via `TreeNodeLatchService`). `W_BATCHED_SINGLE_THREADED` gives an exclusive, append-optimised writer (`DataTree.java:32-56`). The 5.26 `package-info.java` still says "single writer" — stale relative to the code.
- Shared cache: GBPTree files are ordinary `PagedFile`s in the same Muninn cache, competing with store pages under one CLOCK.
- Users of GBPTree beyond schema indexes: id files, counts store, degrees store, token/label indexes, block dense store and huge store. One B+tree implementation serves all secondary on-disk maps.

---

## 5. Transactions and durability with disk-primary storage

### 5.1 Commit path
`kernel/.../api/InternalTransactionCommitProcess.commit` (`:58-84`): (optional) preallocate store space and **prefetch pages touched by the commands** → `appendToLog` → `applyToStore` → close.
- Transaction state is buffered **on heap** until commit (`TxState`); off-heap tx state was deprecated in 5.8 (`GraphDatabaseSettings.java`, `tx_state_memory_allocation`, `@Deprecated(since = "5.8.0", forRemoval = true)`). Bounded by `db.memory.transaction.max`, `db.memory.transaction.total.max`, `dbms.memory.transaction.total.max` (default 70 % of heap); exceeding a limit terminates the transaction, not the database **[doc]**.
- Commands are **physical before/after record images** (e.g. `Command.NodeCommand(before, after)`, `record-storage-engine/.../Command.java:189-194`).
- **Group commit**: `TransactionLogQueue` (`kernel/.../transaction/log/TransactionLogQueue.java:209-237`) — one writer thread drains up to `CONSUMER_MAX_BATCH = 1024` queued transactions, appends them, does **one** `locklessForce`, then completes all waiters. A failure panics the database (`databasePanic.panic(t)`) — fail-stop on log I/O error.
- Store application happens **after** the log force; dirty pages may be written by eviction at any time afterwards ("steal"), which is safe because the log already holds every change.

### 5.2 Checkpoint
`CheckPointerImpl` (`kernel/.../log/checkpoint/CheckPointerImpl.java:225-274`): `forceOperation.flushAndForce` (all stores and indexes, concurrent with ongoing commits) → append a checkpoint entry to the **separate checkpoint log** (`DetachedCheckpointAppender`) recording the log position → prune old tx logs. "If we fail now or during the flush, on recovery we'll find the earlier check point and replay from there" (comment at `:236-238`). Thresholds: time, volume, tx count (`TimeCheckPointThreshold`, `CountCommittedLogChunksThreshold`, `volume/`).

### 5.3 Recovery
`kernel/.../recovery/TransactionLogsRecovery.init` (`:120-160`, `:340-370`):
1. **Reverse recovery** — apply *before* images in reverse order from log end back to the checkpoint, store only. Reason (javadoc `kernel-api/.../TransactionApplicationMode.REVERSE_RECOVERY`): "Rewinding the store back to the point of the last checkpoint will allow for correct updates to indexes, because indexes reads from a mix of log and store to produce its updates."
2. Initialise schema/tokens (needs a consistent store).
3. **Forward recovery** — re-apply *after* images from the checkpoint position, in `RECOVERY` mode "where extra care should be taken to ensure idempotency … a recovered transaction may have already been applied previously to the store".
4. GBPTrees roll back to their last checkpoint generation and receive the replayed updates; id generators are rebuilt.

### 5.4 Isolation
- Record format: **no MVCC**. Reads see the latest applied store state plus own tx state; default isolation is read committed. Write–write conflicts are prevented by pessimistic entity locks in `ForsetiLockManager` (`lock/.../forseti/ForsetiLockManager.java`): one-CAS lock acquisition, "dreadlocks" O(1) deadlock detection with secondary verification; the javadoc states it is "optimized for servers with up to, say, 16 cores across 2 sockets" and "will most likely degrade in use cases where there is high contention".
- GBPTree readers can observe partially applied transactions (javadoc: "readers can see parts of transactions that are not fully applied yet").
- Block format keeps the lock-based model and adds publish ordering for consistent per-entity reads (§3.2). Full snapshot isolation would require the `multiversion` variant (UNVERIFIED).

---

## 6. Memory budgeting

| Area | Where | Setting / rule |
|---|---|---|
| Page cache (all store + native index data) | off-heap, fixed at start | `server.memory.pagecache.size`; default heuristic 50 % of (RAM − max heap), ≤ 70× heap (`GraphDatabaseSettings.java:609-617`, `ConfiguringPageCacheFactory.java:150-178`). Docs: size = 1.2 × (data + native index size) **[doc]** |
| Heap | JVM | `server.memory.heap.initial_size` = `max_size` recommended **[doc]**; holds tx state, query state, query caches, page-cache translation tables, token holders, schema cache |
| Transaction state | heap | limits per tx / db / dbms (§5.1) |
| OS | remainder | ≥ 1 GB; Lucene full-text and **vector indexes live in the OS cache, not the page cache** **[doc]** |
| Counts | GBPTree on disk + in-memory delta map `CountsChanges` between checkpoints (`storage-engine-util/.../counts/GBPTreeGenericCountsStore.java` javadoc) |
| Id allocation | GBPTree id files + bounded in-memory free-id cache (`IdCache`) |

What stays in memory irrespective of graph size: token holders (labels, types, property keys), schema cache, per-file translation tables (O(file pages)), page metadata (32 B per cache page), id caches, counts deltas since the last checkpoint, lock tables for active transactions.

Behaviour when the working set exceeds the cache: CLOCK evicts, latency rises with fault rate; nothing fails. The only hard failure mode is when all pages are locked (`CacheLiveLockException`). Neo4j's documentation does not quantify the degradation **[doc gap]**.

---

## 7. Query execution on disk-resident data

- Storage cursors read through page cursors on demand, one record at a time: `RecordNodeCursor`, `RecordRelationshipTraversalCursor`, `RecordPropertyCursor` (record format, `record-storage-engine/.../internal/recordstorage/`); `BlockNodeCursor`, `BlockRelationshipTraversalCursor`, `BlockPropertyCursor`, `dense/DenseRelationshipCursor` (block format). Kernel cursors overlay transaction state on top.
- Expansion never materialises adjacency: the record traversal cursor follows `next` pointers in the chain (sparse) or the group → per-type chain state machine (dense) (`RecordRelationshipTraversalCursor.next/traverseDenseNode`, `:147-230`); type selection skips whole groups because groups are type-ordered.
- Block format: one x1 record read yields labels, properties and up to the inline budget of relationships with their properties — typically one page for a sparse node; dense types are a range seek in the node's sub-tree by (type, direction).
- Cursors are pooled and reused per transaction (`StoreCursors`, `CachedStoreCursors`); sequential scans get background prefetch (§2.5); commit prefetches pages for commands (`prefetchPagesForCommands`).

---

## 8. Bulk import larger than RAM (`neo4j-admin database import`)

### 8.1 Record format (`ParallelBatchImporter`, `ImportLogic`)
- Goal: "keep CPUs busy, keep I/O busy and writing sequentially. I/O is only allowed to be read to and written from sequentially" (`ParallelBatchImporter` javadoc). Staged pipeline, each stage a set of parallel steps passing batches.
- Stages (`ImportLogic.java:250-640`): import nodes → prepare id mapper (sort encoded input ids, detect duplicates) → import relationships → count degrees (`NodeDegreeCountStage`) → link relationships (`RelationshipLinkforwardStage`, `RelationshipGroupStage`, `SparseNodeFirstRelationshipStage`, `RelationshipLinkbackStage`) → defragment relationship groups → counts and label/type index build.
- Input-id mapping: `EncodingIdMapper` encodes each input id into a `long`, then sorts a tracker array (`ParallelSort`) and binary-searches; collisions resolved afterwards (`import-util/.../idmapping/string/EncodingIdMapper.java` javadoc).
- Random access is replaced by `NodeRelationshipCache` (array indexed by node id: last-seen rel id or pointer to group cache) so that all store I/O is sequential (`NodeRelationshipCache` javadoc).
- Memory: `NumberArrayFactories.auto` tries off-heap → heap → chunked → **page-cache-backed arrays** "as final fallback, in order to prevent OOM errors" (`NumberArrayFactories.java:100-150`). Relationship linking runs in **multiple passes over subsets of relationship types** sized to available memory (`nextSetOfTypesThatFitInMemory`, `ImportLogic.java:525-547`).

### 8.2 Block format (`block-storage-engine/.../importer/README.md`, 2026.11)
- Needs only page cache, no native heap; "should work on low memory … significantly slower as it needs to write to disk".
- Nodes appended sequentially to x1; input-id → node-id map is a hash file **backed by the page cache**, collisions resolved into compact blobs after all nodes are loaded.
- Relationships: encoded once into a page-cache-backed buffer, per-node linked lists of entries; then applied **per node, in node-id order**, workers owning disjoint node-id ranges; when the estimated page-cache use reaches capacity, collection stops and a flush/apply round runs. This is external-memory batching keyed by the physical layout.

---

## 9. Negative evidence — what Neo4j abandoned or flags as weak

1. **Object cache removed in 2.3**: settings `cache_type`, `node_cache_size`, `relationship_cache_size` dropped; page cache (introduced 2.2) "fully replaces the object cache"; rationale: lower heap use and code complexity while matching 2.2 performance (2.3.0 release notes, via search summary). Lesson: a second, object-level cache on top of a page cache was not worth it.
2. **Record format deprecated (`standard`, `high_limit` since 5.23)** in favour of block: per-record pointer chasing (node → rel chain → property chain) costs one potential page fault per hop; the replacement co-locates node, properties and sparse relationships **[doc]** + source §3.2.
3. **Off-heap transaction state deprecated in 5.8** (`GraphDatabaseSettings.java`, settings `db.tx_state.memory_allocation`, `server.memory.off_heap.*` marked `forRemoval`).
4. **Sparse→dense transition** in record format can force `outdatedRead` transaction failures (`RecordRelationshipTraversalCursor.java:165-170`); block format replaces per-type chains with a B+tree per node.
5. **Forseti lock manager** self-documents scaling limits beyond ~16 cores / 2 sockets under contention.
6. **GBPTree evolved from single writer to parallel latch-crabbing writers** (code vs stale `package-info.java`), and from one tree per index to `MultiRootGBPTree` (per-node/per-key sub-trees for the dense and huge stores).
7. **Direct I/O** remains opt-in, Linux-only, aligned formats only: Neo4j still relies on OS buffered I/O by default.
8. **Warmup** is an Enterprise feature; the community path is a cold cache after restart.

---

## 10. Transferable lessons for a Go embedded LPG engine

Each lesson: what, why (evidence), caveats.

1. **One bounded buffer pool for all persistent structures (records, adjacency, indexes, id maps, counts).**
   Why: Neo4j removed its object cache in 2.3 and runs every store and index through Muninn; one budget, one eviction policy, one flush path. Caveats: in Go the pool must be a few large allocations (`[]byte` arena or `mmap`-backed region excluded from GC scanning, i.e. pointer-free memory) so the GC does not scan it; Neo4j's off-heap memory has no GC equivalent issue.

2. **Fixed page size (8 KiB) and fixed-size primary records addressed arithmetically (`page = id / perPage`, `offset = (id % perPage) × size`), page-aligned so no record straddles a page.**
   Why: O(1) lookup with no in-memory index; enables direct I/O and torn-page reasoning (aligned format, block `BareBoneSingleFileStore`). Caveats: variable-size data needs an overflow store (block xd/huge pattern).

3. **Co-locate a node's labels, properties and sparse adjacency in one record; move high-degree types to a per-node B+tree keyed by (type, direction, neighbour, rel id).**
   Why: block format replaced the record format's linked chains specifically for locality (fewer page loads per expansion); threshold 255 relationships per type (`MAX_SPARSE_RELS_PER_TYPE`). Caveats: a node update rewrites its whole record (write amplification on hot nodes); relationship ids become node-scoped (needs a map for non-encodable ids); measure the threshold in GoGraph.

4. **CLOCK eviction with a small saturating usage counter, a background evictor keeping a free-page reserve, and cooperative eviction by faulting goroutines, ending in a typed error after bounded laps.**
   Why: Muninn (`MAX_USAGE_COUNT = 4`, `keepFree`, `cooperativeEvictionLiveLockThreshold = 100`). Satisfies "backpressure or typed error, never failure". Caveats: CLOCK is scan-sensitive; Neo4j has no scan-resistant variant (no evidence of 2Q/ARC) — consider measuring.

5. **Per-page 64-bit lock word: optimistic sequence reads (no pin, validate-and-retry), try-only exclusive/write/flush bits, MODIFIED bit as dirty flag.**
   Why: lock-free read path scales with cores; flush does not block readers or writers (`OffHeapPageLock`). Caveats: optimistic reads may observe torn data, so every decoder must be bounds-checked and side-effect-free until validation; in Go use `sync/atomic` on a `uint64` slice and keep page memory permanently mapped so a stale read never faults; the race detector will flag intentional racy page reads unless page bytes are accessed through atomics or the design isolates them (needs a decision).

6. **Publish-ordering for multi-page entities: write the pointer target before the pointer; unlink before freeing.**
   Why: lets block-format readers achieve consistent reads with only `shouldRetry` (`BlockNodeCursor.java:308-320`). Caveats: it gives per-entity consistency, not snapshot isolation; GoGraph's isolation mandate ("as if serialised") needs more (see 9).

7. **WAL first, group-committed by a single log writer that forces once per batch; apply to cached pages after the force; let eviction write dirty pages any time (steal/no-force); checkpoint = flush all + record log position in a separate checkpoint log.**
   Why: `TransactionLogQueue` (batches ≤ 1024), `InternalTransactionCommitProcess`, `CheckPointerImpl`. Caveats: physical before/after images double log volume; an fsync failure must panic (Neo4j does) and never be retried.

8. **Recovery = undo back to checkpoint (before images, reverse order), then idempotent redo (after images).**
   Why: needed because derived structures (indexes) compute updates from store + log (`REVERSE_RECOVERY` javadoc). Caveats: only needed if GoGraph's index maintenance reads the store during apply; a logical-redo design with page LSNs (ARIES-style) is the alternative — choose deliberately.

9. **Indexes, id free-lists, counts and degree stores as one generic copy-on-write-per-checkpoint B+tree (generation-safe pointers, two state pages), recovered by replay from the WAL.**
   Why: GBPTree serves every auxiliary structure with one crash model and no index-specific WAL. Caveats: requires that every index update is reproducible from the log since the last checkpoint; checkpoint must force tree pages before the state page.

10. **Deleted ids reusable only after every transaction active at deletion time has finished; id state in a crash-safe on-disk bitmap with a bounded in-memory cache.**
    Why: `BufferingIdGeneratorFactory`, `IndexedIdGenerator`. Caveats: GoGraph's MVCC horizon must drive this (equivalent of oldest-active-snapshot).

11. **Bound transaction state explicitly (per tx, per db, global) and fail the transaction, not the process.**
    Why: Neo4j keeps tx state on heap with three limits; off-heap variant abandoned. Caveats: very large write transactions still need RAM proportional to their size; a spill-to-disk tx state is not something Neo4j does (no evidence found).

12. **Bulk import as a staged, sequential-I/O external-memory pipeline whose large arrays fall back to page-cache-backed files; process relationships grouped by node-id order in memory-sized rounds.**
    Why: `ParallelBatchImporter`, `NumberArrayFactories.auto` fallback, block importer README. Caveats: needs temporary disk space; input-id hashing and collision resolution are costly to get right.

13. **Sequential-scan prefetch by a background goroutine observing the scan cursor; optional warm-up from a residency profile.**
    Why: `PreFetcher`; Enterprise warmer. Caveats: goroutine lifecycle and bounds per CLAUDE.md; warm-up only helps when the store ≈ cache.

14. **Default to buffered I/O; offer direct I/O only on Linux with aligned pages.**
    Why: Neo4j's default and its restriction. Caveats: macOS has no `O_DIRECT` (only `F_NOCACHE`); double caching must be accounted in the memory budget.

Context differences to weigh for all lessons: Neo4j is a JVM server tuned around a large off-heap region and GC-managed heap; GoGraph is an embedded Go library whose mandates require snapshot-level isolation, no global locks on hot paths, and measured efficiency. Neo4j's record-format isolation (read committed with locks) does **not** satisfy GoGraph's isolation mandate on its own; its multiversion page-cache machinery exists in public code only as hooks (UNVERIFIED implementation).

---

## 11. Unverified / open items

- Implementation and semantics of the `multiversion` store variant (`VersionStorage` implementation not in the public repository). Would be settled by Neo4j documentation of the multiversion format or the Enterprise source.
- Active warm-up profile file format and location in current versions (Enterprise code not public).
- Quantified behaviour of Neo4j when working set ≫ page cache: no official numbers found; would need a measurement (e.g. LDBC SNB on a cache 10 % of store).
- The exact rationale texts for the block format beyond the Operations Manual (no public design document found).
