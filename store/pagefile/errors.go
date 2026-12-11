package pagefile

import (
	"errors"
	"fmt"
	"strconv"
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
