# Design: fill the log ahead of its end

Answers rmp #4198. The active segment of the log gets zeros after its last frame, so that most commits do not change the size of the file.
**The format on disk does not change, and neither does what a reader accepts.**

## Problem

A segment grows by append (`O_APPEND`, `Writer.createSegment`). Each commit makes the file longer, so each `fdatasync` must also make the new size durable: on ext4 and xfs
that is a commit of the journal of the file system, a second wait of the device. The commit does not need it. With zeros written beforehand one NVMe disk (ext4, arm64) went from 172 to 350 commits a
second with one worker, and from 688 to 1,494 with eight; the number of syncs stayed the same ([profile](benchmarks/engine-profile-2026-12-30.md)).

## Why no format change is needed

The end of the log is not the size of the file. It is V, the end of the longest valid prefix ([storage format § 14.8](storage-format-v1.md)). Rule C1 of that section already accepts "zeros to the end
of the file" after V, because a power failure can leave a file that has grown without its data. The open cuts them. A build that knows § 14.8 therefore opens a filled log.

| After V in the last segment | What the reader decides | Why it is safe |
|---|---|---|
| nothing | C1, clean end | as today |
| zeros to the end of the file | C1, the zeros are cut | no frame is zero in a whole sector (mask, § 14.1), so nothing was written there |
| a frame with a zero sector, or one that leaves the file | C3, cut and reported | a sector is written whole or not at all (A2). A sector over zeros that did not reach the disk still reads as zeros, as an unwritten sector of a grown file does (A3) |
| a frame with all its sectors that does not verify | C5, refused | written whole, changed afterwards |
| any of these, and a witness beyond V (W1 to W4) | C2, refused | the log was durable beyond V |

What must hold for this table, and how the writer keeps it:

* **Only zeros lie after the last frame.** The bytes are written by this writer into space that never held a frame. Segments are never recycled; that rule stays.
* **A sector still holds all bytes of a frame that belong to it, or none.** The fill starts at the end of a frame. The next frame overwrites zeros, by the same writes as today (§ 14.8, writer rule).
* **A segment that has a successor ends at its last frame.** With zeros there, witness W3 would turn a healthy log into C2. A fill ends at the target size of the segment at the latest, and a segment is left at that size or above it, so the frames have passed
  every zero by then. The writer still cuts before the sync of a rollover, as a guard that costs one comparison. etcd does the same (`WAL.cut`).

The cases that § 14.8 calls undecidable (U1, U2) stay the same two: a medium that loses the last sectors looked like C1 or C3 before, too. One report is lost: the reader said "torn tail" for zeros alone, and now
calls them a clean end (`Log.TailError` is nil), because every log in use has them.

## The fill

* **Who and when.** The goroutine that writes the log fills it, under the write lock, directly after its write and before the sync of the same round. One sync covers the frames, the zeros and the new
  size. There is no new goroutine, no change to the creation of a segment, and no wait that a commit did not have.
* **When the end passes the fill** the next `step` bytes are written, up to a multiple of 4 096: 64 KiB at first, then twice as much each time, at most 1 MiB. So the zeros written are at most
  about the bytes of log written, plus the first step. An idle store, or one that commits ten times, does not pay for 16 MiB.
* **Large writes do not fill.** A round that has a quarter of the step or more to sync pays for its own size change, and doubling a bulk load has no use.
* **A fill ends at the target size of the segment** (`Options.SegmentSize`) at the latest; above it nothing is filled.
* **A round without a sync does not fill**: the fill exists for the sync. A log that is dropped (in-memory graph) writes nothing at all.
* **No `O_APPEND`.** With it every write would go behind the zeros. The writer is the only one of the file (lock of the store); after a fill it seeks back to the end of the frames.
* Only logs of `PagedVersion`. Older versions have no rule for zeros.

## Failures

| Event | What happens |
|---|---|
| The disk is full in the fill | the file is cut at the end of the frames, which gives the space back; the commit goes on; this segment is not filled again |
| The file system reports the full disk only in the sync | as for a failed sync. The store stops up to 1 MiB before it would have |
| The process dies inside a `write(2)` | where the kernel ends a write that is cut short at a page, the rest of the frame begins with a whole sector of zeros: C3. Possible, and neither proved nor excluded: it ends the copy inside the last sector of the frame. No sector of zeros is left then, and the open refuses with C5. The frame was never synced, so no acknowledged commit is lost |
| Another error in the fill | the same as a full disk; an error of the cut or of the seek stops the writer as an error of a write does (§ 15.7) |
| Sync fails | as today: the file is cut at the last durable position, the writer stops |
| Process dies | C1 at the next open. A tail of zeros alone is the normal state of a log that was in use, so it is no longer reported as a discarded tail |
| Power fails | any subset of frames and zeros may be there; every subset is a row of the table |
| `Close` | cuts the fill after its last sync, without another sync. If the cut is lost, the zeros are C1 |

**Allocation for a large COMMIT** (§ 15.4) works beside the zeros. Its range begins at the last frame and covers them. When it fails, `osPreallocate` on Linux gives the space beyond the end of the file back whenever the range
reached that far; before, it did so only when the file ended at or before the start of the range. macOS allocates all or nothing, and counts the blocks that the file has.

**Where A3 does not hold** (ext4 `data=writeback`), a block of zeros that did not reach the disk may show old content. The open is then refused (C5), never a commit dropped, as § 14.8 says of any grown file; the fill makes the range
in which this can happen longer.

A closed store has the size it has today. A running one has at most 1 MiB more. A large COMMIT still allocates its space beforehand (§ 15.4) and is not touched.

## Systems

* **Linux, ext4 and xfs:** the gain above. Zeros are written, not allocated: `fallocate` gives extents marked as unwritten, and the first write of each must log the change of the mark.
* **btrfs, ZFS, and others that never overwrite:** no gain, and up to twice the log bytes in small commits. The upper bound is the reason for the small first step.
* **macOS:** `F_FULLFSYNC` empties the cache of the drive and hides the effect. Nothing depends on it.

## Prior art

| Project | What it does | Taken |
|---|---|---|
| PostgreSQL 17, `XLogFileInitInternal`, `wal_init_zero` | writes a whole segment of zeros and syncs it, "therefore, fdatasync(2) … will be sufficient" | zeros, not holes and not `fallocate` |
| etcd 3.5, `server/wal` | allocates 64 MB ahead; a zero sector marks a torn entry (`isTornEntry`); `cut` truncates the old file before its sync | the cut at rollover |
| Pebble, `vfs/syncing_file.go` | allocates in steps as the file grows | growth in steps by the writer itself |
| SQLite `wal.c` | writes over the frames of the last round; salts tell old frames from new | nothing: it needs recycled space |

## Rejected

* **Whole segments filled by the preparer.** It writes 16 MiB of zeros for a store that commits ten times, twice with the spare, and an open would have to fill the rest of the active segment before its first commit.
* **`fallocate` that changes the size.** Each first write into an unwritten extent changes metadata, which the sync waits for.
* **Recycled segments.** Old frames in new places break rule "all bytes of a frame, or none" and need a format with an epoch for each frame.
* **A flag for the end of the log in the control file.** It is a format change, and a second place that must be synced for each commit.

## Proof

* the crash battery `make test-crashinject`, the host crash tests and the simulated disk (`internal/testfw/simdisk`), which keep any subset of unsynced sectors
* new tests in `store/wal`: every row of the table with a filled segment; a rollover and a crash at each step of it; a full disk in the fill; close and open; sizes of the files
* a count of size changes: 1,000 small commits with a sync each change the size of the segment at most ten times
* commits a second before and after on two disks
