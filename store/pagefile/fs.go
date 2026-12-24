package pagefile

import (
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"strconv"
)

// File is an open data file as the paged engine uses it: positional page
// reads and writes, durability, resizing and size inspection. *os.File
// satisfies it directly; the fault-injecting (internal/testfs) and simulated
// (internal/testfw/simdisk) filesystems provide adapters, so every data-file I/O can be
// faulted or crashed in tests.
//
// Contract of implementations:
//   - ReadAt and WriteAt follow io.ReaderAt and io.WriterAt; a short read
//     returns a non-nil error (io.EOF at end of file).
//   - Sync makes every completed WriteAt and Truncate durable. Its error is
//     returned unchanged: the caller treats it as a durability failure and
//     never retries it (fsync policy, docs/isolation-design.md).
//   - Stat reports the current size through fs.FileInfo.Size.
//
// Concurrency: ReadAt and WriteAt on disjoint ranges are safe for concurrent
// use by multiple goroutines, as pread(2)/pwrite(2) are; implementations that
// cannot offer that serialise internally. Close must not race any other call.
type File interface {
	io.ReaderAt
	io.WriterAt
	// Sync flushes the file's data and metadata to durable storage.
	Sync() error
	// Truncate resizes the file to size bytes; growth reads back as zeros.
	Truncate(size int64) error
	// Stat returns the file's metadata, including its size.
	Stat() (fs.FileInfo, error)
	// Close releases the file.
	Close() error
}

// FS is the path-based filesystem surface through which data files and their
// directories are created, opened, renamed, removed and made durable. The
// production implementation is [OSFS]; internal/testfs and internal/testfw/simdisk
// provide fault-injecting and simulated implementations.
//
// FS performs no implicit directory fsync: a caller that creates or renames an
// entry calls SyncDir on the parent directory itself, in the order its
// protocol requires (docs/storage-format-v1.md §3.2).
//
// Concurrency: implementations are safe for concurrent use by multiple
// goroutines; operations on the same path are not ordered by the FS.
type FS interface {
	// OpenFile opens, or creates per flag (os.O_CREATE, os.O_EXCL, ...), the
	// data file at path and applies mode. A symlinked final path component is
	// refused where the platform supports it. With os.O_EXCL an existing file
	// yields an error satisfying errors.Is(err, fs.ErrExist); a missing file
	// without os.O_CREATE yields fs.ErrNotExist.
	OpenFile(path string, flag int, mode IOMode) (File, error)
	// Remove deletes the file or empty directory at path.
	Remove(path string) error
	// Rename atomically moves oldPath onto newPath.
	Rename(oldPath, newPath string) error
	// SyncDir fsyncs the directory dir itself, making the entries created,
	// renamed or removed in it durable.
	SyncDir(dir string) error
	// MkdirAll creates dir and any missing parent with owner-only access.
	MkdirAll(dir string) error
}

// IOMode selects how a data file interacts with the operating system's page
// cache. It is applied when the file is opened; [DefaultIOMode] is the
// platform default.
//
// IOMode is a plain value and safe for concurrent use.
type IOMode uint8

// The I/O modes of docs/storage-format-v1.md §2.1 and §16.
const (
	// Buffered uses the operating system's page cache.
	Buffered IOMode = iota
	// NoCache keeps new pages out of the operating system's page cache:
	// fcntl(F_NOCACHE) on Darwin; buffered on every other platform.
	NoCache
	// DirectIO bypasses the operating system's page cache: O_DIRECT on
	// Linux, with alignment taken from statx(STATX_DIOALIGN) and a fall back
	// to buffered I/O (logged) when the file system does not report or
	// cannot honour it; fcntl(F_NOCACHE) on Darwin; buffered elsewhere.
	//
	// Under DirectIO every ReadAt and WriteAt must use a buffer aligned to
	// [PageSize] (a page-cache frame), a length that is a multiple of
	// [PageSize], and an offset that is a multiple of [PageSize]; or, for a
	// checkpoint stamp, [StampBlockBytes] in place of [PageSize]. OpenFile
	// verifies that the file system's alignment divides those units before
	// enabling O_DIRECT.
	DirectIO
)

// Valid reports whether m is one of the defined modes.
func (m IOMode) Valid() bool { return m <= DirectIO }

// String returns the name of m.
func (m IOMode) String() string {
	switch m {
	case Buffered:
		return "Buffered"
	case NoCache:
		return "NoCache"
	case DirectIO:
		return "DirectIO"
	}
	return "IOMode(" + strconv.Itoa(int(m)) + ")"
}

// OSFS is the production [FS] over the os package. Files are opened with
// O_NOFOLLOW where the platform has it and created with mode 0600;
// directories are created with mode 0700 (docs/storage-format-v1.md §3.1).
// The [IOMode] is applied at open by per-platform code.
//
// OSFS is immutable after [NewOSFS] and safe for concurrent use; the files it
// returns are *os.File values with the concurrency contract of [File].
type OSFS struct {
	logger *slog.Logger
}

var _ FS = (*OSFS)(nil)

// NewOSFS returns an [OSFS] that reports I/O-mode fall-backs to logger. A nil
// logger discards them.
func NewOSFS(logger *slog.Logger) *OSFS {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &OSFS{logger: logger}
}

// OpenFile opens path with flag at mode 0600 and applies mode. When mode
// cannot be applied as a hard requirement (Darwin F_NOCACHE), the file is
// closed and the error returned; a Linux DirectIO request the file system
// cannot honour falls back to buffered I/O with a logged warning.
func (o *OSFS) OpenFile(path string, flag int, mode IOMode) (File, error) {
	if !mode.Valid() {
		return nil, fmt.Errorf("pagefile: open %q: invalid I/O mode %d", path, uint8(mode))
	}
	// noFollow refuses a symlinked final component (ELOOP) instead of writing
	// through it into an arbitrary process-writable file (CWE-59).
	f, err := os.OpenFile(path, flag|noFollow, 0o600) //nolint:gosec // G304: data-file path is chosen by the store, by design
	if err != nil {
		return nil, err
	}
	if err := applyIOMode(f, mode, o.logger); err != nil {
		if cerr := f.Close(); cerr != nil {
			return nil, fmt.Errorf("pagefile: open %q: %w (close: %w)", path, err, cerr)
		}
		return nil, fmt.Errorf("pagefile: open %q: %w", path, err)
	}
	return f, nil
}

// Remove deletes the file or empty directory at path.
func (o *OSFS) Remove(path string) error { return os.Remove(path) }

// Rename atomically moves oldPath onto newPath.
func (o *OSFS) Rename(oldPath, newPath string) error { return os.Rename(oldPath, newPath) }

// SyncDir fsyncs the directory dir; a no-op on platforms without a directory
// fsync primitive (see syncDir).
func (o *OSFS) SyncDir(dir string) error { return syncDir(dir) }

// MkdirAll creates dir and any missing parent with mode 0700.
func (o *OSFS) MkdirAll(dir string) error { return os.MkdirAll(dir, 0o700) }
