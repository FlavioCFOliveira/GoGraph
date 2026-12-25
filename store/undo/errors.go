package undo

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// ErrCorrupt is the corruption class of an undo pointer, page or record that
// fails a structural check, or of an undo record whose owner or target does not
// match the chain link a reader followed (docs/storage-format-v1.md §7.2, §17).
// It is fail-stop: the store is never repaired in place. Every error of this
// class also satisfies errors.Is(err, pagefile.ErrCorrupt): ErrCorrupt itself
// wraps it, so the storage-neutral corruption mapping (store.ErrCorruption)
// matches the bare sentinel too.
var ErrCorrupt = fmt.Errorf("undo: corrupt undo data: %w", pagefile.ErrCorrupt)

// CorruptError describes a failed undo check. It satisfies
// errors.Is(err, ErrCorrupt) and errors.Is(err, pagefile.ErrCorrupt).
//
// A CorruptError is immutable once returned and safe for concurrent use.
type CorruptError struct {
	// Reason states the failed check; it is a constant description.
	Reason string
	// Ptr is the undo pointer involved; 0 when the check concerns a page.
	Ptr Ptr
	// Page is the undo.bin page involved.
	Page uint64
}

// Error implements error.
func (e *CorruptError) Error() string {
	s := "undo: corrupt undo data: undo.bin page " + strconv.FormatUint(e.Page, 10)
	if e.Ptr != 0 {
		s += " offset " + strconv.FormatUint(uint64(e.Ptr.Offset()), 10)
	}
	return s + ": " + e.Reason
}

// Is reports whether target is [ErrCorrupt] or pagefile.ErrCorrupt.
func (e *CorruptError) Is(target error) bool {
	return target == ErrCorrupt || target == pagefile.ErrCorrupt
}

// corruptPtr returns a *CorruptError for pointer p.
func corruptPtr(p Ptr, reason string) error {
	return &CorruptError{Ptr: p, Page: p.Page(), Reason: reason}
}

// corruptPage returns a *CorruptError for page.
func corruptPage(page uint64, reason string) error {
	return &CorruptError{Page: page, Reason: reason}
}

// Errors returned by the undo store.
var (
	// ErrInvalidConfig reports a [Config] the store cannot run with.
	ErrInvalidConfig = errors.New("undo: invalid configuration")
	// ErrInvalidRecord reports an encoder argument that would produce a
	// record the format forbids (kind, sizes, flags, ids); nothing is
	// written.
	ErrInvalidRecord = errors.New("undo: invalid undo record")
	// ErrInvalidTxID reports a txid that is not a transaction id or names a
	// stream the store does not serve.
	ErrInvalidTxID = errors.New("undo: invalid transaction id")
	// ErrStreamHeld reports a [Store.Begin] on a stream another transaction
	// still holds in the undo store: the previous owner did not call
	// [Tx.Release] before giving up its commit-status stream.
	ErrStreamHeld = errors.New("undo: undo stream already held")
	// ErrNotReserved reports a record larger than the space reserved by the
	// preceding [Tx.Reserve]; the undo store never allocates under a data
	// latch (3390 C8).
	ErrNotReserved = errors.New("undo: undo record exceeds the reserved space")
	// ErrTxUndoLimit reports a transaction whose undo would exceed
	// [Config.MaxTxUndoBytes] (undo design §7). In a write of lpg.WriteView,
	// a refusal before any change leaves the transaction able to commit. A
	// write that stopped half-way dooms it: the commit fails with
	// paged.ErrWriteFailed and stores nothing. No undo limit stops a
	// rollback.
	ErrTxUndoLimit = errors.New("undo: transaction undo size limit exceeded")
	// ErrTxState reports a [Tx] method called out of order: a Prepare while
	// another record is prepared, LogWrite without a prepared record, a
	// commit while a record is prepared, or any call after Release or commit.
	ErrTxState = errors.New("undo: transaction handle used out of order")
	// ErrUndoSpace reports that live undo space reached
	// [Config.UndoSpaceLimit] (undo design §7, step 3 of the ladder): a new
	// writer waited a bounded time for purge and revocation to free space,
	// or an in-flight writer needed a new undo page. In a write of
	// lpg.WriteView, a refusal before any change leaves the transaction able
	// to commit. A write that stopped half-way dooms it: the commit fails with
	// paged.ErrWriteFailed and stores nothing. No undo limit stops a
	// rollback. A retry may succeed once purge catches up.
	ErrUndoSpace = errors.New("undo: undo space limit reached")
	// ErrFailed is the fail-stop state of the store: an undo page change was
	// applied in memory but its WAL record could not be appended, or undo
	// data failed a structural check. Every later call returns an error
	// wrapping ErrFailed and the original cause. ErrFailed wraps
	// pagefile.ErrStoreUnavailable, so every undo fail-stop error satisfies
	// errors.Is(err, pagefile.ErrStoreUnavailable).
	ErrFailed = fmt.Errorf("undo: undo store failed; store stopped: %w", pagefile.ErrStoreUnavailable)
)
