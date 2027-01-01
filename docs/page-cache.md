# Page cache

The paged engine's bounded, off-heap cache of 16 KiB data-file pages (`store/pagecache`). Every read and write of a data page goes through it. Layouts of the state word, binding word and page-table entry: [`storage-format-v1.md`](storage-format-v1.md) §16. Metric names: [`metrics.md`](metrics.md#storepagecache).

## 1. Components

| Component | Type | Responsibility |
|---|---|---|
| Arena | `pagecache.Arena` | Frame memory: one anonymous `mmap` of exactly the configured size, allocated at open, fixed for the life of the store, invisible to the Go garbage collector. Under `go test -race` the frames are a Go `[]uint64` instead, so the race detector sees every access. |
| Frame table | `pagecache.FrameTable` | One state word and one binding word per frame (Go memory): latches (optimistic, shared, exclusive), pins, dirty flag, CLOCK usage; the recLSN of every dirty frame; four check marks, which name the relationship groups that a reader has found in order in this version of the page (rmp #4175). |
| Page table | `pagecache.PageTable` | Page number → frame index, per data file. |
| Pager | `pagecache.Pager` | Faults with de-duplicated, checksum-verified reads; zeroed new pages; write-back (one data-file write per frame at a time, a stale copy never overwrites a newer image); data-file fsync; the limiter that bounds concurrent data-file I/O. |
| Evictor | `pagecache.Evictor` | CLOCK eviction: free list, background evictor, write-back workers, cooperative eviction of clean frames by faulting goroutines, `ErrCacheExhausted`. |
| Rings | `pagecache.Ring` | Bounded frame rings for bulk reads, bulk writes and purge, so large sequential operations do not flush the shared pool. |
| Prefetcher | `pagecache.Prefetcher` | Bounded pool that reads ahead of ring scans; hints dropped when saturated are counted. Scans of nodes and expansions read neighbouring pages themselves, up to eight with one read, and give the prefetcher only pages without neighbours on a medium whose reads take 50 µs or more. |
| Page logger | `pagecache.PageLogger` | Dirties a frame with its recLSN, decides full-page images against the WAL's FPI horizon, stamps the page LSN. |

Not owned: the page format (`store/pagefile`), the WAL (`store/wal`), which page a caller reads, and the metrics interval (the store's metrics publisher).

## 2. Reads and writes

* **Optimistic read** (format §1.3): copy the needed words with atomic loads, validate the frame version, decode from the copy. `Pager.ReadPage` makes 4 optimistic attempts, then copies under the shared latch.
* **Fault**: a page not resident is read once, however many goroutines fault on it; its CRC and structure are verified under the frame's exclusive latch (format §4.3, §4.4). A failure fail-stops the Pager.
* **Cancellation**: a fault checks the caller's context before it takes a frame to read a page and before it waits for a page being filled; `Pager.ReadPage` and `Pager.LatchExclusive` check it once per call; every latch, frame and I/O-slot wait honours it. A `Pager.Fault` or `Ring.Fault` that finds its page resident does not check it, nor does `Pager.ReadResident`, the hit-and-copy the record stores try first on every read without a ring. Loops that read many resident pages check the context themselves: once per id page in node and relationship scans, once per step in B+tree cursors and undo version walks, once per page in B+tree sibling and level walks (`btree` `copyPage`) and in page-chain walks (`Pager.ReadPage`), and once per row in the Cypher operators. The undo supersede walk of record purge has no check of its own; it is bounded by `record.MaxSupersedeWalk` records.
* **Write**: under the exclusive latch the change is applied and logged (format §15.1); no wait happens inside an exclusive latch, and no metrics call is made while a page latch is held (D658).
* **Write-back**: copy the frame under the shared latch, release it, compute the CRC on the copy, wait until the WAL is durable up to the copy's page LSN (`WALGate`), then write. A page that a cancelled allocation left zeroed waits for the last change of the content it replaced, and is written without a CRC, as an empty page (format §1.8). A background write-back worker does not wait for a latched frame: it leaves it dirty for a later lap. Data files are fsynced by `Pager.SyncFile` (checkpoint and Close).
* **CLOCK**: each access increments a frame's usage counter up to `UsageMax` = 4; sweepers claim 64 frames per step; a faulting goroutine examines at most `UsageMax + 1` laps, then waits for the evictor and the write-back workers. It returns `ErrCacheExhausted` when an evictor pass begun after that found no frame to evict or write back, or after 16 wake-ups in a row without a frame written back or evicted; while write-back advances it keeps waiting, until its context ends.
* **Full device**: a page that cannot be written because the device has no space stays dirty. The write-back workers then pause, from 10 ms, doubled up to 250 ms, and try one page after each pause; the first write that succeeds ends this. A fault that needs a frame meanwhile gives up after two failed writes in a row, and its error carries that of the device (rmp #4045): reads of pages outside the cache fail too. A rollback is repeated until there is room. Once the Pager has failed, no page is queued for write-back.
* **Background eviction**: the evictor goroutine is woken when the total number of free frames falls below `EvictionReserve` (or the free list is empty), and a pass refills the free list to min(`EvictionReserve` + 64, max(`EvictionReserve`, frames/2)) frames. `EvictionReserve` is the floor; the 64-frame gap above it lets one wake serve a batch of faults instead of one.

## 3. Configuration

Set through `store.Options` / `paged.Options` ([`persistence.md`](persistence.md) §3.1) or `lpg.Config`.

| Option | Default | Bound |
|---|---|---|
| `PageCacheBytes` | `store.OpenCtx` / `OpenPagedCtx`: 1.2 × the data files at open, at least 64 MiB, at most a ceiling — (`MemoryBudgetBytes` − `WALBufferBytes`) / 2 with a budget, else half of min(physical RAM, cgroup limit), or 64 MiB when neither is readable ([`persistence.md`](persistence.md) §3.2). `lpg.New`: a quarter of min(physical RAM, cgroup limit), at least 64 MiB, at most 4 GiB ([`persistence.md`](persistence.md) §4). `paged.Options` used directly: 64 MiB (`paged.DefaultPageCacheBytes`) | ≥ 64 frames (`paged.MinPageCacheBytes`), rounded down to whole frames; fixed while the store is open |
| `EvictionReserve` (free frames kept; wake level) | `pagecache.DefaultEvictionReserve`: 5 % of the frames, at least min(frames/2, 30), at most 100 000, at least 1 | ≤ max(1, frames/2) |
| `WriteBackWorkers` | 4 (`pagecache.DefaultWriteBackWorkers`) | ≤ 8 |
| `PrefetchWorkers` | 4 | ≤ 8 |
| `PrefetchQueueLen` | 256 | ≤ 65 536 |
| `IOMode` | `NoCache` (`F_NOCACHE`) on Darwin, `Buffered` elsewhere | `DirectIO` on Linux uses `O_DIRECT` only when `statx(STATX_DIOALIGN)` alignment fits; otherwise buffered, logged (UNVERIFIED: never executed on Linux) |

Fixed values: concurrent data-file I/O ≤ 8 (`pagecache.DefaultMaxConcurrentIO`, measured queue depth on Darwin, task 3384); rings of 16 (bulk read), 1 024 (bulk write) and 128 (purge) frames.

## 4. Memory budget

The store has one memory budget (`MemoryBudgetBytes`, D17a, `internal/memtrack.Budget`). The arena is reserved from it once at open; the remainder is shared by query memory and RAM metadata accounts, and must hold at least the WAL buffer (`WALBufferBytes`), the one fixed reservation made at open. A refusal returns an error wrapping `memtrack.ErrPoolExhausted` (or `memtrack.ErrStatementExceeded` for one statement over its cap).

| `MemoryBudgetBytes` | Effect |
|---|---|
| 0 | tracks every consumer, refuses none; a Cypher engine then bounds its query memory with its own pool of `EngineOptions.MemoryBudget` (D650) |
| > 0 | must exceed `PageCacheBytes` + `WALBufferBytes`; Cypher statements draw from the shared pool, `EngineOptions.MemoryBudget` is ignored, and a statement's cap defaults to half the shared remainder |

The write-admission limit is derived from the shared remainder ([`persistence.md`](persistence.md) §5.2).

## 5. Failure

| Condition | Result |
|---|---|
| No frame, and no progress of eviction or write-back (every frame pinned, latched or dirty) | `pagecache.ErrCacheExhausted` (`store.ErrCacheExhausted`); transient. On a full device the error also wraps `store.ErrDiskFull` and the error of the operating system |
| Page fails its checksum or structural checks on read; data-file write or fsync fails; WAL reports its sticky failure | the Pager fail-stops (`pagecache.ErrFailed`, wraps `pagefile.ErrStoreUnavailable`) |
| Panic in the page logger | the Pager fail-stops, so no unlogged change reaches disk (D658) |
| Panic in a write-back goroutine | contained, counted (`pagecache.writeback.panics`), the Pager fail-stops |

## 6. Concurrency

`Pager`, `Evictor`, `Prefetcher`, `FrameTable`, `PageTable` and `PageLogger` are safe for concurrent use, except their lifecycle calls: `Evictor` / `Prefetcher` `Start` and `Close` are called once each by the store's owner goroutine. The store calls `Pager.Close` and `Arena.Retire` last, and a reader or a writer that did not end in time may still run then. A fault of a resident page is lock-free: a page-table lookup and two atomic loads. `Arena.Retire` detaches every frame that nobody holds, which makes each optimistic section on it fail its validation, and gives its memory back; the addresses stay mapped until nothing refers to the arena (format §15.8, rmp #4010).
