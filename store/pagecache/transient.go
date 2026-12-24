package pagecache

import (
	"errors"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Transient reports whether err is a failure that may pass and left the store usable: a
// data-file read that failed, a full device, or no free page frame or memory. A
// background service repeats its step after such an error. A failed write or fsync is
// not one of them: it has stopped the store ([pagefile.ErrStoreUnavailable]).
func Transient(err error) bool {
	if errors.Is(err, pagefile.ErrStoreUnavailable) || errors.Is(err, pagefile.ErrCorrupt) {
		return false
	}
	return errors.Is(err, pagefile.ErrIOFailure) || errors.Is(err, pagefile.ErrDiskFull) ||
		errors.Is(err, ErrCacheExhausted) || errors.Is(err, memtrack.ErrPoolExhausted)
}

// Saturated reports whether err is a [Transient] error that says only that something is
// used up: the space of the device, page frames or memory. It passes once there is room,
// however long that takes, so a service that must finish its work does not count it as a
// failed attempt.
func Saturated(err error) bool {
	return Transient(err) && (errors.Is(err, pagefile.ErrDiskFull) ||
		errors.Is(err, ErrCacheExhausted) || errors.Is(err, memtrack.ErrPoolExhausted))
}

// The bounds of the wait of a background service between two attempts of a step that
// fails with a [Transient] error.
const (
	RetryMinBackoff = 10 * time.Millisecond
	RetryMaxBackoff = time.Second
)
