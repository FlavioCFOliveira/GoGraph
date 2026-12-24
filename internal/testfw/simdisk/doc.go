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
// loss), records every directory-entry mutation that is not yet durable in one
// ordered undo log, and injects faults from a seed. Adapters expose it through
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
//     ([Disk.DirSync], [Disk.ParentDirSync]); a host crash before that fsync
//     always loses it. Pending renames and removes are kept in one ordered log;
//     a host crash keeps a prefix of it (its length drawn from the seed unless
//     an arm pins it) and rolls the rest back newest first, so the surviving
//     mutations are always a prefix of the issue order: a rename is never split
//     (one of its two names always survives), and no removal survives a
//     rolled-back rename issued before it.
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
//   - Dead handles. A [FileHandle] or adapter opened before a crash of either
//     kind fails with [ErrCrashedDisk], which wraps fs.ErrClosed.
//
// The arm methods (ArmSyncFaultAt, ArmSyncGateAt, ArmRename*ForPath,
// ArmRemove*ForPath, ArmDirSyncFaultForPath, ArmDirSyncGateForPath, ...) pin
// a fault or an outcome on a chosen operation, draw nothing from the seed, and
// expose fire counts so a test can prove the arm was reached.
//
// # Determinism
//
// [NewDisk] takes a 64-bit seed. The fault stream (sector marks and Sync
// failures) and the crash-outcome stream (the durable prefix of the undo log)
// are two PCG generators derived from it, owned by the Disk and drawn under its
// mutex. The same seed and the same sequence of operations give the same
// faults and the same crash outcomes; a Disk seeded with s draws exactly what
// internal/sim's SimDisk built from NewSeed(s) drew at commit 76f7855d.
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
//   - DirSync durabilises only the entries whose parent is exactly that
//     directory, whereas a real directory fsync commits the journal
//     filesystem-wide: fewer things become durable than in reality.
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
