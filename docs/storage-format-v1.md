# GoGraph storage format 2.0

Byte layout and format-bound protocols of the paged storage engine, the only storage engine of GoGraph. Format version 2.0 (§2.1). Until its release `formatMinor` counts development revisions, and a build reads only its own (§5.1). The file keeps the name of version 1. Checked field by field against the encoders at commit `f704d660` (rmp task 3492): `store/pagefile`, `store/pagecache`, `store/record`, `store/btree`, `store/undo`, `store/wal`, `store/index`, `graph/index/count`, `graph/index/stats`, `graph/mvcc`.

Every encoder and decoder of the paged engine implements this document. Decisions were recorded on rmp task 3394 as comments 4270–4337; each section cites the comment that fixed it as `[c<id>]`.

**Amendments.** Sprint 382 DECISION 542 (tasks 3423, 3436), DECISION 543 (tasks 3417, 3418, 3422), DECISION 544 (task 3424), DECISION 545 (task 3443), D558 (tasks 3436, 3428), D570 (task 3426), D614 (task 3523), D629 (task 3524), D646, D652, rmp #3739 (no-flip IDXINS/IDXBIT forms, §13.3, §15.5, §15.6) rmp #3740 (stream coverage at open, §13.2, §15.7), rmp #3744 (bulk-load anchors, §5.2, §6, §11.5, §15.7), rmp #3741 (empty-key rule, §11.4), rmp #3751 and #3752 (open sequence, §15.7), rmp #3755 (purge order across incarnations, §15.6), rmp #3942 (back-link cut during a rollback, §15.1, §15.5, §15.6), rmp #3996 (format 2.0: §1.9, §3, §4.3, §5.1, §5.5, §15.7), rmp #3972 (no-flip records of a rollback, §15.5) and rmp #3950 (write-back of a zeroed page, §15.1) and rmp #4247 (retired counters and the first feature flag, §3.4, §12.7) amend the format or its protocols; each amended item cites its decision and task. Two wording corrections are folded in: §15.1 undo-tail reservation (task 3414, DECISION 4464) and §14.7 WRITE credits (task 3420, FINDING 4514).

Not covered here: the WAL control file and frame header, which are those of `store/wal/FORMAT.md` except where §3 and §14 say otherwise.

---

## 1. Conventions (normative)

### 1.1 Byte order and units
* Every integer is **little-endian**, unsigned unless marked `i`. The single exception is the memcmp-ordered key bytes of §12 (`BYTES` key format), which are big-endian where stated, because they are compared with `bytes.Compare` on a private copy and never read as words in an optimistic section [c4294].
* `u8/u16/u32/u64` = unsigned integers of 1/2/4/8 bytes; `uvarint`/`varint` = Go `encoding/binary` varints (`varint` is zigzag).
* "pad8(x)" = x rounded up to a multiple of 8. All padding bytes are zero.
* KiB = 1 024 B, MiB = 2^20 B.

### 1.2 Words and alignment (3392 R2) [c4329]
* Every page is an array of `PageSize/8` 8-byte words. Every field that an optimistic section reads in place (page header, record header, record descriptor, group header, B+tree node header, FIXED entries, SLOTTED slot array words) lies inside one 8-byte-aligned word; narrow fields are extracted by shift.
* Every record, section, entry and run starts on an 8-byte boundary, so it can be copied as whole words.

### 1.3 Optimistic read rule (3392 R1) [c4328]
An optimistic section copies the words it needs with `sync/atomic` 64-bit loads into goroutine-local memory, validates the frame version (§16), then decodes from the copy. A writer holding X stores every word an optimistic reader may read with `sync/atomic` 64-bit stores. Variable-length payload (property blocks, keys, VE1 values) is decoded only from the copy, so it may be unaligned inside the copy.

### 1.4 Decoder rules (3392 R7) [c4334]
Every decoder of every structure in this document:
1. loads each field once into a local;
2. checks every offset and length overflow-safely before indexing (`n > limit - off`, never `off + n > limit`), returning a value, never relying on the runtime bounds check;
3. never divides by, takes the modulus of, or allocates (`make`) with an unvalidated page-read value;
4. bounds every loop by a constant derived from `PageSize` (or by a named cap of §2); no recursion;
5. never uses a page number read from a page (page-table lookup, lazy table allocation, I/O) before validation and a check against the file's page count;
6. calls no callback or interface method on unvalidated data;
7. outcome: frame version changed → retry; version unchanged and a check failed → typed corruption error, fail-stop. `pagecache.Pager.ReadPage` makes 4 optimistic attempts (`optimisticRetries`) and then copies under the shared latch (3390 C4).

### 1.5 Pointer-free pages (3392 R5) [c4332]
No page of any kind, in any mode (the in-memory mode of D3a included), holds a Go pointer. Every reference stored in a page is a page number, a `PagePtr`, an id or an offset.

### 1.6 PagePtr
`PagePtr u64 = pageNo << 16 | byteOffset`, `pageNo` 48 bits, `byteOffset` 16 bits (< `PageSize`). `0` = null (page 0 of every file is the file header and is never a target). Used for undo pointers, dynamic-run references and overflow-chain references. The file is implied by the field (§13: undo.bin; §10: props.bin).

### 1.7 Records never straddle pages
No record, entry, run, undo record or chain-page payload crosses a page boundary. Values larger than a page live in overflow chains (§10.3).

### 1.8 All-zero rule [c4277] [rmp #3996]
**A page that some structure can reach is never all-zero on disk after a checkpoint, except while its INIT or its image is still in the WAL.** A page of zeros in such a place was lost, and is corruption. A page of zeros anywhere else was never written; it has no checksum and page LSN 0.

| File | Pages that must not be zero | Bound |
|---|---|---|
| all | 0, 1, and the other fixed positions of §5.3 | written with their header at creation; a SPACE_MAP page of group g ≥ 1 when g < `mapGroups` |
| nodes, rels | record pages `[2, 2 + ceil(idHighWater / perPage))` | meta slot 0 |
| props, dense, index, undo | every page whose space-map code is not FREE | the space map |

* The record that raises a bound also initialises the pages it covers (§5.4, §6), so no crash separates the two.
* The first two rows are checked when a page is read from disk and is all zero, under the frame's exclusive latch: `*pagefile.CorruptError`, and the store fail-stops. The bounds are published after the record is appended. During redo they are not known yet; they are set from the meta pages after it.
* In the last row the reader that follows a pointer to the page checks its type: a zero page where an initialised one is required (B+tree child, undo-pointer target, dynamic run, chain page) is corruption.
* A read at or beyond the end of the file gives an all-zero page.
* All-zero is still the valid empty state of a record slot (not in use, epoch 0) and of an entry of a directory page.

### 1.9 Reserved bytes [rmp #3996]
Writers store zeros. A reader refuses a non-zero reserved byte or an unknown flag in page 0, a checkpoint stamp or the control file, whose checksum matches. The error is a format error (`pagefile.ErrFormat`), not corruption: another build wrote the file.

---

## 2. Constants

### 2.1 Fixed constants

Every constant is a named constant shared by writer and reader (3392 R7). "Code" = the Go identifier that holds it; "Source" = the task (and comment) that fixed it.

| Constant | Value | Code | Source |
|---|---|---|---|
| `PageSize` | **16 384 B (16 KiB)**, compile-time | `pagefile.PageSize` | 3387 DECISION 4267 (D15b); [c4275] |
| `PageHeaderBytes` | 32 | `pagefile.PageHeaderBytes` | 3394 [c4276] |
| `FormatMajor` / `FormatMinor` | 2 / 6: development revision 6 of 2.0; Open requires equality (§5.1) | `pagefile.FormatMajor`, `FormatMinor` | rmp #3996, #4060 |
| `PageFormatVersion` (header byte) | 1 | `pagefile.PageFormatVersion` | 3394 |
| `WALFrameVersion` | 6 | `wal.PagedVersion` | rmp #3996 |
| WAL frame header | 48 | `wal.PagedHeaderSize` | rmp #3996 |
| `ControlVersionPaged` | 4 | `wal.ControlVersionPaged` | 3394 [c4279]; rmp #3996 |
| `RecordHeaderBytes` | 24 | `record.RecordHeaderBytes` | 3386 DECISION 4231, amended [c4282] |
| `NodeSlotBytes` | 128 | `pagefile.NodeSlotBytes` | 3386 FINDING 4219; 3394 [c4284] |
| `NodeInlineBodyBytes` | 96 (= 128 − 24 − 8) | `record.NodeInlineBodyBytes` | 3394 [c4284] |
| `RelSlotBytes` | 64 | `pagefile.RelSlotBytes` | 3386 DECISION 4231 evidence; 3394 [c4287] |
| `InlineEntryBytes` | 16 (nbr, relID); 24 with weight copy | `record.InlineEntryBytes`, `InlineEntryBytesWeighted` | 3386 DECISIONs 4232/4233 |
| `DenseEntryBytes` | 48; 56 with weight copy | `record.DenseEntryBytes`, `DenseEntryBytesWeighted` | 3386 DECISION 4231/4233; 3391 DECISION 4246 |
| `GroupHeaderBytes` | 8 | `record.GroupHeaderBytes` | 3391 DECISION 4246 |
| `InlineAdjBudgetBytes` | 4 096, fixed (does not scale with `PageSize`) | `pagefile.InlineAdjBudgetBytes` | 3386 DECISION 4232; 3394 [c4337] |
| `MaxWeightWidth` (fixed encoding) | 16 | `pagefile.MaxWeightWidth` | gap analysis §13.6 |
| `MaxCopiedWeightWidth` (D18 option) | 8 | `pagefile.MaxCopiedWeightWidth` | 3386 DECISION 4233 |
| `DynUnitBytes` | 64 | `pagefile.DynUnitBytes` | 3386 FINDING 4219 (model); 3394 [c4288] |
| `DynRunHeaderBytes` | 16 | `record.DynRunHeaderBytes` | 3394 [c4288] |
| `BigValueBytes` | 1 024 (UNMEASURED) | `pagefile.BigValueBytes` | 3394 [c4289] |
| `PropBlockMaxBytes` | 2 048 (UNMEASURED) | `pagefile.PropBlockMaxBytes` | 3394 [c4289] |
| `LabelInlineMaxBytes` | 1 024 (256 labels) | `record.LabelInlineMaxBytes` | 3394 [c4284] |
| dense type list | 1 024 B (256 types) | `record.MaxDenseTypes` (= 256) | 3394 [c4284] |
| `SchemaTextInlineMaxBytes` | 512 | `record.SchemaTextInlineMaxBytes` | 3394 [c4293] |
| `BTreeHeaderBytes` | 64 (common 32 + node 32) | `btree.HeaderBytes` | 3394 [c4290] |
| `MaxTreeHeight` | 16 | `btree.MaxTreeHeight` | 3394 [c4290] |
| `MaxTrees` | 4 096 (tree ids 1–4 095; 0 invalid) | `pagefile.MaxTrees` | 3394 [c4291] |
| `IndexPrefixBytes` | 256 | `pagefile.IndexPrefixBytes`, `index.PrefixBytes` | 3394 [c4295] (D21) |
| `IndexHashBytes` / hash | 16 / SHA-256 truncated to 16 B | `pagefile.IndexHashBytes`, `index.HashBytes` | 3394 [c4295] (D21) |
| `TokenRangeIDs` | 64 ids per bitset | `index.TokenRangeIDs` | Neo4j `TokenScanKey` insight, gap analysis §3.3; 3394 [c4286] |
| `TxStreamBits` | 12 | `pagefile.TxStreamBits`, `mvcc.TxStreamBits` | 3390 C9; 3394 [c4283] |
| `MaxUndoStreams` | 4 096 | `pagefile.MaxUndoStreams`, `mvcc.MaxUndoStreams` | 3390 C9; 3394 [c4283] |
| `DefaultUndoStreams` | 1 024 for a bare commit-status table; the paged engine opens 256 streams unless `paged.Options.Streams` is set | `mvcc.DefaultUndoStreams`; `paged.DefaultStreams` | 3390 C9 ("≥ 1024"); task 3449 |
| `TxSeqBits` | 49 | `mvcc.TxSeqBits` | 3394 [c4283] |
| `CommitRingSlots` (RAM, per stream) | 256 (16 B per slot) | `mvcc.CommitRingSlots` | 3390 FINDING 4222 example; C9 |
| `UndoDirEntryBytes` | 32 | `undo.DirEntryBytes` | undo design §2.5; 3394 [c4302] |
| `UndoPageHeaderBytes` | 64 (common 32 + 32) | `undo.PageHeaderBytes` | 3394 [c4302] |
| `UndoRecordFixedBytes` | header 8 + trailer 8 | `undo.FrameBytes` (= 16) | 3394 [c4302] |
| `DefaultUndoSpaceLimit` | 8 GiB (UNMEASURED) | `undo.DefaultUndoSpaceLimit` | undo design §7; 3394 [c4302] |
| `DefaultMaxTxUndoBytes` | `UndoSpaceLimit / 4` (UNMEASURED) | `undo.DefaultMaxTxUndoBytes` | undo design §7 |
| `IdExtentPages` | 1 record page per stream extent | `pagefile.IDKind.ExtentIDs` (127 node ids, 255 relationship ids) | 3390 C16; 3394 [c4300] |
| `FileGrowthBytes` | 8 MiB | `pagefile.FileGrowthBytes` | 3394 [c4301] |
| `DynOpenFraction` | a dynamic page is OPEN while ≥ 64 of its 255 units are free | `record.DynOpenMinFreeUnits` (= 64) | 3394 [c4301] |
| `ScanRingBytes` / `BulkWriteRingBytes` / `PurgeRingBytes` | 256 KiB / 16 MiB / 2 MiB | `pagecache.ScanRingBytes`, `BulkWriteRingBytes`, `PurgeRingBytes` | PostgreSQL `freelist.c:557-606` (REL_18_7), phase1b §4; 3394 |
| `UsageMax` (CLOCK) | 4 | `pagecache.UsageMax` | Neo4j `PageList.MAX_USAGE_COUNT` insight (phase1-neo4j §2.2); 3394 [c4304] |
| `NoCache` (Darwin data files) | ON | `pagefile.DefaultIOMode` = `NoCache` on Darwin | 3384 DECISION 4206 |
| `DirectIO` (Linux data files) | OFF, opt-in; alignment from `statx(STATX_DIOALIGN)` | `pagefile.DefaultIOMode` = `Buffered` on Linux | 3384 DECISION 4206 |
| Race build | `//go:build race` → frames = `make([]uint64, PageCacheBytes/8)` | `store/pagecache/arena_race.go` | 3392 R9 |
| D18 outcome | weight copy = store-creation option, fixed ≤ 8 B | `pagefile.WeightEncoding.Copy` | 3386 DECISION 4233 |
| D19 outcome | accept node-level conflicts; no per-slot stamps | — | 3388 DECISION 4252; [c4305] |
| `FrozenTS` | 0 (commit timestamps are minted from 1) | `mvcc.FrozenTS` | 3385 DECISION 4201 |

### 2.2 Derived constants at `PageSize` = 16 384 [c4275]

| Constant | Formula | Value |
|---|---|---|
| `MaxRecordImageBytes` (`pagefile.MaxRecordImageBytes`) | `PageSize − 256` | 16 128 |
| node slots per page | `floor((PageSize − 32) / 128)` | 127 |
| relationship slots per page | `floor((PageSize − 32) / 64)` | 255 |
| `T(t)` weightless / weight copy | `floor((4096 − 8) / entryBytes)` | 255 / 170 [c4337] |
| dynamic units per page `U` | `floor((PageSize − 32 − B)/64)`, `B = 8·ceil(U/64)` | 255 (bitmap 32 B) |
| largest dynamic run payload | `min(MaxRecordImageBytes, U·64 − 16)` | 16 128 |
| `MaxRelWeightBytes` (codec weight; `record.MaxRelWeightBytes`) [D542, 3423] | `MaxRecordImageBytes − 2 − PropBlockMaxBytes` | 14 078 |
| overflow-chain payload per page (`record.ChainPayloadBytes`) | `PageSize − 48` | 16 336 |
| undo payload per page (`undo.PayloadBytes`) | `PageSize − 64` | 16 320 |
| `MaxUndoRecordBytes` (`undo.MaxRecordBytes`) | `MaxRecordImageBytes + 72` | 16 200 |
| `BTreeMaxEntryBytes` (SLOTTED; `btree.MaxEntryBytes`) | `floor(((PageSize − 64)/4 − 2)/8)·8` | 4 072 |
| `MaxIndexValueBytes` (largest SLOTTED key; `btree.MaxKeyBytes`) | `BTreeMaxEntryBytes − 16` | 4 056 |
| FIXED leaf capacity, dense 48 / 56 B | `floor((PageSize − 64)/W)` | 340 / 291 |
| FIXED internal fan-out, dense (24 + 8 B) | idem, W = 32 | 510 |
| root layer leaf / internal (8 + 8 B) | W = 16 | 1 020 / 1 020 |
| token index leaf (16 + 8 B) / internal (16 + 8 B) | W = 24 | 680 / 680 |
| counts leaf (24 + 16 B) / internal (24 + 8 B) | W = 40 / 32 | 408 / 510 |
| free-id leaf (8 + 8 B) | W = 16 | 1 020 |
| space-map group `G` | `(PageSize − 32)·4` pages | 65 408 pages (1 022 MiB) |
| root-directory pages (index.bin) | `ceil(4096·16 / (PageSize − 32))` | 5 (pages 3–7) |
| undo-directory pages (undo.bin) | `ceil(4096·32 / (PageSize − 32))` | 9 (pages 3–11) |
| `MaxWriteRecordBytes` (WAL credit, §14; `wal.MaxWriteRecordBytes`) | `3·PageSize + 256` | 49 408 |
| `MaxSMORecordBytes` (`wal.MaxSMORecordBytes`) | `(3·MaxTreeHeight + 1)·(PageSize + 24) + 1 024` | 805 016 |
| scan / bulk-write / purge ring | bytes / `PageSize` | 16 / 1 024 / 128 frames |
| growth chunk | `FileGrowthBytes / PageSize` | 512 pages |
| frames per Darwin arm64 VM page (16 KiB) | `16384 / PageSize` | 1: every frame is individually releasable by `MAP_FIXED` (3384 DECISION 4206) |

---

## 3. Store directory, files, creation commit point, format gate

### 3.1 Layout [c4278]

| Path | Content |
|---|---|
| `<store>/wal.control`, `<store>/wal.d/`, `<store>/wal.lock` | WAL control file, segments, lock — segments as in `store/wal/FORMAT.md`; control file version **4** (§3.4) |
| `<store>/pages/nodes.bin` | node records (file kind 1) |
| `<store>/pages/rels.bin` | relationship records (file kind 2) |
| `<store>/pages/props.bin` | dynamic runs and overflow chains (file kind 3) |
| `<store>/pages/dense.bin` | dense adjacency: root layer + per-node sub-trees (file kind 4) |
| `<store>/pages/index.bin` | every other B+tree: tokens, schema, user keys, token index, property/relationship indexes, counts, statistics, free ids (file kind 5) |
| `<store>/pages/undo.bin` | undo streams (file kind 6) |

Files are opened with `O_NOFOLLOW` (`store/pagefile/nofollow_unix.go`), mode 0600, directory 0700. `NoCache` (`F_NOCACHE`) is set on every data-file descriptor on Darwin; `DirectIO` is off by default on Linux (3384 DECISION 4206). The WAL files follow `store/wal`'s own I/O policy.

