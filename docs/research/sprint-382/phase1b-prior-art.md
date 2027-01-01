# Sprint 382 — Phase 1b: Prior art for larger-than-RAM graph storage

Date: 2026-12-11. Scope: research only; no GoGraph file changed. Complements `phase1-neo4j.md` (Neo4j is not re-studied here; its lessons are cited as "P1 §10.n").

## 0. Sources and method

All clones under `/Volumes/DataAUX/research/sprint-382/clones/`, `git clone --depth 1 --branch <tag>`:

| Project | Ref | Licence (file read) | Copyable into MIT GoGraph |
|---|---|---|---|
| Kùzu | tag `v0.11.3` (repo archived; last push 2025-10-10, `gh api repos/kuzudb/kuzu`) | MIT | Yes (port C++ → Go, keep notice) |
| LadybugDB (Kùzu fork) | not cloned; `gh api` 2026-12-11: active, MIT, latest tag `v0.23.1`, pushed 2026-12-11 | MIT | Yes |
| RyuGraph (Kùzu fork) | not cloned; `gh api`: last push 2026-01-20, licence `NOASSERTION` | unclear | Not until licence is confirmed |
| vmcache | `viktorleis/vmcache` commit `1157828d` (2025-09-09) | MIT | Yes |
| LeanStore | `leanstore/leanstore` master `fcb64bf3` (2026-10-09) | MIT | Yes |
| DuckDB | tag `v2.0.1` | MIT | Yes |
| PostgreSQL | tag `REL_18_7` | PostgreSQL (permissive) | Yes (keep notice) |
| Pebble | tag `v2.1.7` | BSD-3-Clause | Yes |
| Badger | tag `v4.9.6` | Apache-2.0 | Yes (Apache-2.0 into MIT is permitted; NOTICE/attribution obligations apply) |
| bbolt | tag `v1.5.1` | MIT | Yes |
| Memgraph on-disk mode | docs only: <https://memgraph.com/docs/fundamentals/storage-memory-usage> (fetched 2026-12-11) | BSL 1.1 | No — insight only |
| Go runtime | go1.27.4 darwin/arm64, `$GOROOT/src/runtime` | BSD-3 | n/a (platform facts) |

Papers referred to (not re-read for this report; claims about them are marked **[paper]**): Leis et al., "LeanStore", ICDE 2018; Leis et al., "Virtual-Memory Assisted Buffer Management" (vmcache), SIGMOD 2023; Alhomssi & Leis, "Scalable and Robust Snapshot Isolation for High-Performance Storage Engines", VLDB 2023; Jiang et al., "CLOCK-Pro", USENIX ATC 2005; Ports & Grittner, "Serializable Snapshot Isolation in PostgreSQL", VLDB 2012.

Method: read only the mechanism files named in each section. Anything not confirmed in code or official docs is marked **UNVERIFIED**.

---

## 1. Kùzu (highest priority — embedded, disk-based, property graph, MIT)

### 1.1 Storage layout
- Single database file of fixed pages; page size is a build option `KUZU_PAGE_SIZE_LOG2 = 12` (4 KiB) (`CMakeLists.txt:114-116`).
- Tables are **columnar, partitioned into node groups** of `2^17 = 131 072` rows (`KUZU_NODE_GROUP_SIZE_LOG2 = 17`, `CMakeLists.txt:126-128`; `cmake/templates/system_config.h.in:46-56`). In-memory chunked groups hold `CHUNKED_NODE_GROUP_CAPACITY = min(2048, NODE_GROUP_SIZE)` rows.
- Node id → (node group, offset) is arithmetic: `nodeOffset >> NODE_GROUP_SIZE_LOG2` (`src/include/storage/storage_utils.h:58-61`). No lookup index on the hot path.
- Column chunks are compressed per chunk: constant, integer bit-packing, ALP for floats, dictionary for strings (`src/include/storage/compression/compression.h:106-130`); chunk statistics (zone-map style) in `column_chunk_stats.cpp`.
- **Relationships: CSR per node group, per direction** (`CSRNodeGroup`, `src/include/storage/table/csr_node_group.h:165-172`). Columns 0/1 are neighbour id and rel id (`NBR_ID_COLUMN_ID`, `REL_ID_COLUMN_ID`), then rel properties — the CSR is itself columnar. The CSR header (offset, length) is a pair of columns.
- CSR is **packed with gaps**: leaf regions of `2^10` CSR lists (`CSR_LEAF_REGION_SIZE_LOG2`), density targets `PACKED_CSR_DENSITY = 0.8`, `LEAF_HIGH_CSR_DENSITY = 1.0` (`src/include/common/constants.h:78-79`), and a calibrator tree over regions (`PackedCSRInfo`, `csr_node_group.h:100-105`). At checkpoint only regions whose density bound is violated are rewritten (`CSRNodeGroup::checkpointInMemAndOnDisk`, `mergeRegionsToCheckpoint`, `isWithinDensityBound`, `redistributeCSRRegions`; `csr_node_group.cpp:488-1000`).
- Two tiers per CSR node group: **persistent CSR** (checkpointed) and **transient committed data in memory** (`chunkedGroups`, append-only with an in-memory `csrIndex` per bound node) (`csr_node_group.h:165-171`). Scans merge both (`scanCommittedPersistent*`, `scanCommittedInMem*`, `csr_node_group.cpp:167-325`).
- Space reuse: `PageManager::allocatePageRange/freePageRange` + `FreeSpaceManager` (`src/storage/page_manager.cpp:9-23`).

