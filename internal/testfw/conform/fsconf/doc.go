// Package fsconf holds the conformance suites of GoGraph's two filesystem
// seams, the Go form of the Apache Lucene test framework's
// BaseDirectoryTestCase: an implementation proves it honours the seam's
// contract by calling the suite from its own package's conform_test.go.
// Every fault-injection and crash test trusts these contracts; an
// implementation that diverges from them makes those tests lie.
//
// # Responsibility and boundaries
//
// fsconf owns two suites:
//
//   - RunPageFS checks pagefile.FS and the pagefile.File values it opens
//     (store/pagefile/fs.go), and pagefile.DirFS when Caps.DirFS declares it
//     (store/pagefile/dirfs.go): O_EXCL on an existing file yields
//     fs.ErrExist, a missing file without O_CREATE fs.ErrNotExist; ReadAt and
//     WriteAt at random offsets biased around pagefile.PageSize, a gap past
//     the end reading back as zeros, a short read returning io.EOF; Truncate
//     growing with zeros and shrinking, Stat's size; Rename atomically
//     replacing its target; Rename and Remove of a missing path yielding
//     fs.ErrNotExist; Remove of a file and of an empty directory; SyncDir on
//     existing directories; MkdirAll idempotent; eight goroutines writing and
//     reading disjoint ranges of one file concurrently (the seam is
//     documented safe for concurrent use); every positional call failing
//     after Close; and, per Caps, a symlinked final component refused and
//     the 0600/0700 permission bits.
//   - RunWALFS checks the WAL seam (faultfs.WALBackend, the method set of
//     paged.WALFS and of wal.OpenFSWithOptions's filesystem) and the
//     wal.WALFile values it opens: the same open, rename, remove and
//     directory contracts, ParentDirSync, ReadDir listing names and refusing a
//     missing directory with fs.ErrNotExist, a Write/Seek/Read/Truncate/Sync
//     round trip, use after Close failing, and eight goroutines each driving
//     their own file through one filesystem value.
//
// The suites import only the seams' packages (store/pagefile,
// internal/testfw/faultfs, store/wal) and internal/testfw, so any
// implementation's external test package can call them without an import
// cycle. They do not construct implementations: the caller's factory does,
// returning the filesystem and the root directory the suite works in (an
// operating-system directory when Caps.Symlinks or Caps.PermissionBits is
// declared, since those checks inspect the real file).
//
// Every failure names the contract, the operation, its arguments and the
// observed and expected values; the testfw REPRODUCE line replays the same
// offsets and lengths.
//
// # Concurrency contract
//
// The Run functions must be called on the test goroutine and run their
// contract tests serially, as subtests; the factory is called on the
// subtest's goroutine. Only the concurrency subtests use the filesystem from
// several goroutines, each with its own generator from testfw.Env.Fork.
package fsconf
