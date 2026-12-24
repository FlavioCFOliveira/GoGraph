// Package ioerr is the I/O-error and disk-full battery of GoGraph's test
// framework: randomised loops that inject filesystem failures into a working
// paged store and require every failure to surface as a documented error
// class, never as a partial effect, a corrupt store or an unclosable one,
// modelled on the Apache Lucene test framework (TestIndexWriterExceptions2,
// TestIndexWriterOnDiskFull, CheckIndex after each).
//
// # Responsibility and boundaries
//
//   - The error loop (TestErrorLoop): a storetest store runs a randgen
//     workload mirrored into the reference model while random I/O errors
//     (syscall.EIO) are injected at per-operation-class rates drawn in
//     [0.001, 0.05]. Every error a step returns is classified with
//     errors.Is (the table in ioerr_test.go): a transaction-level error must
//     leave the store usable — with faults disarmed the next transaction
//     succeeds and the store equals the acknowledged model version; a
//     fail-stop must make every later write fail with
//     store.ErrStoreUnavailable until the store is closed and reopened, after
//     which it equals the acknowledged model version or that version plus the
//     one change in flight. An error matching no class fails the test.
//   - The disk-full loop (TestDiskFullLoop): the same workload under a disk
//     quota of the current usage plus 100–300 KiB, grown each cycle, with the
//     same classification and recovery checks.
//   - The WAL fsync failure (TestWALSyncFailure): an injected failure of a
//     WAL segment fsync leaves the commit unacknowledged and fail-stops the
//     store.
//
// Every store is checked by the storetest epilogue: a drawn crash, recovery
// and storecheck at level 3. It holds test files only (and this
// documentation): no exported API.
//
// # Lucene mapping
//
//   - MockDirectoryWrapper.setRandomIOExceptionRate and
//     TestIndexWriterExceptions2 (aborting and non-aborting exceptions, then
//     CheckIndex) → the error loop, with the two classes transaction-level
//     (non-aborting) and fail-stop (aborting).
//   - TestIndexWriterOnDiskFull (free space started at nextInt(100, 300)
//     bytes and grown until the operation succeeds) → the disk-full loop,
//     with the quota scaled from bytes to KiB (a page is 8 KiB).
//
// Deviations, each for a GoGraph reason: the random errors are drawn by a
// faultfs FailOn function armed only after the store is open, instead of
// faultfs.Config rates, because rates active during the open would make the
// open itself fail and storetest.Open fail the test; the store is compared
// with a reference model after every recovery (ACID Atomicity: each
// transaction is old or new, never partial).
//
// # Concurrency contract
//
// The rows of each loop run in parallel, at most eight at once (the host cap
// of CLAUDE.md); a row belongs to its test goroutine. The package holds no
// mutable package-level state.
package ioerr