### 1.2 Buffer manager (vmcache-derived)
- Explicitly "inspired by vmcache" (`src/include/storage/buffer_manager/buffer_manager.h`, class comment).
- One anonymous virtual region per page-size class: `mmap(NULL, maxRegionSize, PROT_READ|PROT_WRITE, MAP_PRIVATE|MAP_ANONYMOUS|MAP_NORESERVE)` (`src/storage/buffer_manager/vm_region.cpp:39-40`), default size 8 TiB on 64-bit (`DEFAULT_VM_REGION_MAX_SIZE = 1<<43`, `constants.h:62`). Each file **page group of 1024 pages** (`PAGE_GROUP_SIZE_LOG2 = 10`, `constants.h:73`) gets a unique frame group; page → frame is arithmetic via `frameGroupIdxes[pageIdx >> 10]` (`src/include/storage/file_handle.h:124-126`). No hash table.
- Physical memory bound = atomic `usedMemory` vs `bufferPoolSize` (default 80 % of physical RAM, `DEFAULT_PHY_MEM_SIZE_RATIO_FOR_BM = 0.8`, `constants.h:55`). Eviction releases the frame with `madvise(MADV_DONTNEED)` (`vm_region.cpp:69`), Windows `VirtualFree(MEM_DECOMMIT)`.
- Per-page 64-bit `PageState`: high byte state {UNLOCKED, LOCKED, MARKED, EVICTED}, low 56 bits version (`src/include/storage/buffer_manager/page_state.h`). Writers `pin` (CAS to LOCKED); `unpin` bumps the version. **Optimistic reads**: run the reader callback on the frame, then validate the version is unchanged, else retry (`BufferManager::optimisticRead`, `buffer_manager.cpp:218-252`). There are no shared latches: readers are optimistic, writers exclusive.
- Eviction: lock-free circular `EvictionQueue` of candidates, batches of 64; second-chance via MARKED/UNLOCKED (an optimistic read clears the mark) (`buffer_manager.cpp:260-297`, `403-442`). `reserve()` evicts until the budget fits, sleeps 5 ms up to twice, then returns false → `BufferManagerException("Unable to allocate memory! The buffer pool is full…")` (`buffer_manager.cpp:347-400`, `113-126`). That is a typed failure, not a crash.
- Query/temporary memory (`MemoryManager`, 256 KiB `TEMP_PAGE_SIZE` buffers) is charged to the same budget (`memory_manager.h:33`). Spilling exists only for COPY rel partitioning (`Spiller`, `spiller.h`). `rg -il spill src/processor` returns nothing: **operators (hash join, aggregate, order by) do not spill.**

### 1.3 Concurrency and transactions
- **Single writer by default**: `beginTransaction(WRITE)` throws "Only one write transaction at a time is allowed" unless `enableMultiWrites` (`src/transaction/transaction_manager.cpp:33-36`). That flag is only reachable via the setting `debug_enable_multi_writes` (`src/include/main/settings.h:175`). Readers run snapshot reads with `startTS = lastTimestamp`.
- Isolation: with one writer plus snapshot readers, histories are serialisable. With the debug multi-writer flag, conflicts are detected only for write-write on the same row ("Write-write conflict…", `update_info.cpp:118`, `version_info.cpp:106,117`), which is snapshot isolation, not serialisable.
- **MVCC versions live only in memory**: `VersionInfo` (insert/delete transaction ids per 2048-row vector) and `UpdateInfo` (per-vector chain `VectorUpdateInfo{version, prev, next}`) (`src/include/storage/table/version_info.h`, `update_info.h`), plus an `UndoBuffer` for rollback. Disk holds a single, latest-checkpointed version.
- Commit: the local WAL is copied into the global WAL under one mutex, then `flush()` + `sync()` (`src/storage/wal/wal.cpp:20-31, 56-59`). One fsync per write transaction; no group commit is visible in this path.
- **Checkpoint is stop-the-world**: `stopNewTransactionsAndWaitUntilAllTransactionsLeave()` with a 5 s timeout (`DEFAULT_CHECKPOINT_WAIT_TIMEOUT_IN_MICROS = 5000000`, `constants.h:21`; `transaction_manager.cpp:110-125, 155-175`). It is auto-triggered when the WAL exceeds `checkpointThreshold = 16 MiB` (`src/include/main/database.h:74`; `Checkpointer::canAutoCheckpoint`, `checkpointer.cpp:205-220`).
- Checkpoint protocol (`checkpointer.cpp:98-195`, `shadow_file.cpp`):
  1. Write every changed page as a **shadow page** in a shadow file. Column writes go through `ShadowUtils::updatePage` (`column_reader_writer.cpp:437`), and the header too (`writeDatabaseHeader`).
  2. `shadowFile.flushAll()`.
  3. Append a CHECKPOINT record to the WAL and fsync.
  4. Copy the shadow pages into the data file and `syncFile()` (`ShadowFile::applyShadowPages`).
  5. Clear the WAL and the shadow file.

  Recovery replays shadow records when the CHECKPOINT record is present, else replays the WAL (`ShadowFile::replayShadowPageRecords`, `wal_replayer.cpp`). Because the data file is never modified before its shadow copy is durable, eviction may write back dirty pages freely (`tryEvictPage` → `flushPageIfDirtyWithoutLock`, `buffer_manager.cpp:432`).

