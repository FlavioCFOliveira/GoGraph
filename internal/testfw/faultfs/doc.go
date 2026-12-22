// Package faultfs is the fault-injecting, handle-tracking and
// platform-emulating filesystem layer of GoGraph's test framework: the
// counterpart of Apache Lucene's MockDirectoryWrapper and of its mock file
// systems (lucene/test-framework, tests/store and tests/mockfile), adapted to
// the two filesystem seams through which the paged engine performs all its
// file I/O: pagefile.FS (data files) and the WAL filesystem (the method set of
// paged.WALFS, declared here as [WALBackend]).
//
// # Responsibility
//
// faultfs wraps another filesystem; it never stores data. A [Controller] owns
// the fault configuration, the private random generator, the open-handle
// registry, the disk-usage accounting and the operation counts; [PageFS] and
// [WALFS] bind it to one backend each. Wrappers built from one Controller
// share all of that, so a quota covers data files and WAL alike and the
// ordered operation log interleaves both seams. Backends are
// internal/testfw/simdisk (crash simulation) or the operating system
// (pagefile.NewOSFS and [OSWALFS], on the RAM drive).
//
// It does not simulate crashes (simdisk does), check store invariants, or
// choose a configuration from the seed (the engine-configuration layer does).
//
// # Lucene mapping
//
//   - Random IOException rates (setRandomIOExceptionRate,
//     setRandomIOExceptionRateOnOpen) → [Rates], one probability per operation
//     class; errors wrap syscall.EIO, or syscall.ENOENT for
//     [Rates.OpenNotExist].
//   - Disk full with partial writes (setMaxSizeInBytes, checkDiskFull) →
//     [Config.DiskQuota]: the crossing write transfers the bytes that fit,
//     then fails with syscall.ENOSPC; [Controller.PeakBytes] is
//     getMaxUsedSizeInBytes.
//   - failOn(Failure) → [Controller.FailOn] and deterministic [Rule]s. Lucene's
//     Failure inspects the call stack; Go has no cheap equivalent, so [Op]
//     carries the last named test point ([Config.Step]) instead.
//   - Open-handle tracking with the opening stack, refusal of use after close
//     (addFileHandle, LeakFS) → [Controller.OpenHandles],
//     [Controller.CheckClosed].
//   - CorruptingIndexOutput → [WALFS.FlipAfterClose], [PageFS.FlipAfterClose];
//     [Controller.FlipOnRead] flips a bit of the buffer one read returns.
//   - ShuffleFS, ExtrasFS, HandleLimitFS, WindowsFS, VirusCheckingFS,
//     DisableFsyncFS → [Config.ShuffleReadDir], [Config.Extras],
//     [Config.HandleLimit], [Config.WindowsSemantics], [Config.VirusChecking],
//     [Config.DisableFsync].
//
// Additions with no Lucene counterpart: [Controller.LieOnSync] (a Sync that
// reports success without forwarding, to prove durability detectors fire),
// [Config.CheckPageZero] (page 0 of a data file is immutable once synced,
// docs/storage-format-v1.md §5.1), [Controller.Kill] (a kill -9 on any backend:
// nothing reaches it once Kill has returned), and per-kind counts with a
// bounded ordered log ([Config.LogSize]) for ordering assertions such as
// WAL-before-page.
//
// # Determinism
//
// Every random decision draws from the generator in [Config.Rand], which the
// Controller owns and draws only under its mutex, as MockDirectoryWrapper does
// with its private Random: the sequence of decisions is a pure function of
// that generator and of the order in which operations reach the Controller.
// Each operation receives a sequence number ([Op.Seq]) in that order. A draw
// happens only for an operation class whose rate is non-zero, for a flip, and
// for a shuffled directory listing. A zero [Config] (with Rand set) injects
// nothing and is transparent: every call is forwarded unchanged.
//
// # Concurrency contract
//
// [Controller], [PageFS], [WALFS], [OSWALFS] and every file they open are safe
// for concurrent use: bookkeeping serialises on the Controller's mutex, and
// the forwarded operation runs outside it, so a blocked or delayed operation
// never holds the lock. [Controller.Kill] waits for the operations running on
// the backend, but not for one that a rule or a FailOn function delays, which
// it refuses. Functions passed to [Controller.FailOn], [Config.Step] and
// [Rule.Path] run while operations are in flight; FailOn functions run outside
// the mutex and may call the Controller, Step and Path run under it and must
// not.
package faultfs
