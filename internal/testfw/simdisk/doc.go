// Package simdisk is the crash-simulating in-memory disk of GoGraph's test
// framework: the counterpart of Apache Lucene's MockDirectoryWrapper, whose
// crash() makes every test a potential crash test, adapted to a storage engine
// that relies on POSIX fsync and directory-fsync semantics rather than on
// Lucene's write-once files.
//
// # Responsibility
//
// simdisk owns one thing: a deterministic model of what a filesystem holds
// before and after a crash. [Disk] keeps every file in memory with a live image
// (what the process reads back) and a durable image (what survives a power
// loss), keeps for every directory the names that are durable, records the
// changes of names that are not, and injects faults from a seed. Adapters expose it through
// the filesystem seams of the storage packages: [PageFS] (store/pagefile data
// files), [WALFS] (the WAL writer and the paged store's WAL seam), [LogFS] (the
// read-only WAL log seam) and [CSRFS] (store/csrfile).
//
// It does not configure the storage engine, check store invariants, wrap
// another filesystem, or inject latency; those belong to other parts of the
// framework. It imports only the standard library and store packages.
//
// The model was copied from internal/sim's SimDisk at commit 76f7855d (rmp
// #2514, #2535, #2536, #2537, #2540, #2541, #2542, #2543, #2544, #2545, #2546),
// which the test framework replaces.
//
// # Guarantees
//
//   - Power loss. [Disk.CrashHost] (alias [Disk.Crash]) reverts every file to
//     its durable image, which only a [FileHandle.Sync] returning nil advances:
//     written-but-unsynced bytes are lost, an unsynced truncation is undone and
//     the longer prior content returns.
//   - Process kill. [Disk.CrashProcess] (SIGKILL) keeps every byte and every
//     name the process handed the kernel, synced or not; pending directory
//     entries stay pending, so a later CrashHost can still lose them.
//   - Directory entries. A created name, and a directory made by
//     [Disk.MkdirAll], is durable only after an fsync of its parent
//     ([Disk.DirSync], [Disk.ParentDirSync]). Until then a host crash keeps a
//     creation, a rename or a removal, or loses it, as the seed draws unless an
//     arm pins it. In one directory those that are kept are the first ones. A
//     rename is never split, except by a failed fsync ([OutcomeHalfRename]).
//   - Torn writes. [Disk.CrashHostTorn] persists chosen 512-byte sectors of
//     unsynced in-place overwrites (a torn page); [Disk.ArmTornAppendAt] leaves
//     only a prefix of a chosen growing write after the next host crash.
//   - Disk full. [Disk.SetCapacity] bounds the total bytes held: a growing
//     Write transfers what fits and returns ENOSPC with the short count, as
//     os.File does; in delayed-allocation mode the ENOSPC surfaces at Sync.
//   - Corruption. [Disk.CorruptRange] flips bytes of the durable image, so the
//     damage survives a host crash; with a non-zero fault rate a written sector
//     may be marked faulted and corrupted on every write into it.
//   - Failed fsync. A Sync fails with [ErrFault] by seed draw, on an armed
//     ordinal ([Disk.ArmSyncFaultAt]) or for an armed path
//     ([Disk.ArmSyncFaultForPath]). The pages it should have written are lost:
//     they can still be read, later Syncs return nil without writing them, and
//     only a new write makes them dirty again (fsyncgate). [Disk.EvictLost]
//     takes them out of the cache. [Disk.SetDirSyncFaultLoses] applies the same
//     rule to the names of a directory.
//   - Outcomes. What a power failure may leave beyond the loss of all that was
//     not synced is an [Outcome], drawn from the seed. [Disk.SetOutcome]
//     switches one, [Disk.OutcomeCount] says how often it happened. See below.
//   - Dead handles. A [FileHandle] or adapter opened before a crash of either
//     kind fails with [ErrCrashedDisk], which wraps fs.ErrClosed.
//
// The arm methods (ArmSyncFaultAt, ArmSyncGateAt, ArmRename*ForPath,
// ArmRemove*ForPath, ArmDirSyncFaultForPath, ArmDirSyncGateForPath, ...) pin
// a fault or an outcome on a chosen operation, draw nothing from the seed, and
// expose fire counts so a test can prove the arm was reached.
//
// # Outcomes and the file systems that have them
//
// Linux 6.12 is meant, and ALICE is Pillai et al., "All File Systems Are Not Created
// Equal" (OSDI 2014), §2.2 and Table 1. The storage format names what it assumes of the
// device in docs/storage-format-v1.md, §14.8, A1 to A4, and assumes nothing of the order in
// which names become durable. So every outcome is on by default but
// [OutcomeStaleBlocks], which breaks A3. Apple documents no order of names for APFS.
//
//   - [OutcomeNamesSurvive]: every file system. ext4 commits its journal every 5 seconds,
//     whether somebody calls fsync or not (Documentation/admin-guide/ext4.rst, commit=).
//   - [OutcomeDirsUnordered]: btrfs and ext2, which "freely reorder directory operations
//     (especially operations on different directories)" (ALICE, §2.2.2). ext4 without a
//     journal writes only the buffers of the inode at an fsync (fs/ext4/fsync.c,
//     ext4_fsync_nojournal). ext4 with its journal and XFS keep the order: one log for all.
//   - [OutcomeInnerNames]: ext2 and ext4 without a journal, for the same reason: the name
//     of the directory and the names in it are in the blocks of two inodes. An fsync of a
//     directory in btrfs also writes the new names in its new directories
//     (fs/btrfs/tree-log.c, log_new_dir_dentries).
//   - [OutcomeOldNameReturns], [OutcomeHalfRename]: ext2 and ext4 without a journal. A rename
//     changes the block of the new name and that of the old one, and a write that fails
//     leaves its block clean, so no later fsync writes it (fs/ext2/namei.c, ext2_rename;
//     fs/buffer.c, end_buffer_async_write). ext4 with its journal and XFS stop at a
//     failed write of the log.
//   - [OutcomeOlderSector], [OutcomePartialSync]: every file system that writes data in place, so
//     ext4 and XFS: the kernel writes dirty pages when it likes, and only an fsync that has
//     returned says that they are there (fsync(2)). A drive reorders what is in its cache
//     (macOS, fsync(2)). A2 and A4 allow both.
//   - [OutcomeStaleBlocks]: ext4 with data=writeback, which "can potentially leave stale data
//     exposed in recently written files in case of an unclean shutdown"
//     (Documentation/admin-guide/ext4.rst). Not ext4 as it is mounted by default.
//   - [OutcomeSegmentSize]: ext4 sets the size on the disk with each extent that it writes back, so
//     a file that grew by many blocks can have reached any of them. A4 allows it.
//   - [OutcomeSegmentNames]: ext2 and ext4 without a journal. The names of a large directory are in
//     many blocks, which are written in any order.
//
// # Memory
//
// Beside the live and the durable image of each file, the disk keeps: for [OutcomeOlderSector] a
// bit for each sector and at most three older contents of a sector, until the next fsync of the
// file; for [OutcomeStaleBlocks] at most 256 blocks; for the names one record for each change,
// until an fsync of its directory or a host crash. Only the last grows with the length of a run,
// and only where nobody syncs a directory: the record of a file made there also holds its content.
// The other outcomes keep nothing.
//
// # Determinism
//
// [NewDisk] takes a 64-bit seed. The fault stream (sector marks and Sync
// failures), the stream that draws which changes of names a crash keeps, and one for each
// [Outcome] are PCG generators derived from it, owned by the Disk and drawn under its
// mutex. The same seed and the same sequence of operations give the same
// faults and the same crash outcomes.
//
// # Fidelity limits
//
// The model is narrower than a real filesystem. Each limit either keeps an
// effect a real crash could remove (missing coverage) or is stricter than
// reality (never a false accusation of the engine):
//
//   - Root-level names (no parent directory, such as "wal") are durable on
//     creation; a parent fsync omitted for them is invisible. Place files under
//     a directory to have their names crash-checked.
//   - A rename without a failed fsync is atomic. In ext2 it is not (ALICE, Table 1).
//   - RemoveAll is one change of a name: a crash keeps all of it or nothing.
//   - A file that grew has its old size or its new one after a crash, never one between, and the
//     changes of names in one directory survive in their order. Log segments (*.wal) are the
//     exception: [OutcomeSegmentSize], [OutcomeSegmentNames].
//   - [Disk.CrashHost] keeps no unsynced data but that of an fsync in flight. The write-back
//     of the rest is [Disk.CrashHostSectors].
//   - Writes are never short or failed except by ENOSPC; arbitrary partial
//     writes and EIO on write come from the fault-injecting wrapper, not here.
//   - No latency, no reordering of data writes other than the torn-sector and
//     torn-append APIs, and no metadata beyond size and directory-ness (no
//     permissions, ModTime is zero, no symlinks or hard links).
//   - Read through a write-only handle and Truncate through a read-only handle
//     succeed, because their errno differs by platform.
//   - MkdirAll over an existing directory and Remove of an absent path succeed
//     and change nothing.
//   - Paths are slash-separated keys compared verbatim (only directory
//     arguments are cleaned); callers pass clean paths.
//
// # Concurrency contract
//
// [Disk] and every adapter are safe for concurrent use: each operation
// serialises on the disk's mutex, and a crash excludes in-flight adapter
// operations through a second lock taken first. With several goroutines the
// order of operations, and therefore which operation a seed-drawn fault or a
// sync ordinal hits, is decided by the scheduler; the outcome is reproducible
// only when the operations arrive in a reproducible order. A [FileHandle] has
// one position shared by Read, Write and Seek, like an *os.File; [PageFile]
// offers positional I/O safe for concurrent use. [SyncGate] is safe for
// concurrent use.
//
// # Usage
//
//	env := testfw.Begin(t)
//	d := simdisk.NewDisk(env.Rand().Uint64(), 0)
//	opts.FS, opts.WALFS = d.PageFS(), d.WALFS()
//	... write and commit through the store ...
//	d.CrashHost()
//	opts.FS, opts.WALFS = d.PageFS(), d.WALFS() // new incarnation
//	... reopen and check that every acknowledged commit survived ...
package simdisk