### 1.4 Out-of-core query execution
- Scans and extends read pages via `optimisticReadPage` (`column_reader_writer.cpp:426`). Extend = per-bound-node CSR range read inside the node group (index-nested-loop over CSR), merged with the in-memory transient tier.
- Recursive/GDS frontiers are dense per-node arrays of `std::atomic<iteration_t>` (`src/include/function/gds/gds_frontier.h:138`), i.e. O(|V|) memory charged to the buffer pool budget. They are not spillable.
- Hash join / aggregate / order by: in memory only (§1.2). A query that exceeds the budget fails with `BufferManagerException`.

### 1.5 Strengths
- Closest architecture to GoGraph's target, and permissively licensed.
- Arithmetic addressing everywhere (node offset → group; page → frame).
- Compressed columnar property storage; CSR adjacency gives sequential neighbour reads.
- One memory budget for pages and query memory.
- Lock-free optimistic page reads.
- Redo-only WAL plus shadow paging gives a simple, idempotent crash model.

### 1.6 Weaknesses (against GoGraph's mandates)
- Single writer: the multi-writer path is debug-only and SI at best. This fails the "extreme concurrency" mandate for writes.
- Stop-the-world checkpoint every 16 MiB of WAL, with a 5 s wait and failure on timeout. A latency cliff by design.
- Committed-but-uncheckpointed data and all MVCC versions live in RAM. Bounded only indirectly, by the WAL threshold and the BM budget.
- Every modified page is written three times: WAL, shadow page, data page.
- No operator spilling.
- On macOS, `MADV_DONTNEED` does not release memory deterministically (see §8.2), so Kùzu's RSS bound is unenforced on Darwin. UNVERIFIED by measurement; follows from the man page.

### 1.7 Abandoned approaches / project status
- Kùzu used separate per-table column/list files with a different WAL scheme in earlier versions. It moved to a single DB file with shadow pages and a free-space manager by 0.11 (`shadow_file.cpp`, `page_manager.cpp`, `free_space_manager.h` present at v0.11.3). The exact version of the switch is UNVERIFIED; settle it with `git log` on a full clone.
- The repository was archived after v0.11.3. LadybugDB (MIT) is the active fork; whether it changed the storage layer is UNVERIFIED (not cloned).

---

## 2. LeanStore and vmcache

### 2.1 vmcache (`vmcache.cpp`, commit `1157828d`, MIT)
- Page size 4 KiB (`vmcache.cpp:40`). Data file opened `O_DIRECT` (`:592`). Virtual region sized `VIRTGB` (default 16 GiB), physical budget `PHYSGB` (default 4 GiB) (`:589`).
- `PageState` 64-bit word: states `Unlocked = 0`, shared count `1..MaxShared = 252`, `Locked = 253`, `Marked = 254`, `Evicted = 255`, plus a version (`:74-130`). So **shared, exclusive and optimistic** modes live in one word (Kùzu dropped shared mode).
- `ResidentPageSet`: open-addressing hash set of resident pids, 1.5 × the physical page count, scanned as a CLOCK (`:140-200`). Eviction (`BufferManager::evict`, `:754-820`):
  1. Iterate a clock batch. Unlocked → mark. Marked and clean → evict. Marked and dirty → S-lock and write back.
  2. libaio write-back of the dirty pages.
  3. Upgrade the locks to X.
  4. Release frames with `MADV_DONTNEED`, or the `exmap` kernel module for scalability.
- Optimistic guards (`GuardO`) restart via `OLCRestartException` when the version changed (`:319-415`).
- Research prototype: no WAL, no recovery, no transactions in this file.