### 3.2 Creation commit point [c4279]
A durable store is created by the bulk builder (`store/bulk.Build`); `store.OpenCtx` on an absent or empty directory runs it with no input. The builder takes the lock of the store, `<store>/wal.lock`, before it checks that the directory is empty, and holds it until the creation has ended; when the creation fails it removes only the files it made [rmp #3993].
1. Create the staging directory `<store>/.bulk-build/` (`bulk.StagingDirName`) and, inside it, the WAL (`wal.control` version 4, `wal.d/`, `wal.lock`); the control file mints the store id and the lineage. `fsync(<store>)` right after the staging directory is created: **it is the mark of a creation that has not committed**, and must be durable before any data file gets its name in step 2 [rmp #4044]. Then `fsync` the parent of `<store>`: the mark is in the directory before its name is made durable, so a directory whose name was lost in a failed fsync (§15.7 step 2a) is never taken for an empty one [rmp #4053].
2. `pagefile.Create`: remove a leftover `pages.tmp/`; create `<store>/pages.tmp/` (0700) and the six files with `O_EXCL|O_NOFOLLOW` (0600); write page 0 (§5.1, with the stamp of checkpoint 1, §5.5) and page 1 (§5.2, all slots 0, page LSN 0) of each; `fsync` each file; `fsync` `pages.tmp/`; `rename(pages.tmp, pages)`; `fsync(<store>)`.
3. Build and checkpoint the store through the staging WAL.
4. Rename `.bulk-build/wal.d` to `<store>/wal.d`, `fsync(<store>)`; rename `.bulk-build/wal.control` to `<store>/wal.control`, `fsync(<store>)`. **The durable rename of the control file is the commit point.** Then remove `.bulk-build/`; when a crash prevents that, the next open does it.

A creation that fails cleans up in an order that keeps the mark until the end: it moves a control file already published back into `.bulk-build/` and syncs, removes `wal.d/`, `pages/` and `pages.tmp/`, syncs `<store>`, and removes `.bulk-build/` last. When a step fails, `.bulk-build/` stays [rmp #4044]. When the fsync of the parent failed, a directory that the creation made is renamed to `<store>.failed-<number>` and removed there; one that existed before keeps `.bulk-build/` [rmp #4053]. One case is left: when the last sync of a creation, the move of the control file back and then the power fail one after the other, the open can report a store that lost its control file; no commit is concerned.

An in-memory graph (`lpg.New`, D3a) uses the same layout in a temporary directory: the WAL is created first, then the data files (`pagefile.Create`); nothing is fsynced, and the directory is deleted at Close.

### 3.3 Open gate [c4279]
`store.OpenCtx` classifies the directory before it writes anything (`store/paged_open.go`, D632):

| State found | Meaning | Action |
|---|---|---|
| a directory `.migration-*`, whatever else is there | a store that a migration has not published, or whose name may not be durable [rmp #4093] | refused with an error wrapping `store.ErrMigrationUnfinished`; another run of `cmd/gograph-migrate` finishes it |
| control v4 + `pages/` | paged store | open (§15.7); a leftover `pages.tmp/`, `.bulk-build/` or `.unfinished-copy/` is removed once every check has passed. When `.bulk-build/` or `.unfinished-copy/` is there, the process that published `wal.control` may have died in the fsync of its name, so Open first publishes the control file anew, with the same content [rmp #4053] |
| control v3, or `formatMajor` 1 in page 0 | store of a development build before format 2.0; no released version wrote one [rmp #3996] | refused with `*store.LegacyFormatError`, which says that no conversion exists |
| control absent + `.bulk-build/` or `pages.tmp/`, unless the next row applies | uncommitted creation | refused with `*store.UncommittedStoreError` (wraps `store.ErrUncommittedStore`); never repaired |
| control absent + `.unfinished-copy/` | a backup or a repaired copy that was cut (§15.10) [rmp #4045] | refused with `*store.UncommittedStoreError`, whose `Copy` is set |
| control absent + `wal.d/` while `.bulk-build/wal.control` is absent too, or + `pages/` without `.bulk-build/` [rmp #3995] | lost control file of a committed store: step 4 of §3.2 moves the control file last, and `.bulk-build/` is durable before `pages/` exists | refused with an error wrapping `store.ErrCorruption` that says what is missing |
| control v4 + no `pages/` | lost data files | refused with an error wrapping `store.ErrCorruption` |
| control absent + `wal` that is empty, cut in its first frame, or begins with the seal, without `snapshot/` | the remainder of an interrupted copy: every segmented store has a sealed `wal` beside `wal.control` and `wal.d/` [rmp #4081] | refused with an error wrapping `store.ErrCorruption` |
| control v1/v2, or any other single-file WAL without a control file | legacy store (snapshot + WAL ≤ v4) | refused with `*store.LegacyFormatError` (wraps `store.ErrLegacyFormat`), whose message names `cmd/gograph-migrate` |
| none of the above | no store | while `DIR.migrating`, `DIR.v2-backup` or `DIR.restoring` stands beside it: refused with `*store.DataBesideError` (wraps `store.ErrDataBeside`) [rmp #4081]; an absent or empty directory: a new, empty store is created (§3.2); any other content: refused with `bulk.ErrTargetNotEmpty` |

When the directory holds an incomplete store and a lock file, the gate classifies it again under the lock; a creation that is still running gives `wal.ErrWALLocked` [rmp #3993].

In a v4 store every WAL frame has version 6 and every segment header version 3; another version with a right checksum is a format error (`pagefile.ErrFormat`). A v6 frame is never accepted under a v1/v2 control file (`wal.ErrEngineMismatch`).

### 3.4 Control file (256 B, one sector) [rmp #3996]

| Off | Width | Type | Field | Meaning |
|---|---|---|---|---|
| 0 | 4 | [4]u8 | `magic` | `GGCT` |
| 4 | 2 | u16 | `version` | 4 |
| 6 | 2 | u16 | `size` | 256 |
| 8 | 8 | u64 | `storeID` | random, minted at creation, non-zero |
| 16 | 8 | u64 | `lineage` | random, minted at creation, and anew when a copy or a backup becomes a store of its own (§5.6) |
| 24 | 8 | u64 | `checkpointSeq` | 1 at creation, + 1 per checkpoint |
| 32 | 8 | u64 | `incompat` | feature flags; a build refuses a store with one it does not know. Bit 0 `NO_PAIR_COUNTS`: the counters of kinds 4 and 5 are stale (§12.7) [rmp #4247]. The other bits are not defined |
| 40 | 16 | — | reserved | 0 |
| 56 | 8 | u64 | `oldestRetainedPos` | first position of the oldest retained segment |
| 64 | 8 | u64 | `prevFramePosAtOR` | position of the frame before it, `2^64−1` for none |
| 72 | 8 | u64 | `checkpointRedoPos` | P0 |
| 80 | 8 | u64 | `durableFloor` | end of the last CHECKPOINT record: the log was durable to there (§14.8). At least `checkpointRedoPos`; 0 before the first checkpoint |
| 88 | 8 | i64 | `createdUnixNano` | diagnostic |
| 96 | 32 | — | `selfInode` u64, `selfBirthSec` i64, `selfModSec` i64, `selfBirthNsec` u32, `selfModNsec` u32 | identity of this control file: inode, birth time and modification time (§5.6) |
| 128 | 1 | u8 | `selfValid` | 1: the file system gave all three; 0: identity unknown |
| 129 | 1 | u8 | `checksumAlgo` | 0 = CRC32C, for pages, stamps and WAL; any other value is refused |
| 130 | 122 | — | reserved | 0 |
| 252 | 4 | u32 | `crc32c` | of bytes [0, 252), always CRC32C |

A wrong length or checksum is corruption (`wal.ErrControlCorrupt`). **Every later version keeps this rule:** bytes 0–7 are magic, version and size, and the last 4 bytes of the length in `size` are the CRC32C of all bytes before them. A build checks that before it reports a version it does not know, so a flipped bit in the version is corruption and not a newer version. A newer version, an unknown flag or algorithm, and a non-zero reserved byte are format errors. The file is written as a temporary file, fsynced, renamed, and the directory fsynced. Versions 1 and 2 (64 B) belong to the legacy store, version 3 to development builds.

**Publication.** (1) Create the temporary file. (2) Set its modification time to the later of the clock and its birth time + 1 ms, and read its identity as the file system stored it. (3) Write the 256 bytes with these values. (4) Set the modification time again, because the write changed it, and compare; when it differs, write the file again with `selfValid` = 0. (5) Fsync, rename, fsync the directory. The rename keeps all three values. **An error at or after the rename stops the store**: either file may be the one on the disk. An error before it only fails the checkpoint.

---

## 4. Common page header and page types

### 4.1 Common header (32 B, every page) [c4276]

| Off | Width | Type | Field | Meaning |
|---|---|---|---|---|
| 0 | 8 | u64 | `pageLSN` | end position of the last WAL record applied to the page (§14.1); 0 = never modified by a record |
| 8 | 4 | u32 | `crc32c` | §4.3 |
| 12 | 1 | u8 | `pageType` | §4.2 |
| 13 | 1 | u8 | `formatVersion` | 1 |
| 14 | 2 | u16 | `pageFlags` | 0 (reserved) |
| 16 | 8 | u64 | `owner` | per type (§4.2); 0 when unused |
| 24 | 2 | u16 | `lower` | start of the free hole; 0 when the type has no hole |
| 26 | 2 | u16 | `upper` | end of the free hole (exclusive); 0 when no hole |
| 28 | 2 | u16 | `itemCount` | entries / records in the page; 0 when unused |
| 30 | 2 | u16 | reserved | 0 |

Invariant: when `lower < upper`, bytes `[lower, upper)` are zero (FPI hole elision, §14.3).

### 4.2 Page types

| Code | Type | Files | `owner` | Hole |
|---|---|---|---|---|
| 0 | (all-zero page only) | all | — | — |
| 1 | FILE_HEADER | all, page 0 | 0 | none |
| 2 | META | all, page 1 | 0 | none |
| 3 | SPACE_MAP | props, dense, index, undo | group number g | none |
| 4 | NODE_RECORDS | nodes | 0 | none |
| 5 | REL_RECORDS | rels | 0 | none |
| 6 | DYNAMIC | props | 0 | none |
| 7 | OVERFLOW | props | owning record id (diagnostic) | `[48 + used, PageSize)` |
| 8 | UNDO | undo | stream id | `[lower, PageSize)` |
| 9 | UNDO_DIRECTORY | undo | directory page index | none |
| 10 | ROOT_DIRECTORY | index | directory page index | none |
| 11 | BTREE_LEAF | dense, index | tree id (index.bin); node id for dense sub-tree pages; `2^64−1` for root-layer pages | FIXED: `[64 + n·W, PageSize)`; SLOTTED: `[lower, upper)` |
| 12 | BTREE_INTERNAL | dense, index | as leaf | as leaf |

### 4.3 CRC32C (3392 R8) [c4276]
`crc32c = CRC32C-Castagnoli(LE64(storeID) ‖ page[0:8] ‖ page[12:PageSize] ‖ LE64(pageNo) ‖ u8(fileKind))`. Page 0 is covered up to byte 4 096 only (§5.1) and does not start from the store id, because it carries it. A page of another store fails the checksum [rmp #3996]. The field excludes itself; page number and file kind detect a page written at the wrong offset or into the wrong file (PostgreSQL mixes the block number into its checksum, `pg_checksum_page(page, blkno)`, `bufpage.c:110`). It is computed on the private write-back copy after the page LSN is set, and verified when a frame is filled from disk under X, never in an optimistic section. A page that is not all-zero and fails the CRC is corruption (typed error, fail-stop), except as §15.7 states for redo.

### 4.4 Structural validation at fill
Under the filling X latch, after the CRC: `pageType` valid for the file and position (§5.3), `formatVersion = 1`, `lower ≤ upper ≤ PageSize` and both multiples of 8 (or both 0), `itemCount` within the type's capacity, type-header invariants of §6–§13. Failure = corruption.

---

## 5. File header, meta page, fixed positions

### 5.1 Page 0 — file header [c4278] [rmp #3996]
Bytes [0, 4 096) are the header: written once before the creation commit point, never rewritten, covered by the page checksum. Bytes [4 096, 12 288) hold the two checkpoint stamps (§5.5), which have checksums of their own. Bytes [12 288, 16 384) are reserved (0). Common header with `pageType = 1`, `pageLSN = 0`. Every store-wide decoding parameter is repeated in all six files; open compares each file against the compiled constants and against the other files; any mismatch is a typed format error.

| Off | Width | Type | Field | Value / meaning |
|---|---|---|---|---|
| 32 | 4 | [4]u8 | `magic` | ASCII `GGPF` |
| 36 | 2 | u16 | `formatMajor` | 2 |
| 38 | 2 | u16 | `formatMinor` | the development revision of 2.0 (§2.1). Open requires equality. The release sets it to 0, and from then on it is information only |
| 40 | 4 | u32 | `pageSize` | 16 384; must equal `PageSize` (3392 R3) |
| 44 | 1 | u8 | `fileKind` | 1–6 (§3.1) |
| 45 | 3 | — | reserved | 0 |
| 48 | 8 | u64 | `storeID` | equals the control file store id; non-zero |
| 56 | 8 | i64 | `createdUnixNano` | diagnostic |
| 64 | 2 | u16 | `nodeSlotBytes` | 128 |
| 66 | 2 | u16 | `relSlotBytes` | 64 |
| 68 | 2 | u16 | `dynUnitBytes` | 64 |
| 70 | 2 | u16 | `inlineAdjBudget` | 4 096 |
| 72 | 1 | u8 | `weightKind` | 0 none, 1 fixed, 2 codec (§9.2) |
| 73 | 1 | u8 | `weightWidth` | 1–16 when fixed, else 0 |
| 74 | 1 | u8 | `weightCopy` | 1 = D18 copy into adjacency entries (only fixed ≤ 8), else 0 |
| 75 | 1 | u8 | `txStreamBits` | 12 |
| 76 | 2 | u16 | `maxUndoStreams` | 4 096 |
| 78 | 2 | u16 | `maxTrees` | 4 096 |
| 80 | 4 | u32 | `maxRecordImageBytes` | 16 128 |
| 84 | 4 | u32 | `bigValueBytes` | 1 024 |
| 88 | 4 | u32 | `propBlockMaxBytes` | 2 048 |
| 92 | 2 | u16 | `indexPrefixBytes` | 256 |
| 94 | 1 | u8 | `indexHashBytes` | 16 |
| 95 | 1 | u8 | `indexHashAlgo` | 1 = SHA-256 |
| 96 | 1 | u8 | `keyCodecLen` | bytes of `keyCodecName`; 0 = the codec has no name |
| 97 | 1 | u8 | `weightCodecLen` | bytes of `weightCodecName`; 0 = no weights, or no name |
| 98 | 1 | u8 | `checksumAlgo` | 0 = CRC32C, as in the control file |
| 99 | 29 | — | reserved | 0 |
| 128 | 64 | []u8 | `keyCodecName` | UTF-8, zero padded |
| 192 | 64 | []u8 | `weightCodecName` | UTF-8, zero padded |
| 256 | 3 840 | — | reserved | 0 |

**Codec names.** A codec names its wire form through `codec.Named`; every built-in codec does (`gograph/string-u32`, `gograph/varint`, `gograph/uvarint`, `gograph/uuid`, `gograph/float64-le`, `gograph/float32-le`). Open refuses a store whose names differ from those of the caller's codecs, a name on one side only included, with `*store.CodecMismatchError`. Two codecs without names are accepted: the store cannot tell them apart.

### 5.2 Page 1 — meta page (mutable, WAL-logged) [c4278]
Common header with `pageType = 2`. Bytes 32–63 reserved (0). Bytes `[64, 576)` = 64 `u64` meta slots; bytes `[576, PageSize)` reserved (0). Slots change only through `META_SET` ops inside WAL records (§14), with page-LSN guard and FPI; there is no second copy (bbolt double buffering rejected [c4278]).

| File | Slot | Meaning |
|---|---|---|
| nodes.bin | 0 | `idHighWater`: every node id ≥ it was never allocated; 0 on a fresh store (no id allocated; id 0 is reserved, §5.4) |
| rels.bin | 0 | `idHighWater` for relationship ids; 0 on a fresh store (id 0 is reserved, §5.4) |
| dense.bin | 0 | root-layer tree root page (0 = no dense node yet) |
| index.bin | 0 | label token id high-water |
| index.bin | 1 | relationship-type token id high-water |
| index.bin | 2 | property-key token id high-water |
| index.bin | 3 | schema id high-water |
| index.bin | 4 | user tree id high-water (first user tree id = 16) |
| index.bin | 5 | `statsGeneration`: the current statistics generation (§12.8); 0 = no set persisted [D545, 3443] |
| index.bin | 6 | `synthKeyHighWater`: the largest synthetic node-key value that may have been handed out; 0 = none [D585, 3488] |
| index.bin | 16–23 | bulk-load anchors: each names the anchor page — the first page of the highest level built so far — of one bulk load of an index.bin tree not yet published or fully aborted; 0 = free. Slots 7, 9–15 and 24–63 are unused (0) [3744] |
| props.bin | 0 | `statsPendingChain`: head page of the statistics chain being written (§12.8); 0 = none [D545, 3443] |
| props, dense, index, undo | 8 | `mapGroups`: number of space-map groups whose SPACE_MAP page exists; 1 at creation [rmp #3996] |

**Synthetic node-key high-water** [D585, 3488]. **No longer used by the engine [4246]:** the nodes that Cypher creates have no stored key (§12.4). The slot, its value and this rule stay, for stores that hold such keys and for a caller of `paged.Tx.NextSynthKeyValue`. The Cypher engine of earlier versions gave every node its CREATE or MERGE made a hidden user key `__cx_<hex>` or `__cx_merge_<hex>`, whose value it draws from one sequence per graph. Each undo stream takes a block of `SynthKeyBlock` = 1 024 consecutive values from the sequence and hands them out in order, so concurrent writers mint keys in disjoint ranges [D599]; the key bytes are unchanged. Slot 6 bounds that sequence: no value above it has been handed out. Before a key whose value exceeds the slot is written, one redo-only `SYS` record (sysKind 2 META_SET, txid 0, §14.5) raises the slot to the requested value rounded up to a multiple of `SynthKeyBlock` = 1 024 — the engine requests the newest value taken from the sequence plus one block per undo stream, so writers starting blocks together share one record [D599] — and the WAL is synced through that record; only then is the key written. An open (crash recovery included) starts the sequence at the slot's value, so a key is never handed out twice over the store's life; a crash or a reopen skips the unused rest of every stream's block and of the last reserved block, never reusing a value. A `__cx_` key written through the lpg API, outside the sequence, does not raise the slot; the engine's mint probe skips a key the store already holds.

**Bulk-load anchors** [3744]. A load of an index.bin tree holds one anchor slot for its duration. At most 8 loads run at once per store; a further load waits, bounded by its context. The `SMO` that initialises the first page of a level also sets the slot to that page (`META_SET`). Every page of the load is then reachable from the slot through the leftmost child of each level's first page and the right-sibling links, each written in the record that initialises the page. The publishing root-grow `SMO` clears the slot. An aborted load marks its pages RETIRED (`SYS PAGE_RETIRE`), then clears the slot in a redo-only `SYS` record (sysKind META_SET, txid 0, §14.5), and only then hands the pages to the reclaimer. A slot left set — by a crash, a fail-stop or a failed abort — is resolved by the next Open (§15.7 step 7a). dense.bin loads are not anchored: only the bulk builder runs them, before the creation commit point (§3.2). A slot whose abort could not retire its pages without stopping the store stays set; the next bulk load retries the retirement before it takes a slot (`btree.ErrNoAnchorSlot` when every slot is lost and the retries fail), and Open retires it otherwise. An anchor equal to its tree's current root is corruption.

### 5.3 Fixed page positions

| File | Page | Content |
|---|---|---|
| all | 0 | FILE_HEADER |
| all | 1 | META |
| nodes.bin, rels.bin | ≥ 2 | record pages: page = `2 + id / perPage`, slot = `id % perPage` |
| props, dense, index, undo | 2 and `g·G` (g ≥ 1) | SPACE_MAP of group g (§6) |
| index.bin | 3–7 | ROOT_DIRECTORY (§12.1) |
| undo.bin | 3–11 | UNDO_DIRECTORY (§13.2) |

These positions are reserved by rule, whatever the space map says; the allocator never returns them.

### 5.4 Id high-water and extents [c4300]
**Record pages** [rmp #3996]. The record that raises `idHighWater` from a to b also initialises, as `WILL_INIT` blocks, the record pages `[2 + ceil(a/perPage), 2 + ceil(b/perPage))`. More than 200 pages take several records, each raising the slot part of the way. A raise that overtakes a smaller one initialises the pages of both; the other finds the slot raised and logs nothing. It latches the meta page before the new pages, outside the order of §15.1: no writer can hold a page above the high-water, and a reader that fills one waits for no other latch. The bulk builder writes the pages without a node, in the gaps between preserved ids and in the unused rest of a label's id range, with their header, and puts the ids of the gaps into the free-id tree (§12.9).

A writing transaction's undo stream takes fresh ids in extents of `IdExtentPages` = 1 whole record page (127 node ids, 255 relationship ids), aligned to the page, by one `META_SET` advancing `idHighWater` (3390 C16: concurrent creators write disjoint record pages and distinct token-index bitset words). Reused ids come from the free-id trees (§12.9). A crash leaks at most one partly used extent per stream; Close returns unused extent ids to the free-id trees. Ids are never handed out twice (3416).

**Reserved id 0** [D550, 3450]. Id 0 is never allocated in either id space, so 0 always means "no node" or "no relationship". The first id is 1: on a fresh store (`idHighWater` = 0) the first extent is `[1, perPage)` and slot 0 of record page 2 stays unused (all-zero, §1.8); the bulk builder assigns ids from 1 and refuses a preserved id 0 or a relationship endpoint 0. No free-id tree entry ever sets the bit of id 0 (§12.9); a free id 0 read back is corruption.

### 5.5 Checkpoint stamps [rmp #3996]
Page 0 of each data file holds two stamps, in slot 0 (byte 4 096) and slot 1 (byte 8 192). Checkpoint `seq` uses slot `seq mod 2`. The rest of each 4 096-byte block is 0.

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 4 | [4]u8 | `magic` = `GGCS` |
| 4 | 2 | u16 | `version` = 1 |
| 6 | 1 | u8 | `fileKind` |
| 7 | 1 | — | reserved, 0 |
| 8 | 8 | u64 | `storeID` |
| 16 | 8 | u64 | `lineage` |
| 24 | 8 | u64 | `seq` |
| 32 | 8 | u64 | `redoPos` (P0 of the checkpoint) |
| 40 | 8 | u64 | `filePages`: size of the file in pages |
| 48 | 76 | — | reserved, 0 |
| 124 | 4 | u32 | `crc32c` of [0, 124) |

A stamp says that every change below `redoPos` was written to this file before the stamp was. The creation writes stamp 1; slot 0 stays zero, which means "never written". A slot with a wrong checksum counts as empty; no crash produces one.

**A checkpoint never writes [0, 4 096) of a data file**, the header, and writes only the 4 096-byte block of its own slot. The data files are therefore written in whole pages or in aligned blocks of 4 096 bytes. On Linux `DirectIO` is enabled only when the alignment that `statx` reports divides 4 096.

**Crash safety.** Let c be the sequence of the control file on disk. The checkpoint in progress is c + 1 and writes slot (c + 1) mod 2; slot c is in another block and stays intact. A stamp lies in one sector, so its slot holds the old content or the new stamp. Before the control file c + 1 is durable, slot c is valid, and a stamp c + 1 names a redo point up to which the log was made durable before the stamp was written. After it, slot c + 1 of every file has been fsynced. A second attempt after an error before the rename writes the same slot again.

**Checks at open**, over the slots with the `lineage` of the control file:

* at least one has `seq` ≥ `checkpointSeq`; otherwise the file is older than the control file;
* of these, the one with the lowest `seq` has `redoPos` ≥ P0 and `filePages` at most the size of the file;
* no slot has a `redoPos` above the end of the log (§14.8, W4).

A failure of the first two is `*store.MixedFilesError`, of the third `*store.LogDamageError`. Slots of another lineage are ignored.

### 5.6 Copies of the directory [rmp #3996]
**Shared files.** When a data file or a WAL segment has more than one hard link, Open refuses the store with `*store.SharedFilesError`: two directories would write the same file in place.

**Detection.** The directory is a copy when `selfValid` is 0, when the file system gives no inode, birth time or modification time, when one of them differs from the recorded value, or when `wal.control` has more than one link. A crash, a restart, a rename of the directory and a snapshot of the whole volume keep the identity.

**First open of a copy.** Open reads every page of the six files before redo and before it writes anything:

* a page whose LSN is above the end of the log refuses the store (`*store.MixedFilesError`): the log lacks its changes;
* a page with a wrong checksum is remembered (at most 65 536). Redo must rebuild it from an image or an INIT; one that remains bad afterwards refuses the store;
* a page of zeros is accepted here; §1.8 holds at read, with the bounds set after redo.

It then mints a new `lineage` and runs the end-of-recovery checkpoint, which records the new identity, so the next open does not read the pages again.

**Why a copy of an open store is refused or right**, when it is detected and the tool reads each file from front to back. The stamps prove that every change below P0 is in the copied pages. The rules of §14.8 prove that the log is complete from P0 to its end V. The scan proves that no page is newer than V. A page torn by the copy holds a change above P0, whose first record after P0 is an image. Redo therefore gives the state at V.

**Not detected:** files put back in place over the same store with their times kept (`cp -p`, `rsync -a --inplace`) when no checkpoint ran between the copy and the restore. Inode, birth time, modification time and content are then those of the original. A restore goes into an empty directory.

---

## 6. Space map (free-page map) [c4301]

* Files props.bin, dense.bin, index.bin, undo.bin. Group g covers pages `[g·G, (g+1)·G)`, `G = 65 408`. Its SPACE_MAP page is page 2 when g = 0, page `g·G` when g ≥ 1.
* Page layout: common header (`owner` = g), then 2 bits per page of the group starting at byte 32: page `g·G + i` uses bits `2·(i mod 4)` of byte `32 + i/4`.
* Codes: `0` FREE, `1` ALLOCATED, `2` OPEN (a DYNAMIC page with ≥ 1/4 free units, accepting new runs), `3` RETIRED [D542, 3436]: a B+tree page (dense.bin, index.bin) unlinked from its tree, or a chain page (props.bin) of a retired statistics generation (§12.8) [D545, 3443] or of a large record version that purge is dropping (§15.6) [4057], and not yet free. The allocator takes FREE pages only, so a RETIRED page is never handed out.
* The map page of group 0 is written at creation. Before the first allocation in a group g ≥ `mapGroups` (meta slot 8), one `SYS` record (sysKind 10 `MAP_INIT`) initialises its map page and sets the slot to g + 1 [rmp #3996]. A map page of zeros would read as "every page FREE", and live pages would be handed out; it is corruption (§1.8).
* Allocation: the bit changes in the **same WAL record** as the `INIT` of the page (op `MAP_SET`), so a crash never leaks a page: a page a bulk load builds before its publishing root-grow is, on index.bin, reachable from a bulk-load anchor slot from the record that allocates it (§5.2), and Open retires what an anchor still names (§15.7). dense.bin bulk loads run only before the creation commit point (§3.2). Per-stream batches (3390 C16) are RAM reservations of FREE pages taken from distinct groups; the map page X latch is held only for the bit change.
* Free: a page freed by purge or B+tree merge returns to FREE only after purge has passed the commit ts of the transaction that freed it (3436), in a `PURGE` or `SYS` record.
* Retirement [D542, 3436]: the record that unlinks a B+tree page also sets its field ALLOCATED → RETIRED (§11.5); a `SYS PAGE_FREE` record sets RETIRED → FREE once no reader can hold the page number. The space maps are therefore the durable retired list: after recovery the reclaimer scans the SPACE_MAP pages of dense.bin, index.bin and props.bin [D545, 3443] (one per 1 022 MiB of file) and queues every RETIRED page (§15.7).
* Dynamic-page retirement [D542, 3436]: when purge frees the last run of a DYNAMIC page, the same `PURGE REMOVE` record applies `DYN_RETIRE` to the page (§10.1, §14.4) and sets its field OPEN/ALLOCATED → FREE. Under churn every emptied dynamic page returns to FREE.
* Growth: when allocation needs a page ≥ EOF, the file is extended by `FileGrowthBytes` (8 MiB) with `ftruncate`; reads past EOF are all-zero; the checkpoint `fsync` covers the size change.
* Reserve of undo.bin [rmp #4091]: a writer gets one of the last pages of the file, one for each stream and at most 256, only after the file has grown. While it cannot grow, only a rollback gets them, for the no-flip records of §13.3 that it owes to purge. They are FREE pages: the format has no field for the reserve, and a store that an older build wrote needs no change.

---

## 7. MVCC record header, stamps, txids, epoch

### 7.1 Record header (24 B) [c4282]
Leads every versioned record: node record, relationship record, dense entry value, schema record value, user-key (ID_BY_KEY) entry value.

| Off | Width | Type | Field | Meaning |
|---|---|---|---|---|
| 0 | 8 | u64 | `stamp` | commit ts (1 ≤ ts < 2^63), `FrozenTS` = 0, or txid (bit 63 set) while uncommitted |
| 8 | 8 | u64 | `undoPtr` | PagePtr into undo.bin of the undo record holding the previous version; 0 = none |
| 16 | 4 | u32 | `cid` | per-transaction write sequence (gap analysis §13.7), from 1 |
| 20 | 1 | u8 | `flags` | bit 0 `IN_USE`, 1 `DELETED`, 2 `INSERTED`, 3 `HAS_DYN`, 4 `HAS_DENSE`, 5–7 reserved 0 |
| 21 | 3 | u24 | `epoch` | id epoch of an id-addressed record (node, relationship); 0 for other records |

Word 2 as a u64: bits 0–31 `cid`, 32–39 `flags`, 40–63 `epoch`. `INSERTED`: the version created the record (its predecessor is "absent", undo design §1). `DELETED`: delete stamp (tombstone until purge). `AbortedTS` (`^0`) is never written to a page.

### 7.2 Visibility inputs
A reader resolves `stamp` through the commit-status table (RAM, undo design §3.1, 3390 C9) and follows `undoPtr` to older versions; the undo record's `kind` and `txid` are checked against the resolved stamp (fail-stop on mismatch, undo design §2.4).

### 7.3 Txid layout [c4283]

| Bits | Field |
|---|---|
| 63 | 1 (`TxIDBase`) |
| 62 | `ImplicitTxBit` (`graph/mvcc/mvcc.go`) |
| 61 | `BoundedTxBit` |
| 60–49 | undo stream id (12 bits, 0–4 095) |
| 48–0 | per-stream sequence (49 bits, from 1) |

* The txid is assigned at the transaction's first write, when it acquires its stream (3390 C9; `TX_BEGIN`, §14.5). The commit-status ring slot is `ring[stream][seq mod CommitRingSlots]` (RAM).
* I5 per stream: the CHECKPOINT record carries every stream's sequence high-water; recovery sets `next(s) = max(hw[s], max seq of stream s in the scanned WAL) + 1`. Sequence exhaustion is a typed error, never a wrap.

### 7.4 Stamp hint rule (undo design §5, 3390 C11) [c4316]
A goroutine that already holds S or X on the page for another purpose (its own write, the write-back copy, purge) may CAS `stamp` txid → commit ts after resolving COMMITTED, or txid → `FrozenTS` after resolving "absent". ABORTING/ABORTED stamps are never rewritten; undo pages are never hinted; readers never latch to hint. A hint is never WAL-logged, never dirties a clean frame, and does not bump the frame version.

### 7.5 Id epoch (task 3436) [c4282]
`epoch` (header bits 40–63) of node and relationship records is incremented when a freed id is reused; purge zeroes a freed slot **except** `epoch`. Purge of a rolled-back insert also increments the free slot's `epoch` in the `PURGE REMOVE` record that sets the id's free bit (§15.6) [D558, 3436], so one rolled-back life advances `epoch` by two. Caches that outlive a snapshot key on (id, epoch). Ids are reused in ascending order with a rotating cursor (§12.9), so two reuses of one slot are a full free-set pass apart. A node id whose slot is left free with the last epoch, 2^24 − 1, is not freed: purge writes the same record without the free-id leaf, so no two lives of a node id have the same epoch, and the key derived from it (§12.4) names one node. The slot stays unused. A relationship id goes on with epoch 0 [4246].

---

## 8. Node store (nodes.bin)

### 8.1 Record page
Common header `pageType = 4`; slots at `32 + i·128`, i = 0…126; bytes `[16 288, 16 384)` zero. A slot with `IN_USE = 0` is free (all zero except `epoch`).

### 8.2 Node slot (128 B) [c4284]

| Off | Width | Type | Field | Meaning |
|---|---|---|---|---|
| 0 | 24 | — | record header | §7.1 |
| 24 | 2 | u16 | `labelCount` | number of labels |
| 26 | 2 | u16 | `bodyBytes` | body length (inline or in the run) |
| 28 | 2 | u16 | `bodyFlags` | bit 0 `LABELS_CHAIN`, 1 `PROPS_CHAIN`, 2 `DENSE_ALL`; rest 0 |
| 30 | 2 | u16 | reserved | 0 |
| 32 | 96 | — | body or dynRef | `HAS_DYN = 0`: body `[32, 32 + bodyBytes)`, rest zero. `HAS_DYN = 1`: `[32,40)` = dynRef PagePtr (§10.1), rest zero |

The body is either wholly inline (`bodyBytes ≤ 96`) or wholly in one dynamic run (`bodyBytes ≤ MaxRecordImageBytes`).

### 8.3 Node body

| Section | Layout |
|---|---|
| body header (8 B) | `propBytes u32` (property-block length, or 16 when `PROPS_CHAIN`) \| `groupCount u16` \| `denseTypeCount u16` |
| labels | `labelCount × u32` label token ids, sorted ascending, pad8; when `LABELS_CHAIN`: `chainRef PagePtr u64` + `totalBytes u64` (labels > 1 024 B) |
| dense types | `denseTypeCount × u32` relationship-type ids held dense, sorted ascending, pad8; omitted when `DENSE_ALL` (> 256 dense types: consult the dense tree for every type) |
| property block | §8.4, pad8; when `PROPS_CHAIN`: `chainRef u64` + `totalBytes u64` |
| adjacency groups | `groupCount` groups (§8.5), sorted by type id ascending |

### 8.4 Property block
Sequence of entries sorted by key id ascending: `keyID uvarint` + value in VE1 (§10.4). A value whose VE1 encoding exceeds `BigValueBytes` is stored out of line: kind byte `| 0x80`, then `chainRef u64` + `totalBytes u64` (unaligned inside the block). A block longer than `PropBlockMaxBytes` after that rule is stored whole in a chain (`PROPS_CHAIN`); a chained block's `totalBytes` is always > `PropBlockMaxBytes` and an unchained block is always ≤ it. The same block format and the same chaining rule are used by relationships (§9.1 `PROPS_CHAIN`) [D542, 3423].

### 8.5 Inline adjacency group (3391 changes 1, 3, 4) [c4323] [c4325] [c4326]

Group header (u64):

| Bits | Field |
|---|---|
| 0–31 | relationship type id |
| 32–41 | `nOut` (0–1 023) |
| 42–51 | `nLoop` |
| 52–61 | `nIn` |
| 62–63 | reserved 0 |

Followed by `nOut + nLoop + nIn` entries in three segments **OUT, LOOP, IN**, each sorted by `(nbr, relID)` ascending:

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 8 | u64 | `nbr` (for LOOP: the owning node) |
| 8 | 8 | u64 | `relID` |
| 16 | 8 | — | weight, only when `weightCopy = 1`: the fixed-width encoding zero-padded to 8 B |

A self-loop is **one** LOOP entry. Directed cursors return LOOP entries for OUT and for IN; BOTH returns each once. Canonical emission order `(type, dir, nbr, relID)` is identical to the dense sub-tree (§12.10). The whole block is versioned by the node header (D8b; D19 outcome: no per-slot stamps [c4305]). Lookups scan linearly below 16 entries and binary-search above.

### 8.6 Sparse/dense threshold [c4337] [c4327]
`T(t) = floor((InlineAdjBudgetBytes − GroupHeaderBytes) / entryBytes(t))` = **255** (16 B entries) or **170** (24 B). A (node, t) group moves to the dense tree when its entry count `nOut + nLoop + nIn` (a loop once) would exceed `T(t)`. `T(t)` and `entryBytes(t)` are stored in the relationship-type token at creation (§12.2). `InlineAdjBudgetBytes` stays 4 096 at 16 KiB: it caps per-change undo and rewrite cost of the block-versioned group (3386 FINDING 4230). Page-fit guard: when the body would exceed `MaxRecordImageBytes` (16 128), the largest inline group moves to dense first; the section caps (8 + 1 024 + 1 024 + 2 048) plus one full group (4 088) total 8 192 B, so every node can hold at least one full group.

---

## 9. Relationship store (rels.bin)

### 9.1 Record page and slot [c4287]
Common header `pageType = 5`; slots at `32 + i·64`, i = 0…254.

| Off | Width | Type | Field | Meaning |
|---|---|---|---|---|
| 0 | 24 | — | record header | §7.1 |
| 24 | 8 | u64 | `src` | source node id |
| 32 | 8 | u64 | `dst` | destination node id (= `src` for a loop) |
| 40 | 4 | u32 | `type` | relationship type id |
| 44 | 2 | u16 | `propBytes` | inline property-area length (0 when `HAS_DYN`; 16 when `PROPS_CHAIN`) |
| 46 | 1 | u8 | `relFlags` | bit 0 `W_IN_BODY` (weight in the body); bit 1 `PROPS_CHAIN` (property block in an overflow chain) [D542, 3423]; rest 0 |
| 47 | 1 | u8 | `weightBytes` | stored fixed weight width, 0 if none |
| 48 | 16 | — | tail | see below |

Tail:
* `HAS_DYN = 0`: fixed weight at `[48, 48 + pad8(weightBytes))`, then the inline property block (§8.4) in the remaining bytes; a codec weight is stored first in the property area as `uvarint length + bytes`.
* `HAS_DYN = 1`: `[48,56)` dynRef; `[56,64)` fixed weight when width ≤ 8; a wider fixed weight or a codec weight is at the start of the body (`W_IN_BODY`).

Body in a run: `[weight: uvarint length + bytes, if W_IN_BODY]` + property block.

`PROPS_CHAIN` [D542, 3423]: a property block longer than `PropBlockMaxBytes` is stored whole in an overflow chain owned by the relationship id (§10.3), exactly as a node's (§8.4). The property area — inline after the weight, or in the run after the `W_IN_BODY` weight — then holds `chainRef u64` + `totalBytes u64` (16 B, `totalBytes > PropBlockMaxBytes`) instead of the block; inline this fits only a weightless store. With the codec weight bounded by `MaxRelWeightBytes` (14 078 B, §2.2) every relationship body fits one run, so relationships have no body cap. A chain is immutable; a new version may keep its predecessor's chain, and purge frees a chain only when no newer version references it (§15.6).

### 9.2 Weight encodings (gap analysis §13.6, D18) [c4287]
`weightKind` in the file header: `none`; `fixed(width)` with width 1–16 (W pointer-free, fixed-size); `codec` (`txn.WeightCodec[W]` bytes). Reopening with another encoding is a typed error. `weightCopy = 1` (allowed only for `fixed` width ≤ 8) copies the weight into both endpoints' adjacency entries (inline 24 B, dense 56 B); a weight change rewrites the relationship record and both entries in one transaction.

### 9.3 Relationship id reuse invariant (3391 change 5) [c4327]
A relationship id is reused only after purge of the deleting transaction has passed the MVCC horizon, so a dense key `(type, dir, nbr, relID)` is never re-inserted while a deleted entry with the same key is still visible.

---

## 10. Dynamic and overflow store (props.bin), value encoding

### 10.1 Dynamic page [c4288]

| Off | Width | Field |
|---|---|---|
| 0 | 32 | common header, `pageType = 6`, `itemCount` = runs in page |
| 32 | 32 | unit bitmap: bit u (byte `32 + u/8`, bit `u mod 8`) = 1 when unit u is used; bit 255 = 0, except RETIRED (below) |
| 64 | 255 × 64 | units; unit u at `64 + 64·u` |

A run occupies `n` contiguous units within the page; `dynRef = PagePtr(page, 64 + 64·firstUnit)`.

Run header (16 B):

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 8 | u64 | `ownerID` (node or relationship id); readers verify it equals the referencing record's id |
| 8 | 2 | u16 | `unitCount` |
| 10 | 2 | u16 | `payloadBytes` |
| 12 | 1 | u8 | `ownerKind` (1 node body, 2 relationship body, 3 head run of a packed chain, §10.5 [D629, 3524]) |
| 13 | 3 | — | reserved 0 |

RETIRED dynamic page [D542, 3436]: bitmap bit 255 = 1 with every unit bit 0, `itemCount` = 0, header still DYNAMIC (a written page must keep a valid page type, §4.4). It is set only by `DYN_RETIRE` (§14.4) in the `PURGE REMOVE` record that frees the page's last run and sets its space-map field to FREE (§6). A run reference to a RETIRED page is corruption; a writer that latches one through a stale home or reservation retries elsewhere; the allocator re-initialises the page (`INIT`) when it hands it out again.

Payload at run offset 16. Rule: **a write never frees space its rollback needs** — a body that grows moves to a new run; the old run stays allocated until purge of the writing transaction (commit) and the new run is freed by rollback (abort). Rollback therefore never allocates.

### 10.2 Space classes
A dynamic page is `OPEN` in the space map while ≥ 64 units are free, else `ALLOCATED`; transitions are logged in the same record as the run change.

### 10.3 Overflow chain page [c4288]

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 32 | — | common header, `pageType = 7`, `owner` = owning record id |
| 32 | 8 | u64 | `nextPage` (0 = last) |
| 40 | 8 | u64 | `totalBytes` (value length; first page only, 0 elsewhere) |
| 48 | ≤ 16 336 | — | payload |

Chains are copy-on-write: written once by the creating transaction after a `CHAINALLOC` undo record (§13.3), never modified, freed by purge after the version that references them is purged (or by rollback of the creator). Long labels, property blocks, big values, schema text, statistics bundles and long user keys use chains. Big values and chained property blocks may be packed chains (§10.5).

System chains are written by redo-only `SYS OVF_WRITE` records (txid 0, one per page, last page first, no `CHAINALLOC`) for data no transaction rolls back: long token names (§12.2, never freed) and statistics bundles [D545, 3443] (owner `1<<61 | generation`; freed by retirement, §12.8). Owner bit 61 is set by no other chain owner (node and relationship ids < 2^56, tokens `kind<<32 | id`, schema `1<<40 | id`, user keys `1<<62 | nodeID`).

### 10.4 Value encoding VE1 [c4289]

| Kind (u8) | `value.PropertyKind` | Value bytes |
|---|---|---|
| 1 | String | `uvarint len` + UTF-8 bytes |
| 2 | Int64 | `varint` (zigzag) |
| 3 | Float64 | 8 B LE IEEE-754 bits |
| 4 | Bool | 1 B (0/1) |
| 5 | Time | `varint` UTC Unix nanoseconds |
| 6 | Bytes | `uvarint len` + bytes |
| 7 | List | `uvarint count` + per element: kind u8, `uvarint len`, payload (scalar encodings of this table without their kind byte; nested lists refused, `store/record/value.go` `appendList`) |
| 8 | Temporal | `uvarint len` + `value.Temporal.AppendBinary` (`graph/lpg/value/temporal.go`: kind u8, then per kind LE fields) |
| 9 | Point | `uvarint len` + `value.Point.AppendBinary` (`graph/lpg/value/point.go`: SRID u64, x, y[, z] f64 LE) |

Kind `| 0x80` = out of line: `chainRef u64` + `totalBytes u64` follow; the chain holds the VE1 value bytes without the kind byte.

### 10.5 Packed chains [D629, 3524]

A whole-page chain gives the remainder that does not fill a page a page of its own: a 1.7 KiB value took 16 KiB. A chain may instead keep that remainder in a dynamic run shared with other records (PostgreSQL REL_18_1 stores TOAST chunks as heap tuples sharing pages, `toast_internals.c` `toast_save_datum`; SQLite 3.56.0 keeps the overflow remainder in the b-tree cell, `btree.c` `btreeParseCellAdjustSizeForOverflow`).

* **Head.** For a chain of `totalBytes` T, `r = T mod 16 336` (the chain payload per page). The chain is packed when `1 ≤ r ≤ MaxChainHeadBytes` = 16 120 (`MaxRecordImageBytes − 8`); otherwise it is a whole-page chain (§10.3).
* **Layout.** The first `r` bytes are the payload of a **head run** (§10.1, `ownerKind` 3, `ownerID` = the chain's owner): `nextPage u64` then the `r` bytes, `payloadBytes = 8 + r`. The other `T − r` bytes, when any, form an ordinary whole-page chain (§10.3) whose first page carries `totalBytes = T − r`; `nextPage` names its first page, 0 when `T = r`. A reader checks the run's owner, owner kind, payload length and that `nextPage` is 0 exactly when `T = r`.
* **Reference.** The `chainRef` of a packed chain is the head run's `dynRef` (byte offset ≥ 64, a unit start); a whole-page chain's has offset 0. `totalBytes` is unchanged.
* **Use.** Only out-of-line property values (§8.4) and chained property blocks (`PROPS_CHAIN`, §8.3, §9.1) of nodes and relationships are packed. Label lists, user keys, token names, schema text and statistics chains stay whole-page.
* **Write.** The whole pages are written first (§10.3), then the head run in one `SYS OVF_WRITE` record (txid T): the run's `UNITS_SET`, `PUT` and `HDR` (with `INIT` on a fresh page), its space-class `MAP_SET` when the class changes, and the undo tail's `APPEND` of a `CHAINALLOC` whose `firstPage` is the run's `dynRef` (`pageCount` 1). The run goes to the writer's undo-stream home page (or an adopted OPEN page, or a fresh page) as a record body's run does; latch order dynamic page → undo tail → space map (§15.1).
* **Bound.** A record version references at most `MaxPackedChains` = 16 packed chains (values and its chained block together); a writer that reaches the bound writes whole-page chains. Purge frees the head runs of both versions it visits with the body runs in one `PURGE REMOVE` record, so a record frees at most 2 + 2 × 16 = 34 runs and its space-map blocks stay within the 255 blocks of a WAL record (`255 − 2 − 34`).
* **Free.** Rollback of the `CHAINALLOC` frees the run (§15.5); purge frees it with the chain's pages (§15.6). A run is never rewritten.

---

## 11. B+tree pages [c4290]

### 11.1 Node header (bytes 32–63)

| Off | Width | Type | Field |
|---|---|---|---|
| 32 | 8 | u64 | `rightSibling` page (0 = none) |
| 40 | 8 | u64 | `leftSibling` page (0 = none) |
| 48 | 1 | u8 | `level` (0 = leaf) |
| 49 | 1 | u8 | `layout`: 1 FIXED, 2 SLOTTED |
| 50 | 1 | u8 | `keyFormat`: 1 WORDS, 2 BYTES |
| 51 | 1 | u8 | `nodeFlags`: bit 0 ROOT; rest 0 |
| 52 | 2 | u16 | `keyWidth` (FIXED; 0 for SLOTTED) |
| 54 | 2 | u16 | `entryWidth` (FIXED; 0 for SLOTTED) |
| 56 | 8 | u64 | `leftmostChild` (internal: child for keys < first key; leaf: 0) |

Layout, key format and widths repeat the root-directory entry (§12.1); a mismatch at fill is corruption. `owner` (common header) identifies the tree (§4.2); a reader that lands on a page whose type or owner differs from what it expects restarts its descent (3436).

### 11.2 FIXED layout
Entries of `entryWidth` W bytes, sorted, contiguous from offset 64; `itemCount` = n; hole `[64 + n·W, PageSize)`. Leaf entry = key (`keyWidth`) + value. Internal entry = separator key + child page u64 (child holds keys ≥ separator). No slot array, no entry header. Insert/delete = in-page memmove.

### 11.3 SLOTTED layout
* Slot array of u16 entry offsets from offset 64, sorted by key; `lower = 64 + 2·itemCount` rounded up to 8; entries grow downward from `PageSize`; `upper` = lowest entry offset.
* Entry (8-aligned): header u64 = `keyBytes u16 | valBytes u16 | entryFlags u16 | reserved u16`, then key (pad8), then value (pad8). `entryFlags`: bit 0 `OVERSIZE` (D21 key form), bit 1 `VAL_CHAIN` (value = `chainRef u64` + `totalBytes u64`; in KEY_BY_ID also the 24 B purge cursor of §12.4 [D544, 3424]).
* Internal entries: value = child page u64.
* Dead space from deletes stays until compaction; an insert that does not fit in `[lower, upper)` but fits after compaction first compacts (rewrite live entries packed from `PageSize` downward in slot order, zero the hole). Compaction is a deterministic part of the op, so redo reproduces it.
* Entry size ≤ `BTreeMaxEntryBytes` (4 072 B): at least 4 entries fit every page.

### 11.4 Key formats
* WORDS: key = `keyWidth/8` u64 LE words compared lexicographically as unsigned integers.
* BYTES: memcmp; on equal prefix the shorter key is lower. A stored key has 1 to `MaxIndexValueBytes` (`btree.MaxKeyBytes`, 4 056) bytes, and so does every separator, which copies a stored key. Insert, Update, InsertUnique and BulkLoad refuse the empty key with `ErrInvalidKey`. Redo treats a `SLOT_INSERT` or `SLOT_REPLACE` entry with an empty key as corruption. A lookup key or cursor bound may be empty [3741].

### 11.5 Structure modifications
Every split, merge, redistribution, root grow/shrink and sub-tree create/drop is **one** `SMO` WAL record covering every page it touches (≤ `MaxSMORecordBytes`); SMOs are redo-only and never undone (ARIES nested top action, undo design §6.4). New pages are built unreachable and published by one pointer write under the owner page's X latch (3390 C5). Trees use optimistic lock coupling for reads (version re-validation of the parent after reading a child pointer). Height ≤ `MaxTreeHeight` = 16.

Unlinked pages [D542, 3436] are marked RETIRED (§6) in the record that unlinks them: a merge's right page and a shrunk root in the merge / root-shrink `SMO`; a bulk load's replaced empty root in its root-grow `SMO`; every page of a dropped dense sub-tree in the sub-tree-drop `SMO` (at most 64 pages; the root's `nodeFlags.ROOT` is cleared in the same record so a writer that reached it re-descends); the pages of an aborted bulk load and of a released tree (§12.1) in `SYS PAGE_RETIRE` records. A page is handed to the reclaimer only after its RETIRED mark is logged and, for an anchored load, after its slot is cleared.

A bulk load of an index.bin tree is anchored (§5.2) [3744]. The `SMO` that initialises the first page of each level sets the anchor slot. The publishing root-grow `SMO` clears it and latches its metadata pages — meta page, space-map page of the replaced empty root, root-directory page — in one ascending pass (§15.1). An aborted load clears the slot after its `SYS PAGE_RETIRE` records.

---

## 12. Trees

### 12.1 Root directory (index.bin pages 3–7) [c4291]
Entry for tree id `i` (1–4 095) at page `3 + (16·i)/(PageSize − 32)`, offset `32 + (16·i) mod (PageSize − 32)`:

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 8 | u64 | `rootPage` (0 = empty tree) |
| 8 | 1 | u8 | `layout` |
| 9 | 1 | u8 | `keyFormat` |
| 10 | 2 | u16 | `keyWidth` |
| 12 | 2 | u16 | `entryWidth` |
| 14 | 2 | u16 | `treeFlags`: bit 0 IN_USE, bit 1 DROPPED, bit 2 RELEASING [D542, 3436] |

Root changes are part of the SMO record. A user tree id is reused only after purge has freed the dropped tree, and purge frees it only when no unfinished rollback can name it [4040]. Versioned records never store root pages (FINDING 4272).

When a DROPPED tree is released [4040]: an undo record of an index entry names its tree by the id, and rollback deletes by tree id and key. Purge of a DROP therefore marks the tree DROPPED and removes the SCHEMA entry, but releases the tree only once every rollback that was unfinished at some time after purge reached the DROP has ended, those of recovery losers included. A rollback that meets a DROPPED tree changes nothing in it. Every transaction whose undo names the tree began before the DROP, and has ended or is being rolled back when purge reaches the DROP, so no undo record that is still to be applied names a free id. Meanwhile the entry keeps the id from being given out. A DROPPED entry that no SCHEMA entry names after an open is one that waited when the process ended; purge queues it again.

Release of a DROPPED tree [D542, 3436]: (1) an `SMO` record sets RELEASING (the entry keeps `rootPage`); (2) `SYS PAGE_RETIRE` records mark every page of the tree RETIRED (§6; idempotent); (3) an `SMO` record clears the entry; (4) the pages go to the reclaimer. After a crash, Open completes every RELEASING entry by repeating (2)–(4) before the reclaimer scans the space maps (§15.7), so no page still named by an entry is freed. A release, and the drop of a dense sub-tree (§12.10), wait for the deletes in progress in the same tree; later ones find it dropped: a background rollback holds no horizon slot (rmp #3952). The same holds for its page splits: a transaction younger than the DROP does not hold purge back (rmp #3956).

System trees (index.bin):

| Id | Name | Layout / key | Key | Value |
|---|---|---|---|---|
| 1 | TOKENS | SLOTTED BYTES | `kind u8 ‖ tokenID u32 BE` | token record §12.2 |
| 2 | TOKEN_NAMES | SLOTTED BYTES | `kind u8 ‖ name`; long names: `(kind \| 0x80) u8 ‖ name[0:255] ‖ SHA-256(kind ‖ name)[0:16] ‖ tokenID u64 BE` (§12.2) | `tokenID u32`, reserved u32 |
| 3 | SCHEMA | SLOTTED BYTES | `schemaID u32 BE` | schema record §12.3 |
| 4 | KEY_BY_ID | SLOTTED BYTES | `nodeID u64 BE` | encoded user key; VAL_CHAIN when long; purge cursor while purge frees the chain (§12.4) |
| 5 | ID_BY_KEY | SLOTTED BYTES | `0x00 ‖ enc`; long keys: `0x80 ‖ enc[0:256] ‖ SHA-256(enc)[0:16] ‖ nodeID u64 BE` (§12.4) [D544, 3424] | record header + `nodeID u64` |
| 6 | LABEL_INDEX | FIXED WORDS, key 16, W 24 | §12.5 | bitset u64 |
| 7 | RELTYPE_INDEX | FIXED WORDS, key 16, W 24 | §12.5 | bitset u64 |
| 8 | COUNTS | FIXED WORDS, key 24, W 40 | §12.7 | `count u64`, `lastChangeTS u64` |
| 9 | STATS | SLOTTED BYTES | `generation u64 BE ‖ labelID u32 BE ‖ propKeyID u32 BE` [D545, 3443] | bundle §12.8 |
| 10 | FREE_NODE_IDS | FIXED WORDS, key 8, W 16 | `id >> 6` | free bitset u64 |
| 11 | FREE_REL_IDS | FIXED WORDS, key 8, W 16 | `id >> 6` | free bitset u64 |
| 12–15 | reserved | — | — | — |
| 16–4 095 | user index trees | SLOTTED BYTES | §12.6 | empty |

### 12.2 Token store (D22) [c4292]
Kinds: 1 label, 2 relationship type, 3 property key. TOKENS value:

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 4 | u32 | `nameBytes` |
| 4 | 2 | u16 | `tokenFlags`: bit 0 `NAME_CHAIN` |
| 6 | 2 | u16 | `denseThreshold` T(t) (relationship types; else 0) |
| 8 | 1 | u8 | `entryBytes` (16 or 24; relationship types; else 0) |
| 9 | 7 | — | reserved 0 |
| 16 | — | — | name UTF-8 bytes, or `chainRef u64` + `totalBytes u64` when `NAME_CHAIN` |

Creation is one redo-only `SYS` record (TOKEN_CREATE) inserting the TOKENS and TOKEN_NAMES entries and advancing the kind's id high-water (meta slot); never undone. A long name (`1 + len(name)` above the B+tree key limit) uses the long TOKEN_NAMES key `(kind | 0x80) ‖ name[0:255] ‖ SHA-256(kind ‖ name)[0:16] ‖ tokenID u64 BE` with `entryFlags.OVERSIZE`, and is rechecked through TOKENS [D543, 3417]: the first byte (0x01–0x03 short, 0x81–0x83 long) makes the two key forms disjoint, and the trailing token id makes every long key unique, so no name can block the creation of another.

### 12.3 Schema store (D25) [c4293]
SCHEMA value (versioned):

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 24 | — | record header §7.1 |
| 24 | 1 | u8 | `defKind`: 1 index, 2 constraint |
| 25 | 1 | u8 | `entity`: 1 node, 2 relationship |
| 26 | 1 | u8 | `subKind`: index = `cypher.IndexKind` (1 hash, 2 btree, 3 rel hash, 4 rel btree, 5 rel lookup, 6 BSI); constraint = `cypher.ConstraintKind` (1 unique, 2 not null, 3 property type) |
| 27 | 1 | u8 | `state`: 1 POPULATING, 2 ONLINE, 3 FAILED |
| 28 | 4 | u32 | `tokenID` (label or relationship type; 0 for lookup) |
| 32 | 4 | u32 | `propKeyID` (`0xFFFFFFFF` = none) |
| 36 | 4 | u32 | `treeID` (backing index tree; 0 = none) |
| 40 | 2 | u16 | `nameBytes` |
| 42 | 2 | u16 | `typeTextBytes` (property-type constraint text) |
| 44 | 2 | u16 | `schemaFlags`: bit 0 `TEXT_CHAIN` |
| 46 | 2 | — | reserved 0 |
| 48 | — | — | name (pad8) then type text (pad8); or `chainRef u64` + `totalBytes u64` when `TEXT_CHAIN` (combined text > 512 B) |

DDL undo record: an UPDATE undo record (§13.3) with `targetKind = 4` (SCHEMA), key = `schemaID u32 BE`, `prevHeader`, before-image = previous value bytes from offset 24. CREATE sets `INSERTED`; its image is absent when the definition names no backing tree (`treeID` = 0), and is otherwise the created value from offset 24, the one exception to "an `INSERTED` record carries no image" [D548, 3436]. DROP writes a `DELETED` version. Backing trees are created by `SMO`/`SYS` records and freed by purge: of a committed DROP through its `PURGE_ACTION` record, and of a rolled-back CREATE through its `INSERTED` record's image, which names the tree once rollback has removed the entry (§15.6) [D548, 3436].

### 12.4 User keys (D23) [c4285]
ID_BY_KEY entries are versioned (`nodeID` + record header); an entry stamped by an uncommitted creator is unborn for other transactions. KEY_BY_ID is unversioned and lives exactly as long as the node record.

**Nodes without a stored key** [4246]. A node need not have entries in the two trees; the nodes that Cypher creates have none. In a store with string keys such a node has the derived key `__cx_n<store id>_<node id>_<epoch>`, in 16, 14 and 6 lower-case hexadecimal digits, of the store id of page 0 (§5.1), the id and the `epoch` of its record. It is written nowhere. ID_BY_KEY may hold a key of this form, but not that of a live node of the store without a stored key ([design](design-derived-node-keys.md)).

Amendment [D544, 3424]:
* **Encoded key.** `enc` = the `txn.Codec[N]` bytes of the user key, 1 to `MaxUserKeyBytes` = 4 294 967 295 B (`MaxValueBytes`, the longest chain; no limit beyond the current engine's codecs).
* **ID_BY_KEY key.** Short form, when `len(enc) ≤ MaxUserKeyShortBytes` = `BTreeMaxEntryBytes − 8 − 32 − 1` = 4 031: `0x00 ‖ enc`, `entryFlags` 0. Long (D21) form otherwise: `0x80 ‖ enc[0:256] ‖ SHA-256(enc)[0:16] ‖ nodeID u64 BE` (281 B), `entryFlags.OVERSIZE`, rechecked through KEY_BY_ID. The first byte makes the two forms disjoint, as in TOKEN_NAMES (§12.2) with kind 0, so no key can block another; an entry whose form contradicts its first byte is corruption.
* **ID_BY_KEY value** (32 B): record header §7.1 (offset 0), `nodeID u64` (offset 24). Every version of one entry maps the same `nodeID`; the before-image of its UPDATE undo record (§13.3) is that `nodeID`.
* **Versions.** Creation writes an `INSERTED` version; a node delete writes a `DELETED` version (UPDATE undo with `DELETE | PURGE_ACTION`). While the entry exists, a writer that sees the delete and interns the key again **revives** it: a new version of the same entry maps the same `nodeID` (graph/lpg revival), and the caller writes a new version of the node record over its delete stamp. After purge has removed the entry, interning the key allocates a new id.
* **KEY_BY_ID value**, one of: the encoded key inline (`entryFlags` 0, 1 to `MaxIndexValueBytes` = 4 056 B); a chain reference (`VAL_CHAIN`, 16 B: `chainRef u64`, `totalBytes u64`, chain owner `1<<62 | nodeID`, `totalBytes` > 4 056); or, only while purge frees that chain, a **purge cursor** (`VAL_CHAIN`, 24 B):

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 8 | u64 | `chainRef`: `PagePtr(page, 0)` of the first chain page not yet freed |
| 8 | 8 | u64 | `remainingBytes`: payload bytes held by that page and its successors (≥ 1) |
| 16 | 8 | u64 | `purgeTxID`: txid of the transaction whose delete is being purged |

* **Cursor rules.** The value length (16 or 24) tells a reference from a cursor. The page a cursor names is not a chain's first page, so its `totalBytes` field is 0 (§10.3). A KEY_BY_ID cursor never coexists with the ID_BY_KEY entry of its key. A cursor's node id is not live: a lookup of its key finds nothing.
* **Purge of a committed delete** of key entry K, node X, by T (§15.6): one or more `PURGE REMOVE` records, txid T, each holding the KEY_BY_ID leaf, the ID_BY_KEY leaf when it changes, and the props.bin SPACE_MAP pages of the chain pages it frees (`MAP_SET` FREE, at most 1 024 chain pages and 16 SPACE_MAP pages per record). Record 1 applies only while K's head is T's delete stamp (head undo pointer = the purged record): it deletes the ID_BY_KEY entry K and either deletes KEY_BY_ID(X) (inline key, or chain freed whole) or frees the first pages and replaces KEY_BY_ID(X) by a cursor with `purgeTxID` = T. Each later record applies only while KEY_BY_ID(X) is a cursor with `purgeTxID` = T: it frees the next pages and advances the cursor (`SLOT_REPLACE`), and the record that frees the last page deletes KEY_BY_ID(X). When K's head is not T's delete (revived, or deleted again by a later transaction) and no cursor of T exists, T's purge changes nothing. Every record changes what the next guard reads, so a re-run after a crash continues where the last durable record stopped. KEY_BY_ID(X) is gone before node purge of T releases X (the key's delete stamp precedes the node's in T's undo, and purge walks it forward). When K's head is not T's delete, node purge of T does not release X while KEY_BY_ID(X) still holds a key (inline or chain): a newer version of K — a revival in flight, committed, or rolled back to T's delete stamp — names X, and X keeps its delete stamp for the revival to write over [3708].

### 12.5 Token index (N54) [c4286]
Key: `w0 = tokenID << 32 | stripe` (stripe = 0 in v1; reserved for 3390 C16 measured striping), `w1 = id >> 6`. Value: bit `id & 63` set = candidate (D9a, rechecked against the record). Bits are set by the writing transaction (IDXBIT undo only on a 0 → 1 flip, FINDING 4274) and cleared by purge.

### 12.6 Property and relationship-property indexes (D9a, D10a, D21) [c4294] [c4295]
Entry key (non-oversize): `enc(value) ‖ entityID u64 BE`; value empty. `enc` is order-preserving (memcmp):

| Class byte | Kind | Encoding after the class byte |
|---|---|---|
| 0x10 | Bool | 1 B (0/1) |
| 0x20 | Int64 | `u64 BE` of `uint64(v) ^ 1<<63` |
| 0x21 | Float64 | `u64 BE` of `bits ^ (sign ? 0xFFFF_FFFF_FFFF_FFFF : 1<<63)`; −0 normalised to +0; every NaN as `0x7FF8_0000_0000_0000` transformed (sorts after +Inf) |
| 0x30 | String | UTF-8 bytes with `0x00` → `0x00 0xFF`, terminator `0x00 0x01` |
| 0x31 | Bytes | same escaping as String |
| 0x40 | Time | `u64 BE` of `uint64(unixNano) ^ 1<<63` |
| 0x50 + TemporalKind (1–6) | Temporal | Date: days; LocalTime: nanos; Time: `nanos − offset·10^9`, then offset; LocalDateTime: seconds, nanos; DateTime: seconds, nanos, then offset and escaped zone; Duration: months, days, seconds, nanos — each signed value as `u64 BE ^ 1<<63` (i32 offsets as `u32 BE ^ 1<<31`) |
| 0x60 | Point | SRID (signed rule), then x, y[, z] with the Float64 rule |
| 0x70 | List | each element `class ‖ encoding`, then terminator `0x00` |

Int64 and Float64 are separate classes; seeks that cross numeric kinds run one range per class and every hit is rechecked against the record at the reader's snapshot (D9a). Which kinds an index accepts and the seek ranges are task 3438's.

**Oversize form (D21):** when `len(enc(values)) > 4 048 B` (`index.MaxInlineValueBytes` = `MaxIndexValueBytes` − 8, because the key also carries the 8-byte entity id; task 3438 FINDING 4668): key = `enc[0:256] ‖ SHA-256(enc)[0:16] ‖ entityID u64 BE`, `entryFlags.OVERSIZE = 1`. Equality seeks for an oversized value match `prefix ‖ hash` and recheck; range seeks include every entry whose 256 B prefix lies within the truncated bounds and recheck; no write is refused for key size. The same form, with recheck through TOKENS/KEY_BY_ID, serves TOKEN_NAMES and ID_BY_KEY, each behind its own first byte (§12.2, §12.4).

### 12.7 Count store (D24) [c4296] [c4297]
Key (3 words):

| Word | Bits | Field |
|---|---|---|
| w0 | 56–63 | `kind`: 1 nodes total, 2 nodes by label, 3 E(type), 4 and 5 retired (below), 6 DEGREE(node, type, dir), 7 WIDE(label) |
| w0 | 24–55 | relationship type id (`0xFFFFFFFF` = any; 0 when unused) |
| w0 | 8–23 | reserved 0 |
| w0 | 0–7 | dir: 0 OUT, 1 LOOP, 2 IN (DEGREE uses 0/1/2; kind 4 used 0/2; else 0) |
| w1 | 0–63 | label id or node id (unused 0; any = all ones); label A of kind 5 |
| w2 | 0–63 | 0; label B of kind 5 |

Value: `count u64` (value folded so far), `lastChangeTS u64` (largest commit ts folded into it). Deltas travel in COMMIT records (§14.5) and are folded by the checkpoint (§15.3); recovery replays a COMMIT delta into RAM iff its commit ts > the entry's `lastChangeTS` (§15.7). DEGREE counters exist only for dense groups: degree(OUT) = OUT + LOOP, degree(IN) = IN + LOOP, degree(BOTH) = OUT + LOOP + IN (3391 open question) [c4298]. Snapshot exactness: §15.9.

**Wide nodes** [rmp #4060]. A node with more than 32 labels (`count.WideLabels`) is *wide*. WIDE(label) is the number of wide nodes that carry the label, WIDE(any) that of all wide nodes. Only a write that creates, deletes or relabels a wide node, or makes a node wide or narrow, changes a WIDE counter. `count.NodeKeys` states the rule for the write path, the bulk load and the checker. No query and no estimate reads these counters.

**Retired counters** [rmp #4247]. Kind 4 was D(label, type, dir), the relationship ends of a type and direction at the nodes with a label, and kind 5 was T(labelA, type, labelB), the relationships between two labels. Earlier builds of format 2.0 kept them exact, for which a label change had to read every relationship of the node. Now no counter depends on the labels of both a node and its relationships, and nothing writes these kinds. A store of an earlier build holds them in its COUNTS tree and in the COMMIT records of its log:

* Their entries stay in the tree as the last fold of the earlier build left them, and their keys stay valid. They are stale from the first commit of this build on. `count.Counts.Count` declines for them, the fold does not touch them, and the consistency check does not compare them.
* Recovery skips their deltas (§15.7 step 6) and replays the others of the same record.
* An earlier build would believe them. Every control file that this build writes therefore has the flag `NO_PAIR_COUNTS` (§3.4), which an earlier build refuses as unknown. The open of a store without the flag publishes a control file with it before the first commit; the first open of a copy does so with its end-of-recovery checkpoint, because until then the file must keep the mark of a copy (§5.6). `formatMinor` stays 6: a new number would refuse every store of an earlier build, and this build reads them.

### 12.8 Statistics bundle v1 [c4299]
STATS value, inline when it fits `BTreeMaxEntryBytes − 24` (4 048 B: entry header 8 B, key 16 B), else `VAL_CHAIN` [D545, 3443]:

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 1 | u8 | `bundleVersion` = 1 |
| 1 | 1 | u8 | `hllMode`: 0 none, 1 sparse, 2 dense |
| 2 | 1 | u8 | `domainCount` |
| 3 | 1 | u8 | `bundleFlags`: bit 0 `SAMPLED` (built from a page sample: MCV counts and histogram depths are estimates scaled to `n0`, never exact counts); rest 0 [D545, 3443 FINDING 4781] |
| 4 | 4 | u32 | `mcvCount` |
| 8 | 8 | u64 | `g0` (graph generation at build) |
| 16 | 8 | i64 | `n0` (exact label count at build) |
| 24 | 4 | u32 | `b` (histogram bucket target) |
| 28 | 4 | u32 | `sparseCount` |
| 32 | 8 | i64 | `dirty` (at refresh) |
| 40 | 8 | i64 | `deletes` (at refresh) |
| 48 | — | — | HLL: sparse = `sparseCount × (index u16, rank u8)` sorted by index, pad8; dense = 3 072 B, the 6-bit-packed register array of `graph/index/stats/hll.go` verbatim |
| — | — | — | MCV: `mcvCount × (hash u64, count i64, VE1 value)` |
| — | — | — | per domain: `domain u8`, `total varint`, `b uvarint`, `bucketCount uvarint`, buckets `(count varint, cum varint, singleton u8, VE1 upper)` |

A bundle has one encoding: every varint is minimal and every value is in the form the writer of §10.4 produces; the decoder refuses any other as corrupt.

Never versioned. **Generation swap** [D545, 3443] — a statistics set is the entries of one generation; index.bin meta slot 5 `statsGeneration` = G names the current one (0: none):

1. **Write.** A refresh writes every bundle of the new set under generation G + 1 beside G. An inline bundle is one `SYS STATS_PUT` record (the STATS leaf). A chained bundle is a system chain (§10.3) of owner `1<<61 | (G + 1)`: each page's `SYS OVF_WRITE` record holds the page's `INIT`, its SPACE_MAP `MAP_SET` ALLOCATED and the props.bin meta `META_SET` moving `statsPendingChain` from the head written before (0 for the first page written) to the page; then one `SYS STATS_PUT` record holds the STATS leaf insert and the `META_SET` clearing `statsPendingChain`. Every statistics chain page is thereby reachable, at every durable point, from `statsPendingChain` or from a STATS entry.
2. **Publish.** One `SYS META_SET` record sets `statsGeneration` G → G + 1. Before it is durable a crash leaves G current; after, G + 1.
3. **Retire.** For each entry of a generation other than the current one: a `SYS PAGE_RETIRE` record per props.bin SPACE_MAP page marks its chain pages ALLOCATED → RETIRED (a page already RETIRED is skipped); a `SYS STATS_PUT` record deletes the entry; the pages go to the reclaimer, which frees them (`SYS PAGE_FREE`, §6) once no reader registered before their retirement remains. A non-zero `statsPendingChain` names an unreferenced partial chain (written last page first, so it links to `nextPage` 0): its pages are retired the same way, then a `SYS META_SET` clears the slot.
4. **Read.** A reader registers in the horizon, reads `statsGeneration` G, reads the entries in `[G ‖ 0, G + 1 ‖ 0)` and their chains, and re-reads `statsGeneration`; a change means a refresh retired G during the read, and the reader discards what it read and reads again. A reader therefore sees exactly one complete set.

A refresh retires every non-current generation and the pending chain before it writes (step 3), so the leftovers of a failed refresh are freed by the next one; after a crash they are retired at Open (§15.7 step 7a). Refreshes serialise.

### 12.9 Free ids [c4300]
Bit `id & 63` of entry `id >> 6` = 1 means the id is free. Purge sets it in the same `PURGE` record that clears the slot; allocation clears it in a redo-only `SYS` record. Allocation scans with a rotating cursor in ascending id order.

### 12.10 Dense adjacency (dense.bin) (3391 changes 1–2) [c4324]
* **Root layer**: FIXED WORDS tree, key `nodeID` (8 B), value sub-tree root page u64 (W 16); root in dense.bin meta slot 0; pages' `owner` = `2^64 − 1`. A node with `HAS_DENSE` has at most one entry: purge drops an empty sub-tree with its entry and leaves the flag set, and the next relationship of a dense type creates both again. Without an entry the node has no dense relationship.
* **Sub-tree** per dense node: FIXED WORDS, keyWidth 24, W 48 (56 with weight copy); pages' `owner` = node id.

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 8 | u64 | `w0 = type << 2 \| dirCode` (OUT 0, LOOP 1, IN 2; 3 reserved) |
| 8 | 8 | u64 | `w1 = nbr` (owning node for LOOP) |
| 16 | 8 | u64 | `w2 = relID` |
| 24 | 24 | — | record header §7.1 (entries are records with their own stamps, D8b) |
| 48 | 8 | — | weight (only with `weightCopy`) |

Ranges: typed OUT `[t<<2|0, t<<2|1]`, typed IN `[t<<2|1, t<<2|2]`, typed BOTH `[t<<2|0, t<<2|2]`; point lookup `(t, dir, dst, *)`. Inline → dense moves happen inside the writing transaction (node body before-image + INSERTED dense entries). An empty sub-tree is dropped by purge: purge of a committed dense delete stamp removes the entry in a `PURGE REMOVE` record (txid of the deleting transaction, guarded by "the head is that transaction's delete stamp"), then, when the sub-tree is one empty root leaf (checked under that leaf's X latch), drops it in one sub-tree-drop `SMO` (root-layer entry deleted, root page RETIRED, §11.5); an inserter racing the drop re-creates the sub-tree (task 3436, 3425 FINDING 4606). Purge of a rolled-back transaction drops the empty sub-tree of each node it inserted dense entries for, in the same way: rollback removes the entries, and the redo-only `SMO` that created the sub-tree is not undone (rmp #3965). A transaction may end after that `SMO` and before its first dense entry; no dense undo record names the node then. Rollback therefore drops the empty sub-trees of both end nodes of the transaction's last relationship before it undoes that relationship's record (rmp #3967).

---

## 13. Undo store (undo.bin) [c4302]

### 13.1 Undo page

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 32 | — | common header, `pageType = 8`, `owner` = stream id, `lower` = free offset, `upper = PageSize`, `itemCount` = records |
| 32 | 8 | u64 | `pageSeq` (monotonic within the stream) |
| 40 | 8 | u64 | `prevPage` (0 = none) |
| 48 | 8 | u64 | `nextPage` (0 = tail) |
| 56 | 4 | u32 | `streamID` |
| 60 | 2 | u16 | `firstTxHdrOff` (0 = none) |
| 62 | 2 | — | reserved 0 |
| 64 | — | — | records, appended upward |

### 13.2 Stream directory (pages 3–11)
Entry for stream s at page `3 + (32·s)/(PageSize − 32)`, offset `32 + (32·s) mod (PageSize − 32)`:

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 8 | u64 | `headPtr` PagePtr of the oldest unpurged TXHDR (0 = empty stream) |
| 8 | 8 | u64 | `tailPage` |
| 16 | 8 | u64 | `headPageSeq` |
| 24 | 8 | u64 | `freeFromPage`: the oldest page of the stream not yet freed by purge (the head's page when none is left to free) [D614, 3523] |

Capacity is always 4 096 streams; purge visits every non-empty entry. The stream count is an open option, not part of the format [3740]: after redo, Open reads the directory and covers in its commit-status table, undo store, rollback pool and purge every stream up to the highest that holds a loser or work for purge (an entry whose head is not the append position at the end of its tail page, or whose `freeFromPage` is not that page), and hands only the configured streams to new transactions.

`freeFromPage` [D614, 3523] is set to the stream's first page by its first `UNDO_PAGE_INIT` and moved only by `PURGE ADVANCE`, in the same record as the `MAP_SET FREE` of the pages before it, so redo restores both or neither: after a crash the entry names exactly the pages still to free. Open reads that page's header and space-map code instead of walking the pages before the head, so its cost does not grow with a lagging purge (D29). Compatibility: an entry written before the field existed holds 0 there; open then finds the pages to free by the walk back from the head's page through `prevPage` while each page is ALLOCATED, of the stream and in sequence, and the stream's next `PURGE ADVANCE` sets the field. No format version changes: 0 was the only value the word could hold.

Deferred head [D646]: when the purged head transaction ends at the very end of a full page, the head cannot move until a later transaction links that page. Purge then frees the pages before that end page with a `PURGE ADVANCE` that leaves `headPtr` unchanged, so `freeFromPage` may follow the head's page. Open recognises this state by a `freeFromPage` sequence above `headPageSeq`: it reads neither the head's page nor the head transaction's records, counts the pages from `freeFromPage` to the tail as live, and resumes purge at `freeFromPage`. A binary built before D646 rejects this state as corrupt. The head transaction's own TXHDR is the first record of `freeFromPage` when the page of `headPtr` had no room for it: `headPtr` is then the end of that page, and the transaction begins the next one. Open passes over it [4111].

Purged head [4111]: a committed head transaction T whose advance is deferred is marked as purged by a `PURGE ADVANCE` that clears `HAS_PURGE_WORK` in its TXHDR and moves nothing. The record comes before the frees above and before purge takes the next transaction. An open then hands out no record of T; without the mark it walked T again, through undo pages that were freed later and used again (§15.6).

Heads of several streams [4221]: one `PURGE ADVANCE` may move the `headPtr` of any number of entries of one directory page, by one `PUT` each, for transactions without `HAS_PURGE_WORK`; it frees no page, and its body is empty. Until it is logged the entry names an earlier transaction, and an open purges the ones between again, without handing out a record. The pages from the head in the entry on are allocated: a page is freed only by a record that moves the head of its own stream past it, or under a deferred head. The format is unchanged: a block of a record always could carry several changes, and redo applies them in order.

### 13.3 Undo records
Common frame: header u64 = `kind u8 | flags u8 | reserved u16 | bytes u32` (total bytes, multiple of 8), body, trailer u64 = `bytes u32 | reserved u32` (backward walk). Kinds:

**1 TXHDR** (48 B): `txid u64` @8, `commitTS u64` @16 (0 until COMMIT), `prevTxHdr PagePtr` @24, `state u8` @32 (1 ACTIVE, 2 COMMITTED, 3 ROLLED_BACK), `txFlags u8` @33 (bit 0 HAS_PURGE_WORK: purge has records of the transaction to visit; cleared when it is purged and its stream's head cannot move, §13.2 [4111]), reserved to 40, trailer @40.

**2 UPDATE** (72 B + key + image):

| Off | Width | Type | Field |
|---|---|---|---|
| 8 | 8 | u64 | `txid` |
| 16 | 4 | u32 | `cid` |
| 20 | 1 | u8 | `targetKind`: 1 node, 2 relationship, 3 dense entry, 4 schema, 5 user key |
| 21 | 1 | — | reserved 0 |
| 22 | 2 | u16 | `keyBytes` (dense 24, schema 4, user key ≤ 4 056; 0 for node/relationship) |
| 24 | 8 | u64 | `targetID` (node/relationship id; owning node id for dense; else 0) |
| 32 | 24 | — | `prevHeader` (record header of the replaced version) |
| 56 | 4 | u32 | `imageBytes` (0 when the predecessor is absent, except a SCHEMA CREATE naming a backing tree, §12.3 [D548, 3436]) |
| 60 | 4 | — | reserved 0 |
| 64 | pad8 | — | key |
| … | pad8 | — | before-image: the whole previous record without its header (node: descriptor + body + dynRef; relationship: bytes 24–63 + body; dense: weight; schema: value from 24; user key: `nodeID`); for a SCHEMA CREATE (`INSERTED`) naming a backing tree, the created value from 24 [D548, 3436] |
| … | 8 | — | trailer |

Flags: bit 0 `PURGE_ACTION`, 1 `INSERTED`, 2 `DELETE`, 3 `NEW_RUN` (the write moved the body to a new run; rollback frees the run named by the current record).

Coalesced rewrite [D570, 3426]: a node or relationship write over the version its own transaction wrote with the same `cid` appends no UPDATE record when the version stays live, the body stays in the slot or is rewritten in the same run, the replaced version names no overflow chain and the write has no purge work (`PURGE_ACTION`) and no delete. The new version keeps the replaced version's `undoPtr` and `INSERTED` flag, so the UPDATE record of the statement's first write holds the before-image every reader at a later `cid`, rollback and purge need; its WRITE record carries no undo block (§14.5). A version of an earlier statement (smaller `cid`) always keeps its own UPDATE record.

Back-link cut [D542, 3436]: `prevHeader.undoPtr` (record offset 40) is the one field of an undo record ever changed after its append. When purge of a committed T finds that a later UPDATE R2 replaced the version T's UPDATE R produced, it frees what R's before-image alone references and sets R2's offset-40 field to 0 in the same `PURGE REMOVE` record (a `PUT` of 8 zero bytes on R2's undo page). No snapshot needs the version below (T.commitTS ≤ horizon), and the cut is purge's idempotency marker.

**3 IDXINS** (24 B + key + 8): `txid` @8, `treeID u32 | keyBytes u16 | reserved u16` @16, key pad8, trailer. Written when the entry did not exist (FINDING 4274); rollback deletes it. A build of an index adds the entries of versions it did not write, and so finds entries whose rollback is still possible: it takes one for present only when no version of another transaction in flight heads the entity, and else adds it again once that transaction has ended [4035]. No-flip form [3739]: an insert over an existing property-index entry writes the record with key `0x00 ‖ entry key` (no entry key starts with `0x00`: every value encoding starts with its class byte, §12.6) in an undo-only WRITE record; rollback changes nothing, and purge of the rolled-back transaction re-checks the entry (§15.6).

**4 IDXBIT** (48 B): `txid` @8, `treeID u32 | bit u8 | reserved` @16, key words w0 @24, w1 @32, trailer @40. Written on a 0 → 1 flip; rollback clears the bit. No-flip form [3739]: an add over a set bit writes the record with bit 0 of w0's low half (the stripe word, 0 in every token-index key) set, in an undo-only WRITE record; rollback changes nothing, and purge of the rolled-back transaction re-checks the bit (§15.6). A development build from before [3739] rejects a no-flip record as corrupt (IDXBIT during loser rollback; a no-flip IDXINS is harmless to it); see `formatMinor` in §5.1.

**5 CHAINALLOC** (40 B): `txid` @8, `firstPage PagePtr` @16, `pageCount u32 | reserved` @24, trailer @32. Appended before chain pages are written; rollback frees the chain; purge of a committed transaction ignores it. A `firstPage` with a byte offset other than 0 names the head run of a packed chain (`pageCount` 1, §10.5) [D629, 3524].

Token creation writes no undo (D22).

### 13.4 Bounds
`MaxUndoRecordBytes` = 16 200 ≤ undo payload 16 320, so every record fits one page. `UndoSpaceLimit` (default 8 GiB), `MaxTxUndoBytes` (default limit/4) and the enforcement ladder are those of undo design §7 (DECISION 4207); both defaults are UNMEASURED. The limit bounds live undo space (`undo.Store.LiveUndoBytes`): the held undo pages minus the one page each idle stream keeps, which holds no history and which purge never frees [D652]. `undo.Store.HeldUndoBytes` counts that page too.

---

## 14. WAL: frame v6, record layout v5 [c4280] [rmp #3996]

### 14.1 Frame and LSN
Frame = a 48 B header, then exactly one record (§14.2). Every size that includes a frame header uses 48.

| Off | Width | Type | Field | Meaning |
|---|---|---|---|---|
| 0 | 4 | [4]u8 | `magic` | `GGWA` |
| 4 | 2 | u16 | `version` | 6 |
| 6 | 2 | u16 | `mask` | pattern that the payload is XORed with; see below |
| 8 | 4 | u32 | `length` | payload bytes, at most 2^30 |
| 12 | 4 | u32 | `prevLen` | distance to the previous frame; 0 for the first frame of the store |
| 16 | 8 | u64 | `pos` | logical position of the frame |
| 24 | 8 | u64 | `storeID` | §3.4 |
| 32 | 8 | u64 | `durablePos` | a position up to which the log was durable when the header was filled |
| 40 | 4 | u32 | `payloadCRC` | CRC32C of the payload |
| 44 | 4 | u32 | `headerCRC` | CRC32C of bytes [0, 44) |

**Size, measured** (WAL bytes per commit, exact counts, one commit after the other): a new node with a relationship 2 621.5 → 2 743.9 (+4.7 %, 10.2 frames), one property 781.9 → 831.1 (+6.3 %, 4.1 frames). With the initialised record pages of §5.4 a new node with a relationship needs 2 574.6 bytes, less than before both changes, because the first write of a page logs no image. The header adds 12 bytes per frame; writes, fsyncs and allocations per commit are unchanged.

**Mask** [rmp #3996]. The payload in the file is the record XORed with the two bytes of `mask`, the byte at even offsets with the low one. `payloadCRC` is that of the record itself. The writer takes the first pattern of the sequence `i · 0x9E37 mod 2^16` (i = 0, 1, …) under which the last byte of the payload, its first 464 bytes together (or all of a shorter one), and any 512 bytes that follow each other have at least two set bits. So **every sector that a frame touches holds at least two set bits of that frame**, wherever the frame lies, and one flipped bit never leaves a sector of zeros; the writer cannot know that place when it fills the header, because the segment is chosen later. A payload that is right as it is keeps `mask` = 0. A COMMIT without count deltas ends in zeros, and page images often have a sector of zeros. The rules of §14.8 rest on this property. An empty payload is refused. A payload under 16 MiB always has a pattern.

A field is believed only after `headerCRC` matches. `durablePos` is loaded once, without a lock, from the value that the writer publishes after an fsync returned; the statement stays true for ever.

**LSN of a record = its end position `pos + 48 + length`** (PG `xloginsert.c:465-468`). Page LSN := record LSN; `SyncGroup(pageLSN)` makes the record durable. The insertion reservation (3390 C6) returns the record's start and its predecessor's start, so `prevLen` is fixed before the parallel copy.

### 14.2 Record layout

Record header (16 B):

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 1 | u8 | `type` (§14.5) |
| 1 | 1 | u8 | `recFlags` (0) |
| 2 | 1 | u8 | `blockCount` (0–255) |
| 3 | 1 | — | reserved 0 |
| 4 | 4 | u32 | `mainBytes` |
| 8 | 8 | u64 | `txid` (0 for system records) |

Block reference (24 B each, `blockCount` of them):

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 1 | u8 | `fileKind` |
| 1 | 1 | u8 | `blockFlags`: bit 0 `IMAGE`, 1 `WILL_INIT`, 2 `OPS` |
| 2 | 2 | u16 | `holeOffset` |
| 4 | 2 | u16 | `holeBytes` |
| 6 | 2 | — | reserved 0 |
| 8 | 8 | u64 | `pageNo` |
| 16 | 4 | u32 | `opsBytes` |
| 20 | 4 | — | reserved 0 |

Then, per block in order: image (`PageSize − holeBytes` bytes, when `IMAGE`), ops (`opsBytes`, when `OPS`); then main data. Payload length must equal the sum exactly.

Block rules (`wal.checkBlockRef`): `fileKind` 1–6; `pageNo` 1 to 2^48 − 1 (page 0, the immutable file header, is never in a record); an `IMAGE` block carries neither `OPS` nor `WILL_INIT`; a hole is present only on an image block and is empty (0, 0) or has `holeOffset` ≥ 32, both fields multiples of 8 and its end ≤ `PageSize`; `OPS` is set exactly when `opsBytes` > 0; `WILL_INIT` requires `OPS`. Record rules: WRITE, TX_BEGIN, COMMIT, CLR, END, UNDO_PAGE_INIT and PURGE carry a non-zero txid; SMO and CHECKPOINT carry txid 0; SYS carries either; CHECKPOINT references no block.

### 14.3 Full-page images (D13a) [c4281]
A block carries `IMAGE` iff the page's LSN ≤ the FPI horizon at reservation time (re-checked under the reservation, 3390 C6). The image is the page **after** the change, with `[lower, upper)` elided; redo restores it (hole zero-filled), sets the page LSN, and ignores ops (`OPS` = 0 on image blocks). `WILL_INIT` blocks start with an `INIT` op and are redone without reading the page.

### 14.4 Ops (applied in order; each bounds-checked; failure = corruption)

| Code | Op | Fields |
|---|---|---|
| 0x01 | INIT | `pageType u8`, `owner u64`, `hdrBytes u16`, header bytes written from offset 32 (page zeroed first; `lower/upper` per type) |
| 0x02 | PUT | `offset u16 (≥ 32)`, `len u16`, bytes |
| 0x03 | ZERO | `offset u16 (≥ 32)`, `len u16` |
| 0x04 | HDR | `lower u16`, `upper u16`, `itemCount u16` |
| 0x10 | SLOT_INSERT | `index u16`, `entryBytes u16`, entry (compacts first when needed, §11.3) |
| 0x11 | SLOT_DELETE | `index u16` |
| 0x12 | SLOT_REPLACE | `index u16`, `entryBytes u16`, entry |
| 0x13 | SLOT_TRUNCATE | `fromIndex u16` |
| 0x18 | FIXED_INSERT | `index u16`, entry (W bytes) |
| 0x19 | FIXED_DELETE | `index u16` |
| 0x1A | FIXED_PUT | `index u16`, `offInEntry u16`, `len u16`, bytes |
| 0x1B | FIXED_TRUNCATE | `fromIndex u16` |
| 0x1C | FIXED_APPEND | `count u16`, `count·W` bytes |
| 0x20 | APPEND | `len u16`, bytes at `lower`; `lower += len`, `itemCount += 1` (undo pages) |
| 0x28 | MAP_SET | `pageInGroup u32`, `code u8` (space map; 0–3, 3 = RETIRED [D542]) |
| 0x29 | UNITS_SET | `firstUnit u16`, `count u16`, `value u8` (dynamic bitmap) |
| 0x2A | DYN_RETIRE [D542, 3436] | no field; the page must be DYNAMIC with `itemCount` 0 and unit bits 0–254 clear; sets bitmap bit 255 (§10.1) |
| 0x30 | META_SET | `slot u8`, `value u64` |

### 14.5 Record types

| Type | Name | txid | Blocks | Main data |
|---|---|---|---|---|
| 0x01 | WRITE | T | data page (+ its dynamic page) + undo tail page (`APPEND`); no undo block for the in-place rewrite of a node or relationship version T wrote with the same cid [D570, 3426]. The first undo record of T brings its TXHDR: see below [4252] | `cid u32`, reserved u32, `undoPtr u64` (new undo record; without an undo block, T's newest undo record, unchanged) |
| 0x02 | TX_BEGIN | T | undo tail page (`APPEND` TXHDR) | `stream u16`, reserved, `txHdrPtr u64`. Only for a T that commits without an undo record; earlier builds log it for every T [4252] |
| 0x03 | COMMIT | T | TXHDR page (`PUT` state, commitTS) | `commitTS u64`, `txHdrPtr u64`, `deltaCount u32`, reserved u32, `deltaCount × (key 24 B, delta i64)` |
| 0x04 | CLR | T | restored page(s) (+ space-map/dynamic pages for frees) | `undoNxtPtr u64` (next record to undo; TXHDR pointer when none) |
| 0x05 | END | T | TXHDR page (`PUT` state ROLLED_BACK) | `txHdrPtr u64` |
| 0x06 | UNDO_PAGE_INIT | T | new undo page (`INIT`), previous tail (`PUT nextPage`), directory page, space map | `stream u16` |
| 0x07 | SMO | 0 | every page of the modification + space map + root directory/meta | `treeID u32`, `smoKind u8` (1 split, 2 merge, 3 redistribute, 4 root grow, 5 root shrink, 6 sub-tree create, 7 sub-tree drop) |
| 0x08 | SYS | 0 or T | per kind | `sysKind u8`: 1 TOKEN_CREATE, 2 META_SET, 3 ID_TAKE, 4 COUNT_FOLD, 5 STATS_PUT (STATS leaf insert or delete; for a chained bundle's insert also the props.bin meta page clearing `statsPendingChain`, §12.8) [D545, 3443], 6 OVF_WRITE (chain pages, `INIT` with payload; for a statistics chain also the props.bin meta page moving `statsPendingChain`, §12.8 [D545, 3443]; the head run of a packed chain with its dynamic page's run ops and space-class `MAP_SET`, §10.5 [D629, 3524]), 7 PAGE_FREE (RETIRED → FREE), 8 ID_RETURN (never-used ids returned to a free-id tree; free-id leaf blocks; empty body) [D542, 3436], 9 PAGE_RETIRE (SPACE_MAP blocks with `MAP_SET` ALLOCATED → RETIRED, in dense.bin, index.bin, and props.bin for statistics chains [D545, 3443]; empty body) [D542, 3436]. Every statistics record has an empty body |
| 0x09 | PURGE | purged T | per kind | `purgeKind u8`: 1 REMOVE (slot clear, free-id bit (with the free slot's `epoch` increment for a rolled-back insert, §15.6 [D558, 3436]), run/chain free, `DYN_RETIRE` of an emptied dynamic page, stale index entries, dead dense entry, user-key entries and KEY_BY_ID purge cursor (§12.4) [D544, 3424]; guarded by "head still denotes T's version", or — for a version superseded before purge — by the back-link of the superseding undo record, which it cuts, §13.3) [D542], 2 ADVANCE (directory entry — `headPtr` and `headPageSeq` when the head moves, `freeFromPage` always [D614, 3523] — + freed undo pages; or the `headPtr` of several entries of one directory page and nothing else [4221]; or, for a purged transaction whose advance is deferred, only `HAS_PURGE_WORK` of its TXHDR, cleared [4111]) |
| 0x0A | CHECKPOINT | 0 | none | §14.6 |

**Begin of a transaction** [rmp #4252]. The first record of T that appends an undo record, a WRITE or a transactional SYS, appends the TXHDR of T right before it, on the same undo page: its block has `APPEND` TXHDR, for the first TXHDR of the page `PUT firstTxHdrOff`, then `APPEND` of the undo record. So an undo record directly behind the TXHDR of its transaction begins that transaction. Under an image of the page the same is read from the image, by the size in the trailer of the record before, its kind and its txid; a TX_BEGIN record may have come before it then, and the second begin changes nothing. A transaction that ends before its first undo record logs no record of its own but, at most, the `UNDO_PAGE_INIT` of a page it linked ([design](design-header-with-change.md)).

### 14.6 CHECKPOINT main data

| Off | Width | Type | Field |
|---|---|---|---|
| 0 | 8 | u64 | `redoLSN` (= P0) |
| 8 | 8 | u64 | `maxCommitTS` |
| 16 | 2 | u16 | `hwCount`: streams with a non-zero txid sequence high-water (≤ 4 096) [D556] |
| 18 | 2 | u16 | `attShardCount` |
| 20 | 4 | u32 | `attEntryCount` |
| 24 | 10·hwCount | — | high-water entries (I5), strictly ascending `stream`: `stream u16` (< 4 096), `highWater u64` (≠ 0); a stream without an entry has high-water 0 [D556] |
| … | 8·attShardCount | u64[] | per-shard `capturePos` (≥ `redoLSN`) |
| … | 40·attEntryCount | — | ATT entries: `txid u64`, `txHdrPtr u64`, `lastUndoPtr u64`, `undoNxtPtr u64` (0 = none), `state u8` (1 ACTIVE, 2 ABORTING), reserved u8, `shard u16`, reserved u32 |

### 14.7 Sizes
WAL credits are taken before the data X latch (3390 C8) **per record shape**, not as one fixed constant: `blocks × (PageSize + 64) + 64 + frame header`, where `blocks` counts every block the record may carry as a full-page image. A WRITE record has 2 blocks for a body held in its slot (data page, undo tail), 3 for an in-place run rewrite (+ dynamic page) and 4 for a new run (+ SPACE_MAP page, whose class change §10.2 logs in the same record), which exceeds `MaxWriteRecordBytes` = 49 408 (task 3420 FINDING 4514). `MaxWriteRecordBytes` remains the credit of a single-block-plus-undo record (B+tree leaf WRITE). `MaxSMORecordBytes` = 805 016. The existing 1 GiB frame cap stays the decoder's allocation bound.

### 14.8 End of the log [rmp #3996]

**Device.** The rules rest on four assumptions. Damage outside them (bit rot, lost files, foreign writes) is *media damage*.

| Id | Assumption |
|---|---|
| A1 | When fsync returns nil, every byte written before it is durable |
| A2 | A 512-byte aligned sector is written whole or not at all |
| A3 | A sector never written since the file was extended reads as zeros. Where this fails (ext4 `data=writeback`), a power failure can lead to a refused open, never to a dropped commit |
| A4 | After a power failure any subset of the unsynced sectors may be present, in any order, and the file size may be the old one, the new one or, for a log segment, any between |

After an fsync that failed, A1 holds for the bytes written since then only: the pages it did not write can still be read, and no later fsync writes them (§15.7 step 2) [rmp #4050].

**Writer rule.** Every `write(2)` to a segment ends at a frame boundary or at a file offset that is a multiple of 4 096. A sector therefore holds all bytes of a frame that belong to it, or none of them, and then only zeros from the start of the frame. Segments are never recycled, because old frames would break this.

**Zeros ahead of the end.** A writer may keep zeros after the last frame of the active segment, so that a commit does not change the size of the file: a write of zeros keeps the writer rule and comes before the fsync of its round, the next frame goes over them. A segment that has a successor ends at its last frame: zeros never go beyond the target size at which a segment is left. A closed store has none; a log that was in use has at most 1 MiB. They are rule C1, so every reader of this section opens such a log ([design](design-log-fill-ahead.md)).

**V** is the end of the longest valid prefix: every frame has both checksums, the store id, the expected `pos` and the expected `prevLen`. A **witness** proves that the log was durable beyond V:

| Id | Witness |
|---|---|
| W1 | `durableFloor` of the control file is above V. It is the end of the last CHECKPOINT record, durable before the control file was written |
| W2 | after V, in the same segment, a header with a right checksum and this store id, at the position its file offset implies, whose `durablePos` is above V |
| W3 | a later segment holds a non-zero byte after its header; a segment is fsynced before its successor receives a byte |
| W4 | `redoPos` of a checkpoint stamp of a data file is above V (§5.5) |

W2 looks for the magic at every byte. The position test makes the image of a log inside a user value harmless.

The frame at V is **unwritten in part** when it leaves the file, or when a sector that it touches holds only zeros from V, or from the start of the sector, to its end. A frame that was written has no such sector (§14.1, mask). When its header does not verify, only the sectors of the 48 header bytes count.

| Rule, in this order | State at V | Open |
|---|---|---|
| C4 | the oldest retained segment is missing, or there is a gap | refuses the store: `wal.ErrSegmentGap` |
| C2 | a witness | refuses the store with `*store.LogDamageError`; nothing is written |
| C1 | the end of the file, or zeros to its end | opens; the zeros are cut. Not reported: a log in use ends so |
| C3 | a frame unwritten in part | cuts the log at V, fsyncs, opens; `PagedOutcome.DiscardedTail` holds the range and what was still readable in it |
| C5 | any other frame that does not verify | refuses as C2: every sector of the frame was written, so it was changed afterwards |

Every rule is applied before anything is removed or cut. A log that ends at or below the redo point, or inside or before the CHECKPOINT record, is C2 by W1, so its bytes stay for a repair.

**Where a reader begins.** An open reads the oldest retained segment from the redo point, not from its start: recovery uses no frame below it. The writer that looks for V and recovery both begin there. Below it they check only the segment header, the first frame, which gives the position of all others, and the header of the frame before the redo point, to which the first frame read is linked. When one of these, or the header at the redo point, does not fit, they read the segment from its start and decide as this section says. So damage of any other obsolete frame no longer refuses the store. No result can come from it, and the checkpoint that lets the segment go removes it. `gograph-check` reads every retained frame and reports it (`wal-frame`). The first open of a copy (§5.6) begins there too, so the backup of such a store opens. It still writes the whole last segment again (§15.7 step 2a).

**A power failure or a killed process never gives C2 or C5.** Everything up to the end E of the last completed fsync is intact, so V ≥ E, and every witness names a position ≤ E. The frame at V was then never durable. If no sector of it were missing it would be valid, by the writer rule.

**What stays undecidable.** Only media damage of the last seconds before a stop can give these cases, and only until the next checkpoint. **The commit concerned may have been acknowledged.** After a power failure or the death of a process neither can occur, and no commit in a discarded range was acknowledged:

| Id | Case | Open |
|---|---|---|
| U1 | damage that leaves only zeros in a sector, or in the part of it that belongs to the last frames, of the last one or two fsync rounds: a sector that the medium gives back as zeros, two or more flipped bits, or a file that ends inside the frame | C3: opens and reports the range; the frame at its start counts in neither `Frames` nor `Commits`, because it cannot be read. Where only zeros are left from V to the end of the file, C1: opens without a report |
| U2 | after the last checkpoint, the log is cut exactly between two frames, or its last segment is deleted | C1: opens |

`check.Verify` names the pages that are newer than a log which U2 has shortened, as long as no new write has passed their LSN. `check.Repair` with `CutLog` ends a log with proven damage (C2, C5) at V, in a copy, when `durableFloor` ≤ V, no stamp has a `redoPos` above V and no page an LSN above V; it reports the commits it drops.

A write that returns short breaks the writer rule; the writer then stops. A power failure right after it can lead to a refused open, and loses no acknowledged commit.

---

## 15. Protocols bound to the format

### 15.1 Write ordering and latch order (3390 C5, C7, C8) [c4310] [c4312] [c4313]
* Before the data X latch, holding nothing: make the page resident; ensure the stream's tail undo page has at least the caller's reserved bound free — the largest undo record the write can append, ≤ `MaxUndoRecordBytes` — else `UNDO_PAGE_INIT` (task 3414, DECISION 4464); take the WAL credits of the record's shape (§14.7). Waits honour `ctx`.
* Latch order (outermost first): B+tree pages top-down, siblings left to right (upward only by restart); one data-record page; **that record's dynamic-run page** (amendment); own undo tail, then a new undo page; shared metadata pages (directory, space map, meta, root directory) ascending page id; ATT shard; WAL reservation. Purge, rollback and recovery copy an undo record out and release the undo latch before latching data; the restore of a node or relationship then reads the record's back-link again, after its data and dynamic pages (§15.5). Background paths use try-acquisition only. A versioned B+tree entry (dense entry, schema record) is written leaf first: the undo record is prepared, latching the undo tail, while the leaf's X latch is held, and the header with its undo pointer is stored in the entry before the leaf change is applied [D543, 3418, 3422]. A purge record that cuts a back-link (§13.3) latches the undo page after the data and dynamic pages and before the space-map pages; it latches the data page only while the writer of that undo record is uncommitted (§15.6).
* Inside X: if the frame is clean, set DIRTY and `recLSN` = insert position read now; reserve the record (FPI decision re-checked); apply the change; set page LSN = record end; copy the record.
* Write-back: S latch, pin, draw the frame's write ticket, copy, release, CRC on the copy (none on an all-zero page, §1.8), `SyncGroup(copy's pageLSN)`, or up to the LSN of the content that an allocation zeroed in the frame when that is higher (rmp #3950), then under the frame's write mutex `pwrite` only if no later ticket of the frame was written; clear DIRTY by CAS only if this write-back wrote and the frame version is unchanged; unpin. No latch across force or `pwrite`; the pin keeps the frame bound while the write-back is in flight (rmp #3729).

### 15.2 FPI horizon
`FPIHorizon` = P0 of the latest begun checkpoint (0 before the first). A block gets an image iff page LSN ≤ `FPIHorizon` (PG `needs_backup`, `xloginsert.c:604-610`).

### 15.3 Checkpoint [c4281]
1. Under the reservation, read P0 and set `FPIHorizon = P0`.
2. Flush, rate-limited (D27), every frame with `recLSN < P0`. Make the WAL durable to P0. Then, for each data file: write its stamp with `seq` = sequence of the control file + 1 (§5.5), and `fsync` the file.
3. Count fold: wait until the visible frontier covers every commit appended before P0, then fold RAM deltas into COUNTS (`SYS COUNT_FOLD`), updating `count` and `lastChangeTS`. A counter whose new deltas sum to zero is still written, to advance `lastChangeTS`: recovery reads COMMIT records only from P0 (§15.7), so a cancelling pair with one delta before P0 and one after would otherwise be replayed in part.
4. Capture ATT shards (each `capturePos ≥ P0`) and stream high-waters; append CHECKPOINT {redoLSN = P0, …}; `SyncGroup`.
5. `MarkCheckpoint(P0, end of the CHECKPOINT record)`: the control file with both positions, the second as `durableFloor` (§14.8); `ReclaimSegments` below P0, then the segments below it that an earlier process left (§15.7 step 2b).

After step 2, min recLSN over dirty frames ≥ P0, so 3390 C7's `min(P0, min recLSN)` equals P0 (FINDING 4271).

### 15.4 Commit
Commit ts allocated before the WAL force; COMMIT record (with count deltas) appended; `SyncGroup`; commit-status entry stored COMMITTED(ts) with one atomic store; `PublishCommit`. The leader of an fsync round does the last two for all commits of the round ([design](design-group-publication.md)) [4250]. A commit never waits after the force (3390 C9 back-pressure points are stream acquisition and before `AllocateCommitTS`).

A transaction that opened a writer but changed nothing logs neither COMMIT nor END, and waits for no sync [4252]. A new token (label, type or property key) is a change.

**Transaction size limit [D654, rmp #4060].** The main data of a COMMIT record is 24 bytes, then 32 bytes per count delta: one per distinct counter the transaction changed. A transaction may change 524 288 counters (`count.MaxTxDeltas`, a record of 16 MiB), whatever the size of the WAL buffer. The write that would cross the limit fails with `paged.ErrTxTooLarge` before memory is taken for it, and the transaction can only roll back. The deltas are charged to the memory budget and to the running statement as they grow, so a refusal by one of these comes at the same place.

The WAL credits of the record, its main data plus one record credit (`MaxWriteRecordBytes` + the 48-byte frame header), are taken before the TXHDR latch as long as they fit half of the WAL buffer. A larger COMMIT takes one record credit only. Its frame is written by the committer itself, under the write lock of the log, while it holds the X latch of its TXHDR page and its ATT shard; if the frame itself still fits half of the buffer, it goes through the buffer and may wait for the log to be written. Neither waits for a latch, because no writer of the log waits for one. Every other commit waits for the end of that write, and what later transactions commit becomes visible after this one is.

Before a frame above half of the buffer gets its position, the writer allocates its disk space, and that of the frames that may still go before it, beyond the end of the segment, without a change of the file size (`fallocate` with `FALLOC_FL_KEEP_SIZE`, `F_PREALLOCATE`). Zeros that lie there already (§14.8) are part of that space. The frame goes to that segment, above its target size if need be. Without space the append fails with `wal.ErrNoRoom`, nothing is logged, the TXHDR is restored under its latch, and the commit fails with `pagefile.ErrDiskFull`: the transaction rolls back and the store stays usable. Where the system or the file system cannot allocate ahead, a disk that fills in the middle of the frame stops the store, as it does for a smaller frame.

### 15.5 Rollback
Runtime abort and loser undo share one path: from `undoNxtPtr` (if a CLR exists) or `lastUndoPtr`, walk back; for each UPDATE restore `prevHeader` + before-image (or clear the slot when `INSERTED`; free the new run when `NEW_RUN`), IDXINS delete, IDXBIT clear (nothing for a no-flip IDXINS or IDXBIT, §13.3 [3739]), CHAINALLOC free (a chain page: `MAP_SET` FREE; a packed chain's head run [D629, 3524]: the run's units zeroed and cleared, `itemCount` decremented and the page's space class set, the page staying DYNAMIC) — each as a CLR with `undoNxtPtr` = predecessor; at the TXHDR emit END. The undo pointer restored into a node or relationship slot is the back-link the undo record holds while the restore holds the record page: 0 when purge has cut it (§15.6) [3942]. Before it restores the UPDATE of a node or relationship, rollback appends to the transaction's own stream a no-flip IDXINS or IDXBIT record (§13.3) for each index entry of the undone version that is still present and that the restored version does not justify: the write may have ended before it logged one, and purge of an older removal may have kept the entry for the undone version (§15.6) [3972]. A write that changes a version of its own statement in place (D570) allocates its chain after the UPDATE record of that version, so rollback frees the chain first; the records are then logged before the first page or head run of the chain is freed. These records are WRITE records after CLRs of the same transaction; undo passes over them. Apart from an undo page they may need, which the undo limits do not refuse, rollback never allocates; when the disk is full it goes on without the record, and the entry may stay as a candidate that every reader rejects. Cancellation hands the rest to the bounded rollback pool (3390 C14).

### 15.6 Purge and reuse (3390 C10, 3436, 3391 change 5) [c4315]
* Committed T is purged when `T.commitTS ≤ horizon`, in commit order across all streams: purge keeps a min-heap of the stream heads keyed by commit timestamp (a rolled-back head by `freeTS + 1`). A head absent from the commit-status table is a transaction of a previous incarnation. It is keyed by the commit timestamp its TXHDR holds (0 for a rolled-back one), which is at or below the clock floor restored at open (§15.7), so it precedes every head of the current incarnation. It is purged whatever the horizon, since every snapshot sees it. A head this process has already forgotten is already purged and waits only for its ADVANCE (key 0). The data-side purgers depend on this order, after a restart too: the index purger and the superseded walk reach an earlier transaction's version only through the newer versions of the same chain, which a later transaction's purge cuts or clears; purged out of order, the earlier transaction's stale index entries and the storage only its before-image references were never removed [3755].
* No page of undo.bin is used again while a walk that an open can begin may still reach it [4111]. The walk of a committed T reads the undo of the transactions that wrote its entities later. Those are purged after T, and only then are their pages freed. So the log says that T is purged, by the `ADVANCE` past it or by the mark of a deferred one (§13.2), before purge takes the next transaction: a crash that loses the one loses the frees too. This is about a T with `HAS_PURGE_WORK`, and one that was rolled back. The walk of any other T hands out no record and follows no link, so the `ADVANCE` past a run of those may come at the end of a purge pass [4221].
* Stores of builds without that mark [4111]: an unmarked T at the end of a full page may be purged already; on disk it looks as one that is not. For a T that ended before the open, purge therefore uses a back-link only when it leads into an ALLOCATED page, to a record at or after its stream's head, of the same entity, and of the transaction that the version's stamp names when that is a txid. Above an unpurged T every version is of an unpurged transaction, so a link that fails shows that T is purged: purge skips the rest of T and marks it. When T does not end at the end of a full page, such a link is corruption. A record that fits by chance changes nothing: every record of the entity that such a walk can meet was written after the newest cut of the chain, so one that names a record of T is the one that replaced T's version, and purge has freed nothing of the two versions.
* A committed TXHDR of an absent head whose commit timestamp is above the visible frontier — never below the clock floor restored at open, which bounds every replayed COMMIT — is corruption: purge fail-stops the store [3768].
* In a store closed cleanly, every dynamic run and every ALLOCATED overflow-chain page of props.bin is referenced by a live version (the head or a before-image in the live undo history, for nodes, relationships and schema entries), a token, user-key or statistics chain, a user-key purge cursor, or the pending statistics chain; anything else is a leak [3769]. While a transaction is in flight, a chain it allocated may be referenced only by its CHAINALLOC undo record.
* An ABORTED entry and its undo are freed only when `Horizon.Oldest > freeTS` or no reader is registered at a check that starts after END (3390 C10).
* Node and relationship ids, pages and chains freed by T return to their free sets (a node id with the last epoch excepted, §7.5) only after purge has passed T's commit ts; freed slots keep `epoch`; reuse increments it (an insert into a free slot must carry `epoch + 1`, nodes and relationships alike).
* Rolled-back insert [D558, 3436]: purge of a rolled-back T visits each node and relationship UPDATE record with `INSERTED`. Guard: the slot is free and its `epoch` is the one rollback left, `epoch(prevHeader) + 1` (mod 2^24). One `PURGE REMOVE` record, txid T, holds the free-id leaf (bit set) and the record page (the free slot zeroed except `epoch`, which is incremented), in that latch order. The `epoch` increment is the idempotency marker: a re-walk of T after a restart (the record durable, the stream head's `ADVANCE` not) finds another `epoch` and changes nothing, even when an allocator has already taken the id again (`ID_TAKE` cleared the bit) and not yet written its slot. A set free bit with the guard true changes nothing either.
* Rolled-back no-flip index records [3739]: purge of a rolled-back T visits each IDXINS and IDXBIT record; for a no-flip one (§13.3) it walks, under the entity's stripe, the entity's versions from the head and removes the entry in a `PURGE REMOVE` record, txid T, when none of them carries it. The walk is bounded by M = max(the highest horizon any purge pass of this process has used, at least the visible frontier when purge started; the horizon sampled at the walk). No live snapshot starts below M, and no writer committed above M has been purged. The walk reads a version's undo record only while its writer is in flight, rolling back, or committed above M; it ends at a version committed at or below M or written by a writer no longer in the commit-status table, which every reader sees. When the writer of a version read has been rolled back to its end meanwhile, the entity has another head, and the walk begins again. Removal of an absent entry changes nothing, so a re-walk after a restart is idempotent. Without it, an entry kept by the purge of a removal because the re-adding version was the uncommitted head stayed for ever once that version rolled back.
* Index entries of a retired version [4059, 4064]: T's UPDATE R replaced version V0 by V1. Purge removes an entry of V0 unless V1 holds it as well, or a version from the head down to the newest one that every reader sees (M as above) does; the walk is that of a no-flip record. An entry that V1 holds is left to V1's own purge. Two versions with the same bytes of a property, inline or the reference of its chain, have the same value: V0 and V1 are both unpurged, so the chain has existed since V0 was written, is never changed (§10), and no other chain can have got its place. A version between V1 and the newest one every reader sees may therefore name an entry that is gone already; no snapshot reads it, and its purge finds nothing to remove.
* Superseded versions [D542, 3436]: when the head no longer carries the version T's UPDATE R produced, purge walks the undo chain from the head to the UPDATE R2 whose `prevHeader.undoPtr` is R, frees what R's before-image references and R2's before-image does not, and cuts R2's back-link in the same `PURGE REMOVE` record (§13.3). While R2's writer is uncommitted, purge cuts under the record page's latch and only if the head is still a version of that writer, else it starts again; with §15.5 this keeps a rollback from restoring a link to R, which a re-walk of T after a restart would follow to freed storage [3942].
* Large versions [4057]: when the chain pages that one purge step frees are more than 4 096, or lie on more than 32 space-map pages, they do not fit in its `PURGE REMOVE` record, and purge takes three steps. (1) `SYS PAGE_RETIRE` records mark every one of them ALLOCATED → RETIRED, at most 256 per record; the version still names them, their content stays, and a page already RETIRED is skipped. (2) The `PURGE REMOVE` record changes the slot, or cuts the back-link, and frees the runs. (3) `SYS PAGE_FREE` records set them RETIRED → FREE. A crash before (2) leaves a version that purge meets again, with the same chains; after (2) nothing names the pages, and the next open finds them in the space maps (§15.7 step 7a). A chain with RETIRED pages is therefore sound when a committed version has replaced the one that names it, or when the record is deleted, and damage in a live version. A build from before this rule frees every RETIRED page of props.bin at its open, also one that a version still names: do not open a store with it that ended between (1) and (2).
* Packed chains [D629, 3524]: purge frees a packed chain's head run like a body run, in the same `PURGE REMOVE` record as its whole pages and the record's body runs (§10.5: at most 34 runs per record).
* Emptied dynamic pages return to FREE (`DYN_RETIRE`, §10.1); retired B+tree pages and the retired chain pages of a statistics generation [D545, 3443] are freed RETIRED → FREE by `SYS PAGE_FREE` once no reader began before their retirement (§6, §12.8).
* Rolled-back schema CREATE [D548, 3436]: purge of a rolled-back T visits each SCHEMA `INSERTED` record that carries an image (§12.3). Guard: no SCHEMA entry exists for its `schemaID` (rollback removed it; schema ids are never reused, so a present entry is corruption). Unless another SCHEMA entry names the image's `treeID`, purge drops the tree (`SMO`, DROPPED; already DROPPED accepted) and releases it as §12.1 describes; a cleared directory entry means an earlier run completed it, so a re-run after a crash is idempotent. Tree id reuse: an id is handed out only when its directory entry is clear and no SCHEMA entry names it, and the SCHEMA entry naming a new tree is written before the tree is created, so a re-run never drops a tree another definition owns.
* User keys [D544, 3424]: a long key's KEY_BY_ID chain is freed by several `PURGE REMOVE` records whose progress is the KEY_BY_ID purge cursor (§12.4); purge of one delete stamp logs them in order before it moves to the next undo record. A delete superseded by a revival (§12.4) frees nothing, and node purge of T does not release the id while KEY_BY_ID(X) still holds a key, a check made by the user-key purger, which precedes the record purger in the purge chain, so the id stays allocated even before the revival's node version is written [3708].

### 15.7 Recovery and Open (open item 1) [c4303]
1. Take the lock. Read `wal.control` (§3.4); P0 = `checkpointRedoPos` — the only recovery start point.
1a. Open the six files; validate page 0 of each (§5.1), its links (§5.6), its stamps (§5.5) and the codec names; find the end of the log (§14.8); read every page when the directory is a copy (§5.6). Nothing has been written so far: an open that refuses the store here leaves it as it was [rmp #3996]. Every file is opened without waiting and must be a regular file; neither it nor `pages/` or `wal.d/` may be a symbolic link. A segment longer than 8 GiB is corrupt: a segment is left at its target size, at most 1 GiB, and no direct frame makes one longer than 4 GiB while the next cannot be created [rmp #4125].
2. [rmp #3992] Before Open changes any file it makes durable what it relies on, because the process before it may have died before its own fsync: fsync the active segment (the end of the log that the scan found; a tail that no fsync covered is cut first, §14.8), the store directory (the name of `wal.control`) and the segment directory (the names of the segments). Every older segment was fsynced before the log left it. The data files need no fsync here: the redo point moves only after a checkpoint has fsynced all six.
2a. [rmp #4050] That fsync writes nothing when an fsync of the process before failed: the bytes of the log can be read and are not on the disk. So Open first writes the frames again that end above the highest position **proved** durable, at the same place. It reads them once more for this and verifies all of them before it writes the first; when they do not verify, their pages have left the cache, and Open looks for the end of the log again. The proofs are `durableFloor`, the `redoPos` of the checkpoint stamps, the `durablePos` of every valid frame and the start of the last segment with a frame. Each names a position that a successful fsync had covered before the proof was written, also when the proof comes from the process whose fsync failed later. In a copy they speak of the original, so the whole last segment is written again; of its frames below the redo point only those that every open checks are verified (§14.8). After a clean close nothing is.
2b. [rmp #4050] The name of the control file, or of an empty segment, may also be lost after a failed fsync of its directory. Segments below `oldestRetainedPos` therefore stay until this process has published a control file, because the one before needs them; an empty segment of another process is created anew before it is used.
3. One forward pass from P0, at which the log is entered (§14.8): locate the CHECKPOINT with `redoLSN = P0` (none and P0 = 0 → empty initial state; none otherwise → corruption); load ATT, high-waters, max commit ts; apply ATT-relevant records with position ≥ their shard's `capturePos`; collect COMMIT deltas, max commit ts and per-stream sequences. A `SYS OVF_WRITE` record with a txid moves `lastUndoPtr` to the `CHAINALLOC` it appends; when its undo page block is an image, which holds no `APPEND`, that is the last record of the image [3970].
4. Redo every block: `IMAGE` → restore; `WILL_INIT` → init; else read the page and apply iff page LSN < record LSN. The change is made in the frame of the page. When a block does not apply, recovery fails, and the page cache refuses every write from before the latch of that frame is released, so no file gets a page with half a change. The first record of any page after P0 is an image or an init (§15.2), so a page that fails its CRC before such a record is corruption.
4a. [3740] Read the stream directory (§13.2) and size the commit-status table, the undo store, the rollback pool and purge to cover every stream that holds a loser or work for purge, at least the configured stream count; only the configured streams are handed to new transactions.
5. Restore the clock (`maxCommitTS`) and `next(s)` per stream (I5).
6. Count replay: a COMMIT delta enters the RAM delta log iff its commit ts > the entry's `lastChangeTS`; a delta of a retired counter is skipped (§12.7). The scan keeps the COMMIT main data that carry deltas, in log order, up to 16 MiB and as far as the memory account has room [4229]. Beyond that the deltas are read from the log a second time, P0 to V: keeping all of them would need memory in proportion to the log, and an open must fit the memory budget the store worked with before the crash [4057].
7. Insert every loser (ATT survivor) into the commit-status table as **ABORTING**, keeping its stream, and queue its rollback (from `undoNxtPtr`, else `lastUndoPtr`) to the bounded rollback pool.
7a. [D542, 3436] Complete every RELEASING root-directory entry (§12.1); then, for each index.bin anchor slot still set (§5.2) [3744], mark every page reachable from the anchor page RETIRED (idempotent), clear the slot, and hand the pages over; the tree's shape follows from the anchor page's owner id (§12.1); then [D545, 3443] retire every statistics generation other than `statsGeneration` and the `statsPendingChain` chain (§12.8 step 3; the pages they name are intact because nothing is freed before this step); then scan the SPACE_MAP pages of dense.bin, index.bin and props.bin and queue every RETIRED page not already queued for freeing (no reader of the crashed process survives). The first step reads the 5 directory pages and the index.bin meta page, plus every page of each interrupted release and of each interrupted bulk load (at most 8); with neither, it reads only those 6 pages. The map scan reads one map page per 1 022 MiB; the statistics step reads only the entries and chains of an interrupted refresh (none after a completed one, at most one statistics set otherwise), which keeps D29. A RETIRED page of props.bin that the scan finds is held back until purge has passed every transaction committed at the open: a version whose purge a crash interrupted may still name it (§15.6) [4057].
7b. [rmp #3751] Unless the last valid record of the log is the CHECKPOINT record with `redoLSN = P0` (step 3), run one checkpoint (§15.3), unthrottled, after step 7a and before Open returns. Its redo point is the WAL insert position after step 7a, so `checkpointRedoPos` moves to at least the end of the recovered log. Its ATT captures every loser as ABORTING (step 7), so the next recovery still rolls back each loser that has not finished. A failure fails Open. A checkpoint that fails before `MarkCheckpoint` leaves the previous `checkpointRedoPos` in force. One that fails in or after it may leave either position in force, each with a complete checkpoint. Either way the store recovers from the WAL. When the step is skipped, the log from P0 holds only what that checkpoint logged while it ran. Any record appended after it, including step 7a's, makes the next Open run this step, so the replayed tail does not grow across reopens.
8. Open returns. Losers are rolled back in the background: their stamps resolve ABORTING (invisible to readers, which follow `undoPtr`), and writers wait on their txid. The rollback pool starts only after purge has read every stream and counted its pages, because a rollback may link an undo page (§15.5) [3972]. Undo invariant I4 becomes: *every loser is in the commit-status table as ABORTING before Open returns*. Open reads page 0/1 of each file, the pages touched by the WAL tail and the COUNTS entries of replayed deltas, which keeps D29 (< 1 % of pages) independent of loser size.
8a. [rmp #3752] A schema definition found POPULATING at Open belongs to a CREATE never acknowledged: `CreateIndex` and `CreateConstraint` acknowledge only once the definition is ONLINE, and drop it on failure. After the background services start (step 8), and before Open returns, one write transaction drops every such definition. It waits, bounded by Open's context, for any loser that holds a definition's newest version to finish its rollback (a schema head owned by an ABORTING transaction is a wait, not a refusal). Open's duration then includes that loser's rollback. No statement of this Open lists such a definition. If that transaction does not commit, Open fails and the definitions stay POPULATING for the next Open. If it commits but reports an error, Open fails and the definitions are already dropped. A definition committed POPULATING through `Tx.CreateSchema` or `Tx.SetSchemaState` and not made ONLINE in the same open is treated the same way (user decision, sprint 384).

### 15.8 Close (3390 C12, C15; 3392 R6)
Refuse new work → cancel a running backup and wait (ctx) for its end [rmp #3997] → wait (ctx) until `Horizon.Active() == 0` and `Horizon.Unregistered() == 0` → stop prefetch → let purge finish, for at most 1 s [rmp #3998] → stop purge and the rollback pool (pending rollbacks stop at a CLR boundary and stay in the ATT) → return unused id extents → final checkpoint, unless the log ends with the record of the last complete checkpoint and no page is dirty → stop writers and evictor → retire the frames nobody holds and release their memory → data files and WAL close. The arena is unmapped by the garbage collector once nothing refers to it [rmp #4010].

A checkpoint is left out only by comparison of positions: anything logged since, by a commit, a rollback, purge or the open itself, moves the end of the log, and a checkpoint that was begun and not completed counts as none. The changes that were logged while the last checkpoint ran, its count fold among them, stay in the log from its redo point. The next open redoes them; it then has dirty pages, and its close runs one more checkpoint. From then on a session that only reads writes no data file.

### 15.9 Count exactness at a snapshot (open item 2) [c4297]
* RAM keeps, per counter, the deltas of committed transactions with commit ts > horizon, ordered by commit ts, folded or not.
* `count(s) = count − Σ(folded deltas with ts > s) + Σ(unfolded deltas with ts ≤ s) + own uncommitted deltas`.
* The log is charged to the shared budget (D17a) and bounded by `CountDeltaLogMaxEntries` (RAM constant, set by 3442); trimming records `exactFloorTS`; only a snapshot with `s < exactFloorTS` declines to the exact path. On disk only `(count, lastChangeTS)` is stored.

### 15.10 Online backup [rmp #3997]
A backup is a store: a copy of the data files made while the store is in use, and the log that repairs it.

1. Read the bounds of §1.8 of every file (**B**). Place a hold on the WAL at the redo point in force, run a checkpoint c, and move the hold to P0(c). A hold keeps segments from being removed; it is in memory only.
2. Draw a new `lineage`.
3. For each data file, take its size once and read its pages from the file. A page whose checksum is right is copied. A page of zeros is copied as it is, unless it lies below B: then it is damage. A page with a wrong checksum was being written; it is read through the page cache, which holds it, or reads it when no write of it can be running. Page 0 gets the header and one stamp {c, new lineage}.
4. Read the insert position and make the WAL durable to it: **E**.
5. Copy the segments from the one that holds P0(c), cut at E.
6. Write the control file last: sequence c, P0(c), `durableFloor` = E, the new lineage, its own identity.

Before step 3 the directory of the backup gets the empty directory `.unfinished-copy/` (`pagefile.CopyDir`), durably; it goes after step 6. Without a control file beside it the copy was never finished (§3.3). The copy that `check.Repair` writes has the same mark [rmp #4045]. Then the parent of the directory is fsynced, also when the directory was there before. A directory that already has the mark was taken by a process that ended in between: its name may be lost, so it is made anew first, by a rename to `<dir>.failed-<number>` and back [rmp #4053].

**Names are durable before the first commit** [rmp #4053, #4054]. Before an open or a creation returns, every name from the parent of the store down to its files is durable. The control file proves it: whoever publishes one has made all names durable before, so an open whose control file carries the identity of its own place (§5.6) does not read or sync the files for this. It proves nothing of a name that was changed since: a store that is moved keeps the identity of its files, and its new name may not be durable. So every open, once its checks have passed and before it changes anything, fsyncs the parent of the store, that of a symbolic link through which it is opened, and `pages/`; §15.7 step 2 does the rest. When one of these fsyncs fails, the open is refused with an error that names the directory. A directory above the store that may not be read is replaced by a sync of the whole file system of the store on Linux, and left out elsewhere; one whose file system is read-only or cannot sync a directory is left out [rmp #4112]. The first open of a copy (§5.6) does the work once all checks have passed, with its progress in the directory `.unsynced-copy` (`pagefile.UnsyncedDir`), as the names of empty directories. The next open of a copy obeys what it finds there, whatever has been written over the copy since, and wherever the directory is now.

| Name | Meaning | The next open |
|---|---|---|
| `<file>.begun-<digest>`, without `done` | the fsync of the data file was begun; the digest is a CRC-64 over its page headers and page 0 | writes every page again and fsyncs them, 256 MiB at a time, while the digest is the same and each piece is what the check of this open read; else refuses the copy |
| `<file>.at-<page>` | that is done below this page | removes the note, fsyncs the whole file, because another one with the same content may be there now, sets the note again and goes on there |
| `<file>.done-<digest>` | the file is durable with this content | fsyncs it like a file without a note: that costs nothing when it still is the same one |
| `names` | the fsyncs of `pages/`, `wal.d/`, the store directory and its parent were begun; without a file identity: one of them failed | refuses the copy |

Then the open makes `.unfinished-copy/log-<end of the log>`, removes `.unsynced-copy`, runs recovery with the end of the log written again (§15.7 step 2a), and removes `.unfinished-copy/` when its checkpoint has published a control file. An open of a copy whose log ends before the noted position refuses it. A store that is no copy ignores both directories and removes them.

**Why it is right.** Every change below P0(c) is in the files before step 3. A page read later has an LSN ≤ E: from a file, because a page is written only when the log is durable to its LSN; from the page cache, because its record was reserved before the read. The first change of a page after P0(c) is an image, so redo rebuilds an old or mixed page. A bound in B was published after its record was appended and is read before P0(c), so checkpoint c has written every page below B. `durableFloor` = E makes a shortened log a refusal. The backup holds exactly the commits whose COMMIT record ends at or below E; transactions in flight at E are rolled back when it is opened.

---

## 16. Page-cache metadata and platform constants [c4304]

| Item | Layout |
|---|---|
| State word (u64) | bits 0–39 version; 40 X; 41–47 shared count (max 127, acquirer parks at saturation); 48 X_PENDING; 49 WAITERS; 50 DIRTY; 51–53 usage (saturating at 4); 54–57 pin count (max 15); 58–59 frame state (0 BOUND, 1 FREE, 2 FILLING, 3 EVICTING); 60–63 reserved 0. Optimistic validation compares bits 0–40 only. |
| Binding word (u64) | bits 0–47 page number; 48–55 file kind; 56–63 reserved; all ones = unbound |
| recLSN | separate `[]uint64`, valid iff DIRTY |
| Page-table entry | `uint32` frame index; `0xFFFFFFFF` unmapped |
| Metadata cost | 16 B per frame dense (state + binding), + 8 B recLSN, + 32 B of check marks (four per frame, `pagecache.FrameTable.MarkChecked`, rmp #4175); pointer-free arrays (3392 R5); + 24 B per frame of write-back ordering (mutex, ticket, written ticket) in the Pager, charged with the I/O buffers |
| Arena | anonymous `mmap` of exactly `PageCacheBytes`; validated: multiple of `PageSize`, ≥ 1 frame, ≤ `MaxUint32` frames, overflow-checked (3392 R4) |
| Frame release | `mmap(MAP_FIXED)` over VM-page-aligned extents only; at 16 KiB one frame = one Darwin arm64 VM page (3384 DECISION 4206) |
| Rings | scan 16 frames, bulk write 1 024, purge 128 |
| NoCache / DirectIO | ON (Darwin data files) / OFF opt-in (Linux; `statx(STATX_DIOALIGN)`, never hard-coded 512 B) |
| Race build | `//go:build race`: frames from `make([]uint64, PageCacheBytes/8)` viewed as bytes |

---

## 17. Error classes for format violations (3393 DECISION 4183)

| Condition | GoGraph error | Bolt status (code only up to Bolt 5.6) |
|---|---|---|
| CRC mismatch, structural or decoder bound failure, header mismatch, undo kind/txid mismatch | typed corruption error (fail-stop) | `Neo.DatabaseError.General.UnknownError` |
| Store poisoned after fail-stop | store unavailable | `Neo.TransientError.General.DatabaseUnavailable` |
| Disk full on data-file extension | typed disk-full error | `Neo.TransientError.Request.ResourceExhaustion` |
| No frame available after bounded laps | `ErrCacheExhausted` | `Neo.TransientError.Request.ResourceExhaustion` |
| Format version / page size / store id / parameter mismatch at open | typed format error | `Neo.DatabaseError.General.UnknownError` |

---

## 18. Review dispositions

| Review | Change | Disposition | Comment |
|---|---|---|---|
| 3390 | C1 dense 16 B metadata | folded (§16) | 4306 |
| 3390 | C2 state word | folded (§16) | 4307 |
| 3390 | C3 binding check | folded (§16) | 4308 |
| 3390 | C4 wait protocol | folded by reference (§15.1, §16) | 4309 |
| 3390 | C5 latch order | folded, amended: dynamic-run page after its slot page | 4310 |
| 3390 | C6 WAL append path | folded (§14.1, §14.3) | 4311 |
| 3390 | C7 dirty/recLSN/checkpoint | folded, refined: flush all recLSN < P0, redo = P0 | 4312 |
| 3390 | C8 no waits in X | folded (§15.1) | 4313 |
| 3390 | C9 per-stream rings | folded (§7.3) | 4314 |
| 3390 | C10 aborted-entry free | folded (§15.6) | 4315 |
| 3390 | C11 hints by S/X holders | folded (§7.4) | 4316 |
| 3390 | C12 Close drain | folded by reference (§15.8) | 4317 |
| 3390 | C13 goroutines | folded by reference | 4318 |
| 3390 | C14 rollback pool | folded and extended to loser undo after Open | 4319 |
| 3390 | C15 Close order | folded by reference (§15.8) | 4320 |
| 3390 | C16 hot pages | folded; modified: page batches are RAM reservations | 4321 |
| 3390 | C17 benchmark cases | folded by reference (§19) | 4322 |
| 3391 | 1 direction codes | folded (§8.5, §12.10) | 4323 |
| 3391 | 2 dense key | folded (§12.10) | 4324 |
| 3391 | 3 inline order | folded (§8.5) | 4325 |
| 3391 | 4 group header | folded (§8.5) | 4326 |
| 3391 | 5 threshold wording, relID reuse | folded (§8.6, §9.3) | 4327 |
| 3392 | R1 atomic copy | folded (§1.3) | 4328 |
| 3392 | R2 aligned words | folded (§1.2) | 4329 |
| 3392 | R3 PageSize constant | folded (§2, §5.1) | 4330 |
| 3392 | R4 arena validation | folded by reference (§16) | 4331 |
| 3392 | R5 pointer-free | folded (§1.5) | 4332 |
| 3392 | R6 Close drain | folded by reference (§15.8, §16) | 4333 |
| 3392 | R7 decoder rules, caps | folded (§1.4, §2) | 4334 |
| 3392 | R8 CRC at fill | folded (§4.3) | 4335 |
| 3392 | R9 race build | folded (§16) | 4336 |

No required change was rejected.

---

## 19. Unmeasured and unverified items

* **UNMEASURED constants** (no GoGraph measurement recorded): `BigValueBytes`, `PropBlockMaxBytes`, `DefaultUndoSpaceLimit`, `DefaultMaxTxUndoBytes`, `IdExtentPages`, per-allocation space-map latch (3390 C16 modification), `InlineAdjBudgetBytes` 4 096 vs 8 192 (3386 honest limit), user-key purge batch (1 024 chain pages, 16 SPACE_MAP pages per record, §12.4) [D544, 3424].
* **UNVERIFIED** (D33): Linux `O_DIRECT` alignment and cost; Linux `MADV_DONTNEED` release. The Linux `DirectIO` path is compiled and vetted, never executed (`store/pagefile/iomode_linux.go`).
* **UNVERIFIED cost**: SHA-256 of oversized keys (> 4 048 B encodings only) not measured in GoGraph.
* The FPI-horizon argument (FINDING 4271) rests on PostgreSQL's design (`xlog.c:7058,7072,7213`; `bufmgr.c:3367,3422`). The paged crash battery (`internal/crashinject/paged_test.go`, build tag `gograph_crashinject`, task 3480) includes a torn page write-back that only a full-page image can restore.

---

## 20. Sources

* GoGraph encoders checked at `f704d660`: `store/pagefile/{format,fileheader,meta,spacemap,datafiles,ids,iomode_*}.go`, `store/pagecache/{state,ring,pager,arena_*}.go`, `store/record/{header,node,rel,dynpage,chain,value,propblock,adjacency,dense,tokens,schema,userkeys,userkeypurge,statsgen}.go`, `store/btree/{format,dir,tree,retire}.go`, `store/undo/{format,space}.go`, `store/wal/{record_v5,main_v5,ops_v5,control,format,insert_v5}.go`, `store/index/keys.go`, `graph/index/count/durable_key.go`, `graph/index/stats/bundle.go`, `graph/mvcc/{mvcc,commitstatus}.go`, `graph/lpg/value/{temporal,point}.go`, `store/paged_open.go`, `store/bulk/{build,build_env}.go`, `graph/lpg/paged/graph.go`.
* Research: `docs/research/sprint-382/phase2-gap-analysis.md` §2.3, §3.3, §5.2–5.5, §8, §13.1, §13.6, §13.7, §14, §15, §18; `phase1-neo4j.md` §2–§4 (Neo4j 5.26.35 / 2026.11.0, GPLv3, insight only); `phase1b-prior-art.md` §4, §6.3; undo design `/Volumes/DataAUX/research/sprint-382/spikes/N2/undo-design.md`.
* PostgreSQL REL_18_7: `src/backend/storage/page/bufpage.c:105-141`; `src/backend/access/transam/xloginsert.c:465-468, 604-610`; `src/backend/access/transam/xlog.c:840-859, 7058, 7072, 7213`; `src/backend/storage/buffer/bufmgr.c:3367, 3422`; `src/backend/storage/buffer/freelist.c:557-606`.
* bbolt v1.5.1 (MIT): `db.go:1141-1156`, `internal/common/meta.go:51` (rejected alternative).
* Spike and review comments: 3384 (4186–4206), 3385 (4191–4207), 3386 (4219–4233), 3387 (4267), 3388 (4236–4252), 3389 (4254–4258), 3390 (4214–4227), 3391 (4238–4246), 3392 (4187–4196), 3393 (4181–4183); sprint 382 comments 494–538.
