package pagefile

import (
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"syscall"
)

// ErrCorrupt is the corruption class of docs/storage-format-v1.md §17: a CRC
// mismatch, a structural check failure or a decoder bound failure. A caller
// that receives an error satisfying errors.Is(err, ErrCorrupt) for a page read
// from disk fails the store (fail-stop); it never retries or repairs the page
// outside redo.
var ErrCorrupt = errors.New("pagefile: page corrupt")

// ErrOutOfBounds is returned by the field accessors when an offset or length
// falls outside the buffer. It wraps [ErrCorrupt]: inside a decoder an
// out-of-range offset can only come from corrupt page content (§1.4 rule 7).
var ErrOutOfBounds = fmt.Errorf("%w: offset or length out of bounds", ErrCorrupt)

// CorruptError describes a page that failed checksum verification or
// structural validation. It satisfies errors.Is(err, ErrCorrupt).
//
// A CorruptError is immutable once returned and safe for concurrent use.
type CorruptError struct {
	// Reason states the failed check; it is a constant description.
	Reason string
	// Page is the page number within the file.
	Page uint64
	// File is the data file the page belongs to.
	File FileKind
}

// Error implements error.
func (e *CorruptError) Error() string {
	return "pagefile: page corrupt: " + e.File.String() + " page " + strconv.FormatUint(e.Page, 10) + ": " + e.Reason
}

// Is reports whether target is [ErrCorrupt].
func (e *CorruptError) Is(target error) bool { return target == ErrCorrupt }

// corrupt returns a *CorruptError for page pageNo of file k.
func corrupt(k FileKind, pageNo uint64, reason string) error {
	return &CorruptError{File: k, Page: pageNo, Reason: reason}
}

// ErrFormat is the format-mismatch class of docs/storage-format-v1.md §17: a
// data file whose format version, page size, store id or decoding parameter
// differs from the compiled constants, from the other data files, or from the
// caller's expectation. A store that receives it does not open.
var ErrFormat = errors.New("pagefile: data-file format mismatch")

// FormatError describes a data file refused at open by a format check. It
// satisfies errors.Is(err, ErrFormat).
//
// A FormatError is immutable once returned and safe for concurrent use.
type FormatError struct {
	// Reason states the failed check; it is a constant description.
	Reason string
	// File is the data file that failed the check.
	File FileKind
	// development marks a file of a development build before format 2.0.
	development bool
}

// Error implements error.
func (e *FormatError) Error() string {
	return "pagefile: data-file format mismatch: " + e.File.String() + ": " + e.Reason
}

// Is reports whether target is [ErrFormat], or [ErrDevelopmentStore] for a file of a
// development build.
func (e *FormatError) Is(target error) bool {
	return target == ErrFormat || e.development && target == ErrDevelopmentStore
}

// ErrDevelopmentStore is the class of a data file that a development build wrote before
// format 2.0. No released version wrote one, and nothing converts it.
var ErrDevelopmentStore = errors.New("pagefile: data file of a development build before format 2.0")

// formatMismatch returns a *FormatError for file k.
func formatMismatch(k FileKind, reason string) error {
	return &FormatError{File: k, Reason: reason}
}

// ErrDiskFull is the disk-full class of docs/storage-format-v1.md §17: a
// data-file extension or page write failed because the device has no space
// left (ENOSPC), or a file reached the largest addressable page. It is
// transient for the store: nothing acknowledged was lost, and the operation may
// be retried once space is available.
var ErrDiskFull = errors.New("pagefile: no space left for data file")

// WrapDiskFull returns err wrapped with [ErrDiskFull] when it reports ENOSPC,
// and err unchanged otherwise (nil stays nil).
func WrapDiskFull(err error) error {
	if err == nil || errors.Is(err, ErrDiskFull) || !errors.Is(err, syscall.ENOSPC) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrDiskFull, err)
}

// ErrIOFailure is the I/O-failure class of the data files: a page read, a page
// write, an fsync, a size query or an extension of a data file failed for a
// reason other than a full device (that is [ErrDiskFull]). The error wrapping
// it also wraps the operating-system cause. A failed write or fsync also
// fail-stops the store, so the error a caller receives then satisfies
// [ErrStoreUnavailable] as well.
var ErrIOFailure = errors.New("pagefile: data-file I/O failed")

// wrapIO returns err classified for a data-file operation: wrapped with
// [ErrDiskFull] when it reports ENOSPC, with [ErrIOFailure] otherwise; nil
// stays nil and an already classified error is returned unchanged.
func wrapIO(err error) error {
	if err == nil || errors.Is(err, ErrDiskFull) || errors.Is(err, ErrIOFailure) {
		return err
	}
	if errors.Is(err, syscall.ENOSPC) {
		return fmt.Errorf("%w: %w", ErrDiskFull, err)
	}
	return fmt.Errorf("%w: %w", ErrIOFailure, err)
}

// ErrStoreUnavailable is the fail-stop class of docs/storage-format-v1.md §17:
// the store stopped after a failure it cannot recover from in place (a page
// that failed verification, a failed data-file write or fsync, a WAL append or
// force failure, corrupt undo data). Every later operation on the store
// returns an error satisfying it until the store is closed and reopened, which
// runs recovery. The layers that fail-stop wrap it in their own fail-stop
// sentinel (pagecache.ErrFailed, undo.ErrFailed), together with the cause.
var ErrStoreUnavailable = errors.New("pagefile: store unavailable after a fail-stop")

// ErrStoreClosed reports the use of a store after its Close began. The error with
// which a part of the store refuses work after Close wraps it, so an error of a
// cursor or of any other part matches it. It is lpg.ErrClosed.
var ErrStoreClosed = errors.New("paged: store closed")

// ErrStoreExists is returned by [Create] when the store directory already
// holds committed data files (a pages directory).
var ErrStoreExists = fmt.Errorf("pagefile: data files already exist: %w", fs.ErrExist)

// ErrNotAllocatable reports a page that the allocator cannot hand out or free:
// a position reserved by §5.3, a page of a file kind without a space map, or a
// page outside the file's extent.
var ErrNotAllocatable = errors.New("pagefile: page not allocatable")