### 2.2 LeanStore (master `fcb64bf3`, MIT)
- README "Implemented Features": pointer-swizzling buffer manager [ICDE'18]; optimistic lock coupling with hybrid page guards; OSIC snapshot isolation with Graveyard and FatTuple [VLDB'23]. **Recovery is listed unchecked**: master does not implement crash recovery.
- **Abandoned approach (negative evidence):** "LeanStore was also completely rewritten from scratch, replacing Pointer Swizzling with Virtual-Memory Assisted Buffer Pool" (README "Cite").
- Swizzling mechanics: `Swip` tags a 64-bit word with `evicted_bit` (bit 63) and `cool_bit` (bit 62) (`backend/leanstore/storage/buffer-manager/Swip.hpp:21-65`). The page provider unswizzles random pages into a cooling stage, and a page may be evicted only when all its children are evicted (`PageProviderThread.cpp:52-91`, `all_children_evicted`). Swizzling therefore requires **every page to have exactly one owning parent pointer**, i.e. a tree.
- MVCC **[paper, VLDB'23]**: in-place updates with out-of-row UNDO versions; a commit-ordered "graveyard" index for tombstones; "FatTuple" for hot tuples. The versions are kept in buffer-managed storage, so they can be evicted. Code paths not read here (`backend/leanstore/concurrency-recovery/`) — implementation details UNVERIFIED.

### 2.3 Fit for GoGraph
- **Pointer swizzling is unfit for a graph store.** Graph pages are referenced from many places (adjacency of many nodes, indexes), and LeanStore itself abandoned it.
- vmcache's per-page state word + optimistic version validation is the transferable core. It is identical in spirit to Neo4j's `OffHeapPageLock` (P1 §10.5) and is used by Kùzu.

---

## 3. DuckDB (`v2.0.1`, MIT)

### 3.1 Storage layout
- Single file of **256 KiB blocks** (`DEFAULT_BLOCK_ALLOC_SIZE 262144`, `src/include/duckdb/storage/storage_info.hpp:33`). Row groups of 122 880 rows (`:26`).
- Columnar segments, compressed. Persistent blocks are **copy-on-write**: a block freed while still in the checkpointed image goes to `modified_blocks` and becomes reusable only after the next checkpoint (`SingleFileBlockManager::MarkBlockAsModified`, `src/storage/single_file_block_manager.cpp:~984-1012`; `free_list`, `modified_blocks` in `single_file_block_manager.hpp:214-224`).

### 3.2 Buffer manager
- Blocks are heap allocations (`BlockAllocator`), not an mmap'd region. Memory is accounted per `MemoryTag` against `max_memory`.
- Eviction: several concurrent queues per buffer type (`BLOCK_AND_EXTERNAL_FILE`, `MANAGED_BUFFER`, `TINY_BUFFER`; `buffer_pool.cpp:258-267`). Each unpin enqueues a node `(weak_ptr, sequence number)`. Stale entries are "dead nodes" purged in bulk (`EvictionQueue::Purge`, `buffer_pool.cpp:154-250`). This is approximate LRU with lazy invalidation.
- Eviction drops clean persistent blocks and writes managed/temporary buffers to temp files (`EvictBlocksInternal`, `buffer_pool.cpp:377-420`; `temporary_file_manager.cpp`). `TemporaryMemoryManager` divides the budget among operators that can spill.

### 3.3 Transactions
- MVCC with in-memory undo/update chains (`update_segment.cpp`, `chunk_info.cpp`).
- Optimistic concurrent writers: a conflict on the same row aborts ("Conflict on update!", `update_segment.cpp:691`; "Conflict on tuple deletion!", `chunk_info.cpp:392,417`). The mechanism detects write-write conflicts only, which is snapshot isolation (write skew is not prevented by this mechanism).
- Checkpoint is refused while other write transactions are active, unless FORCE ("Cannot CHECKPOINT: there are other write transactions active", `duck_transaction_manager.cpp:236`). Auto-checkpoint on commit is skipped when the checkpoint lock cannot be taken (`:158`).

### 3.4 Out-of-core execution — DuckDB's real strength
- External hash join: radix-partitioned, partitions spilled and probed in rounds (`physical_hash_join.cpp:462-568`, `join_hashtable.cpp`).
- Radix-partitioned aggregation (`radix_partitioned_hashtable.cpp`).
- External sort with sorted runs and a merger (`src/common/sort/sorted_run_merger.cpp`).
- All of them reserve memory through `TemporaryMemoryManager`.

### 3.5 Fit for GoGraph
- Copy the **operator-spilling discipline** (budgeted operator memory, radix partitioning, external sort) for Cypher aggregation, ORDER BY and hash joins.
- Do not copy the storage model: 256 KiB immutable blocks are OLAP-oriented, with poor random point access for traversal. The engine also checkpoints only when no other writers are active.

---

## 4. PostgreSQL (`REL_18_7`)
- **Buffer pool**: shared buffers with a partitioned hash table page → buffer (`buf_table.c`). Clock sweep with a usage count capped at `BM_MAX_USAGE_COUNT = 5` (`src/include/storage/buf_internals.h:87`), `ClockSweepTick` (`src/backend/storage/buffer/freelist.c:108`), `StrategyGetBuffer` (`:196`).
- **Scan resistance by ring buffers**: `BAS_BULKREAD` starts at 256 KiB, grown by `io_combine_limit × effective_io_concurrency` blocks and capped by the pin limit; `BAS_BULKWRITE` uses 16 MiB, `BAS_VACUUM` 2 MiB (`freelist.c:557-606`). A large scan recycles its own small ring instead of flushing the cache. This is the most directly transferable answer to CLOCK's scan sensitivity (P1 §10.4 noted Neo4j has none).
- **MVCC on disk**: an append-new-version heap. Each tuple carries `xmin/xmax`. Visibility is decided by `HeapTupleSatisfiesMVCC` (`src/backend/access/heap/heapam_visibility.c:960`) against a snapshot. Old versions stay on disk until VACUUM.
- The visibility map (`VISIBILITYMAP_ALL_VISIBLE 0x01`, `VISIBILITYMAP_ALL_FROZEN 0x02`, `src/include/access/visibilitymapdefs.h:20-21`) lets index-only scans and vacuum skip pages. The FSM (`freespace/`) finds space for inserts.
- **Serialisable**: SSI with predicate locks (SIREAD) and rw-antidependency tracking (`src/backend/storage/lmgr/predicate.c`, `README-SSI`) **[paper: Ports & Grittner 2012]**. This is the reference for making MVCC serialisable without blocking readers.
- Weaknesses for GoGraph: heap bloat and VACUUM cost; every new version needs new index entries unless HOT applies; WAL full-page writes after each checkpoint (torn-page protection) roughly double the WAL volume after a checkpoint. The full-page-write claim is textbook PostgreSQL behaviour, not re-read here.

---

## 5. Memgraph on-disk transactional mode (BSL 1.1 — insight only)
From the official docs (fetched 2026-12-11):
- RocksDB is the backing store; nodes and relationships are serialised as key-value. Label and label-property indexes are separate RocksDB instances.
- RAM holds **per-transaction caches**; deltas are cleared after each transaction. "The on-disk storage mode supports only snapshot isolation level"; conflicts are checked at commit using RocksDB transactions.
- Stated limitations, quoted:
  - "still in the experimental phase"
  - "We recommend our users use in-memory storage modes whenever possible"
  - "all the graph objects used in the transactions still need to be able to fit in the RAM"
  - "a single transaction must fit into the memory"
  - "doesn't support replication and high availability"
  - "edge import mode" forbids any node write.
- Lesson: bolting an LSM KV store under an in-memory graph engine gives SI only, per-transaction RAM bounds and experimental status. **Negative evidence against an "LSM under the existing in-memory engine" shortcut.**

---

## 6. Go engines (directly copyable)

### 6.1 Pebble (`v2.1.7`, BSD-3)
- LSM: memtable (arena skiplist), WAL, leveled compaction, sstables with 4 KiB default data blocks (`options.go:444`, `base.DefaultBlockSize`). Batches go through a `commitPipeline` with WAL group commit (`commit.go:215`).
- MVCC: sequence numbers plus `Snapshot`s. There is no transaction manager or conflict detection; CockroachDB builds those above Pebble.
- **Block cache**: Clock-PRO **[paper: CLOCK-Pro]** sharded into `4 × GOMAXPROCS` shards (`internal/cache/cache.go:34-40,114`). Block memory is **manually managed off the Go heap** via `C.calloc/C.free` (`internal/manual/manual_cgo.go:39-70`), reference-counted, with a finalizer-based leak detector under the `invariants` tag (`cache.go` "Memory Management" comment). The stated reason: GC scanning of cache structures "was found to cause significant overhead in CRDB" (`cache.go:56-62`).
- Without cgo, Pebble falls back to `make([]byte)` (`manual_nocgo.go:15-24`). In race builds it randomly uses Go allocation "under the assumption that the Go race detector will detect races within cgo-allocated memory… TODO: confirm" (`manual_cgo.go:21-30`). Settled for go1.27.4 in §8.3: **it does not**.
- Pebble also has a TODO: "Rather than relying on C malloc/free, we could fork the Go runtime page allocator and allocate large chunks of memory using mmap" (`manual_cgo.go:32-34`).
- Amplification: leveled LSM write amplification is typically 10–30× and point reads probe several levels, mitigated by bloom filters. These are textbook magnitudes, not measured here (UNVERIFIED for GoGraph's workload).

### 6.2 Badger (`v4.9.6`, Apache-2.0)
- LSM with key–value separation (value log) above `ValueThreshold`. Key versions are encoded with a timestamp. `NumVersionsToKeep` defaults to 1 (`options.go:42,144`).
- Block cache: ristretto (`BlockCacheSize` 256 MiB default, `options.go:148`). Buffers are allocated via `z.Calloc/z.Free` (`table/table.go:225,752,803`).
- **Serialisable OCC**: each transaction records read-key fingerprints (`addReadKey`, `txn.go:464,489`; iterators add every yielded key, `iterator.go:518,754`). At commit, `hasConflict` checks reads against the write fingerprints of transactions committed after `readTs` (`txn.go:128-150`). Hash collisions can only cause false aborts.
- Range scans record the keys they read, not the gaps, so a key inserted into a scanned range is **not** detected. This is a phantom gap; inferred from the code read above.
- Commit timestamps are assigned under one oracle mutex (`newCommitTs`, `txn.go:153-159`), which is a global serialisation point.
- Weaknesses: value-log GC complexity; a global commit mutex; phantoms.

### 6.3 bbolt (`v1.5.1`, MIT)
- mmap'd copy-on-write B+tree, single file, meta-page double buffering.
- **One writer at a time** (`rwlock sync.Mutex`, "Allows only one writer at a time", `db.go:145`). Readers hold `mmaplock.RLock` for the whole transaction (`db.go:801-812`), and remapping to grow the file takes `mmaplock.Lock` (`:457,701`), so a long reader blocks file growth.
- Caching is delegated to the OS page cache, so the engine cannot bound its own RAM. I/O errors on mmap'd reads surface as SIGBUS, not as `error`.
- Write amplification: every transaction copies the root-to-leaf path of each modified page plus the freelist.
- Fit: unfit as GoGraph's primary store (single writer, uncontrolled cache, global remap lock). Useful only as a reference for meta-page double buffering.

---

## 7. Others considered and not added
- WiredTiger: GPL, not copyable.
- Umbra: closed source.
- LMDB: same model as bbolt.
- Dgraph: Badger posting lists, covered by §6.2.
- None fits GoGraph better than the projects above.

---

## 8. Platform facts established for a Go buffer pool

### 8.1 GC-free page memory
Memory from `syscall.Mmap(-1, 0, n, PROT_READ|PROT_WRITE, MAP_ANON|MAP_PRIVATE)` (`$GOROOT/src/syscall/syscall_bsd.go:528`) lies outside the Go heap. The GC neither scans nor paces on it. Requirements:
- it must never contain Go pointers;
- access goes through `unsafe.Slice` or offsets;
- metadata is pointer-free (ids, offsets).

This removes the GC concern from P1 §10.1 without cgo, which Pebble still uses.

### 8.2 Releasing frames
- Linux `MADV_DONTNEED` on a private anonymous mapping discards pages, and later reads see zero-filled pages. This is textbook Linux semantics, relied on by vmcache and Kùzu.
- **macOS `madvise(2)`** (local man page, Darwin 27.2): `MADV_DONTNEED` only "Indicates that the application is not expecting to access this address range soon". `MADV_FREE` lets "pages be reused right away" with the range staying valid. Neither guarantees immediate RSS release or zero-fill.

Consequence: a vmcache-style 1:1 virtual mapping (frame = page) has **no deterministic RAM bound on Darwin**. A fixed-size frame arena (cache size = mapping size) with page → frame translation is bounded on every OS. Deterministic release on Darwin would need `mmap(MAP_FIXED)` over the frame; its cost is UNVERIFIED, so measure it.

### 8.3 Go race detector vs optimistic reads (verified)
The instrumentation entry `racecalladdr` returns without calling TSan when the address is outside `[racearenastart, racearenaend)` and `[racedatastart, racedataend)` (`$GOROOT/src/runtime/race_arm64.s:150-170`; same check in `race_amd64.s:153,388`; go1.27.4). Accesses to mmap'd or cgo memory are **invisible to `-race`**. Two consequences:
- Optimistic racy reads of page bytes (vmcache/Kùzu/Neo4j style) will not trip the race detector.
- Genuine races inside page memory will not be detected either.

The per-page state words should therefore live in Go memory and be accessed with `sync/atomic`, so the race detector still sees the latch protocol. Page bytes need their own validation: version re-check, bounds-checked decoders, and a dedicated stress test or `-race` build that uses Go-heap pages, as Pebble's `useGoAllocation` does.

---

## 9. Comparative synthesis

### 9.1 Page-oriented store vs LSM for an LPG with serialisable MVCC, traversal-heavy reads, high write concurrency, in Go
**Verdict: page-oriented store with a bounded buffer pool.**
- **Traversal reads are random point accesses by id.**
  - Page stores resolve id → page arithmetically: Kùzu `storage_utils.h:58`, Neo4j P1 §10.2, Kùzu page → frame `file_handle.h:124`. One cache probe, then one optional I/O.
  - LSM resolves each adjacency fetch by key search across memtable and levels, with merging iterators. Bloom filters help point gets, not prefix or range scans of adjacency.
- **Memory control.** Both can bound their cache. The LSM additionally needs memtables plus compaction buffers, and its write amplification (10–30×, UNVERIFIED for this workload) costs disk bandwidth and CPU continuously. That conflicts with the "ultra efficient" mandate.
- **Evidence from graph engines.**
  - Neo4j and Kùzu (both production graph stores) are page-based.
  - Memgraph's RocksDB mode is experimental, SI-only and per-transaction-RAM bound (§5).
  - Dgraph/Badger is the main LSM graph example; this report has no performance evidence to settle it either way.
- **Where LSM wins:** write ingestion throughput, sequential-only writes, a mature copyable Go implementation (Pebble), and no in-place-update torn-page problem. It is the lowest-risk fallback (§10 R2), not the best fit.

### 9.2 Buffer pool design for Go
| Choice | Recommendation | Evidence |
|---|---|---|
| Page memory | One `syscall.Mmap` anonymous, pointer-free arena of exactly *cache size* | §8.1; Pebble's off-heap rationale `cache.go:56-62` |
| Lookup | Page → frame translation by **dense per-file arrays** (2-level, lazily allocated, atomics), not a hash table on the hot path. vmcache 1:1 virtual mapping is a Linux-only option, to be measured | Kùzu `file_handle.h:124`, Neo4j translation table (P1 §2.1), vmcache `ResidentPageSet` only for clock iteration; Darwin limits in §8.2 |
| Metadata cost | ~8 B of state per page: 0.1 % of DB size at 8 KiB pages (1 TiB → ~1 GiB), or 0.2 % at 4 KiB | PageState per page in Kùzu and vmcache (arithmetic) |
| Latching | 64-bit state + version word per frame (Go memory, `sync/atomic`): optimistic read with validate-and-retry, shared count, exclusive; dirty bit | vmcache `PageState` `:74-130`; Kùzu `page_state.h`; Neo4j P1 §10.5 |
| Race detector | Racy page reads are invisible to `-race` (§8.3). Keep latch words in Go memory; decoders bounds-checked and side-effect-free until validated; race-build option with Go-heap pages | `race_arm64.s:150-170`; Pebble `manual_cgo.go:21-30` |
| Eviction | CLOCK / second chance with a small usage counter, batched, cooperative plus background, typed error after bounded attempts. **Add PostgreSQL-style ring buffers for scans** (bulk read, bulk import) | Kùzu `evictPages`/`reserve`; vmcache `evict`; PG `freelist.c:557-606`; Neo4j P1 §10.4 |
| Clock-PRO / LRU-queues | Reserved alternatives, adopted only on measurement | Pebble `clockpro.go`; DuckDB `buffer_pool.cpp` |
| One budget | Pages, MVCC version storage, and operator memory charged to one limit, with operator spilling | Kùzu MM on BM; DuckDB `TemporaryMemoryManager` |

### 9.3 Where MVCC versions live in a disk-primary design
| Model | Who | Disk-primary verdict |
|---|---|---|
| Newest in place, versions in in-memory undo/delta chains, checkpoint writes the latest only | Kùzu, DuckDB (and GoGraph's current delta chains) | Simple, but version memory is unbounded under long readers. Kùzu/DuckDB cap it by quiescing checkpoints (stop-the-world / no concurrent writers), unacceptable for GoGraph |
| Newest in place, **undo versions in buffer-managed (evictable) pages**, with a GC horizon | LeanStore OSIC/Graveyard **[paper]**; InnoDB undo tablespaces (insight only, GPL) | **Recommended.** Versions obey the same RAM bound as data; readers reconstruct from undo; hot readers stay in RAM |
| Append-new-version heap with xmin/xmax + VACUUM | PostgreSQL | Rejected: bloat, index maintenance per version, vacuum cost, poor adjacency locality |
| Versioned keys in LSM, GC in compaction | Pebble/CRDB, Badger | Rejected as primary (§9.1); version GC coupled to compaction scheduling |

Serialisability is orthogonal to where versions live. Two mechanisms are available:
- PostgreSQL SSI (rw-antidependency tracking, `predicate.c`), whose predicate locks also cover phantoms;
- Badger-style read-set validation (`txn.go:128-150`), which has a phantom gap for ranges and would need range/label-predicate registration.

GoGraph's existing serialisability protocol should be kept and moved onto the new version store. FASE 2 decides.

### 9.4 Graph adjacency on disk
| Layout | Reads | Writes | Fit |
|---|---|---|---|
| CSR per node group, columnar rel properties, packed with gaps, region rewrite at checkpoint (Kùzu) | Best sequential neighbour scans, compression, analytic traversals | Needs an in-memory transient tier until checkpoint; region rewrite cost; Kùzu couples it to a stop-the-world checkpoint | Excellent for read-heavy and analytic workloads; needs a different merge protocol (incremental, non-quiescing) for GoGraph |
| Co-located records: node record carries labels, small properties, sparse adjacency; dense nodes in a per-node B+tree (Neo4j block, P1 §10.3) | 1 page per low-degree expansion | In-place page updates, WAL-logged, concurrent writers with page latches | Best fit for OLTP traversal with high write concurrency |
| Key-ordered adjacency in LSM (`node|type|dir|nbr`) | Prefix scans across levels | Excellent ingest | Rejected as primary (§9.1) |

**Verdict:** co-located node records with sparse adjacency in-page plus a B+tree (or paged CSR segments) for dense nodes as the primary, write-concurrent layout. Kùzu-style compressed CSR per node group is the read-optimised secondary/analytic representation; GoGraph's `graph/csr` projection is its natural home. Threshold and choice to be measured in FASE 2/3.

---

## 10. Ranked recommendation

**R1 (recommended): GoGraph-owned page-oriented disk-primary engine.**
1. One data file (or a few) of fixed pages (8 KiB candidate; 4 KiB to be measured), with CRC per page and torn-write detection.
2. Bounded buffer pool per §9.2:
   - mmap'd pointer-free arena;
   - arithmetic or array page → frame translation;
   - 64-bit state/version words;
   - optimistic reads;
   - CLOCK + ring buffers;
   - cooperative eviction ending in a typed error.
3. Fixed-size node and relationship records addressed arithmetically, with co-located sparse adjacency and dense-node B+trees (Neo4j block lessons, P1 §10.2-3). Property overflow pages.
4. **WAL-first steal/no-force with page LSNs and fuzzy checkpoints** (flush dirty pages, record the redo point). No whole-graph snapshot, and no stop-the-world quiescing (Kùzu's weakness).
5. MVCC: newest in place; undo versions in buffer-managed pages; GC horizon = oldest active snapshot (drives id reuse too, P1 §10.10). GoGraph's serialisability protocol re-hosted on it.
6. Indexes as B+trees on the same buffer pool (P1 §10.9).
7. Cypher operators get budgeted memory with DuckDB-style spilling (radix hash join and aggregate, external sort).

Copy sources: vmcache (MIT) and Kùzu (MIT) buffer-manager logic; PostgreSQL ring-strategy logic; Kùzu packed-CSR calibrator (for the analytic tier); Pebble Clock-PRO, only if measured better.

**R2 (fallback / prototype): Pebble as the storage substrate**, graph encoded as ordered keys, GoGraph keeping its own transaction/serialisability layer.
- Pros: mature, copyable, Go-native, group commit, bounded block cache. Fastest route to "bounded by disk".
- Cons: read amplification on traversal; compaction CPU and write amplification; cgo for off-heap cache memory (otherwise Go-heap buffers); Memgraph's RocksDB experience (§5).
- Choose only if R1's risk or schedule is unacceptable.

**R3 (rejected as primary): Kùzu architecture wholesale.**
- Single writer (`transaction_manager.cpp:33`); stop-the-world 16 MiB-WAL checkpoints; MVCC versions and uncheckpointed data in RAM; no spilling.
- Its buffer manager and CSR mechanisms are adopted inside R1; its transaction and checkpoint model is not.

**R4 (rejected): bbolt-style mmap COW B+tree.**
- Single writer mutex; OS-controlled cache with no RAM bound; SIGBUS on I/O errors; remap lock blocking writers while long readers run (`db.go:145-147,457,701,801`).

**R5 (rejected): PostgreSQL heap MVCC.**
- Version bloat and VACUUM; poor adjacency locality.

### 10.1 Persistence-format question (framing only; FASE 2 assesses the code)
From the package docs skimmed:
- Persistence today is a **WAL plus a whole-graph snapshot directory**: `manifest.json` plus one binary file per component, published by fsync + directory rename (`store/snapshot/manifest.go:1-10`).
- The checkpointer captures "a … snapshot of the WHOLE graph" and rewrites it, then truncates the WAL (`store/checkpoint/checkpoint.go:1-25`).
- `docs/csrfile-v1.md` is an immutable, mmap-friendly CSR file: "Read-only after creation: the format does not accommodate in-place updates; new generations land in new files."

This is the durability model of an in-memory database (snapshot + log, like Memgraph's in-memory mode or Redis RDB+AOF):
- checkpoint I/O is O(|G|) per cycle;
- open requires loading the whole graph into RAM.

**Verdict:** the snapshot format cannot serve as the primary store of a disk-primary engine and must be replaced by a paged data file. Possible retentions:
- `csrfile` v1 as a read-only analytic export/projection;
- the WAL's framing (versioned, length-prefixed, checksummed records), to be confirmed in FASE 2, with redo semantics changed from "replay onto an in-memory graph loaded from a snapshot" to "redo onto pages guarded by page LSNs from the checkpoint redo point".

A migration path (snapshot → paged file import) is required for existing databases.

---

## 11. Unverified / open items
- LeanStore OSIC/Graveyard implementation details (paper only; `concurrency-recovery/` not read).
- LadybugDB storage changes since the Kùzu fork (not cloned).
- Darwin cost and behaviour of `MADV_FREE` vs `mmap(MAP_FIXED)` for deterministic frame release: needs a measurement on macOS.
- LSM amplification magnitudes for a GoGraph-shaped workload: needs a Pebble prototype benchmark if R2 is considered.
- The DuckDB isolation level as documented by DuckDB (the mechanism read shows write-write conflict detection only).
- Optimal page size and the sparse/dense adjacency threshold for GoGraph: FASE 2/3 measurement.
- The version at which Kùzu moved to single-file + shadow pages (needs full history).
