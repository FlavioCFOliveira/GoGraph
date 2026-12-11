package pagecache

import (
	"context"
	"fmt"
	"math"
	"runtime"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// frameMetaBytes is the RAM metadata of one frame: state word, binding word and
// recLSN, 8 bytes each (docs/storage-format-v1.md §16).
const frameMetaBytes = 24

// spinAttempts bounds the CAS attempts a latch acquirer makes before it parks
// (3390 C4: bounded spin, then park). After the first attempt each retry yields
// the processor, so a descheduled holder can run.
const spinAttempts = 4

// FrameTable holds the metadata of every frame of an arena and implements the
// latch protocol on it (sprint 382 task 3396; 3390 C1-C4):
//
//   - optimistic: [FrameTable.OptimisticBegin] then [FrameTable.Validate]; the
//     read path writes no metadata;
//   - shared (S): [FrameTable.SharedAcquire] / [FrameTable.SharedRelease];
//   - exclusive (X): [FrameTable.ExclusiveTryAcquire],
//     [FrameTable.ExclusiveAcquire] / [FrameTable.ExclusiveRelease]; every
//     release bumps the version and so invalidates optimistic readers;
//   - pins: [FrameTable.Pin] / [FrameTable.Unpin], which only hold a frame
//     against eviction.
//
// Blocking acquisitions spin a bounded number of times, then park on a sharded
// wait table, honouring their context; nothing is held while parked. A waiting
// writer sets X_PENDING, which makes new shared acquirers wait (writer
// preference); optimistic readers are unaffected. Parked goroutines of a frame
// are woken in FIFO order.
//
// The dirty page table (frame → recLSN) is part of the same metadata; see
// [FrameTable.MarkDirty].
//
// FrameTable is safe for concurrent use by any number of goroutines. Every
// method addresses a frame by index; an index at or above NumFrames is a
// programmer error and panics with an index-out-of-range error.
type FrameTable struct {
	state   []atomic.Uint64 // §16 state word per frame
	binding []atomic.Uint64 // §16 binding word per frame; written under X only
	recLSN  []atomic.Uint64 // §16 recLSN per frame; valid iff DIRTY

	waits waitTable

	acct  *memtrack.Account
	bytes int64 // reserved through acct
}

// NewFrameTable returns the metadata for numFrames frames, every frame FREE,
// clean and unbound. Its RAM (24 bytes per frame plus the fixed wait table) is
// reserved through acct before it is allocated; a refusal returns the budget's
// error (wrapping memtrack.ErrPoolExhausted) and allocates nothing. A nil acct
// leaves the metadata unaccounted.
func NewFrameTable(numFrames uint32, acct *memtrack.Account) (*FrameTable, error) {
	if numFrames == 0 || numFrames == math.MaxUint32 {
		return nil, fmt.Errorf("%w: frame count %d", ErrInvalidConfig, numFrames)
	}
	need := int64(numFrames)*frameMetaBytes + waitTableBytes
	if acct != nil {
		if err := acct.Reserve(need); err != nil {
			return nil, fmt.Errorf("pagecache: frame metadata for %d frames: %w", numFrames, err)
		}
	}
	t := &FrameTable{
		state:   make([]atomic.Uint64, numFrames),
		binding: make([]atomic.Uint64, numFrames),
		recLSN:  make([]atomic.Uint64, numFrames),
		acct:    acct,
		bytes:   need,
	}
	free := uint64(FrameFree) << frameStateShift
	for i := range t.state {
		t.state[i].Store(free)
		t.binding[i].Store(uint64(Unbound))
	}
	t.waits.init()
	return t, nil
}

// NumFrames returns the number of frames the table describes.
func (t *FrameTable) NumFrames() uint32 {
	return uint32(len(t.state)) //nolint:gosec // G115: len(state) is the numFrames argument of NewFrameTable.
}

// Close returns the table's reservation to its budget account. It is called
// once, by the store's Close, after every user of the table has stopped.
func (t *FrameTable) Close() {
	if t.acct != nil && t.bytes > 0 {
		t.acct.Release(t.bytes)
		t.bytes = 0
	}
}

// State returns a snapshot of frame f's state word.
func (t *FrameTable) State(f uint32) State { return State(t.state[f].Load()) }

// Binding returns the page frame f holds, or [Unbound].
func (t *FrameTable) Binding(f uint32) Binding { return Binding(t.binding[f].Load()) }

// --- optimistic mode -------------------------------------------------------

// OptimisticBegin starts an optimistic section on frame f for page b. It returns
// the version to validate and true when the frame is BOUND to b and not
// exclusively latched; false means retry through the page table (the frame is
// latched, being filled or evicted, free, or bound to another page — 3390 C3).
// It writes nothing.
//
// The section then copies the words it needs with [Arena.CopyWords] and calls
// [FrameTable.Validate] before decoding the copy (§1.3).
func (t *FrameTable) OptimisticBegin(f uint32, b Binding) (Version, bool) {
	s := t.state[f].Load()
	if s&bitX != 0 || s&frameStateMask != uint64(FrameBound)<<frameStateShift {
		return 0, false
	}
	// The binding is written only under X, and every X release bumps the
	// version, so a rebinding after this load fails Validate.
	if t.binding[f].Load() != uint64(b) {
		return 0, false
	}
	return Version(s & validateMask), true
}

// Validate reports whether frame f is unchanged since the OptimisticBegin that
// returned v: same version, no exclusive latch. Shared count, pins, usage and
// waiter bits are ignored. It writes nothing.
func (t *FrameTable) Validate(f uint32, v Version) bool {
	return t.state[f].Load()&validateMask == uint64(v)
}

// WaitUnlocked parks until frame f is not exclusively latched, honouring ctx.
// It is the fallback of an optimistic reader that failed its bounded retries
// (3390 C4): the reader then retries optimistically, and takes the shared latch
// only after a bounded number of such park cycles.
func (t *FrameTable) WaitUnlocked(ctx context.Context, f uint32) error {
	for spins := 0; ; spins++ {
		if t.state[f].Load()&bitX == 0 {
			return nil
		}
		if spins < spinAttempts {
			if spins > 0 {
				runtime.Gosched()
			}
			continue
		}
		if err := t.park(ctx, f, waitUnlocked); err != nil {
			return err
		}
		spins = 0
	}
}

// --- shared mode -----------------------------------------------------------

// sharedBlocked reports whether a new shared acquisition must wait on s.
func sharedBlocked(s uint64) bool {
	return s&(bitX|bitXPending) != 0 || s&sharedMask == sharedMask
}

// SharedTryAcquire takes the shared latch of frame f without waiting. It fails
// when the frame is exclusively latched, a writer waits, or the shared count is
// saturated. Background paths use try-acquisition only (§15.1).
func (t *FrameTable) SharedTryAcquire(f uint32) bool {
	w := &t.state[f]
	for {
		s := w.Load()
		if sharedBlocked(s) {
			return false
		}
		if w.CompareAndSwap(s, s+sharedOne) {
			return true
		}
	}
}

// SharedAcquire takes the shared latch of frame f, waiting while it is
// exclusively latched, a writer waits, or the shared count is saturated. It
// returns ctx's error if ctx ends first; nothing is held then.
//
// The shared latch is not the routine read path (optimistic reads are); it
// serves write-back copies, hint writes and readers past their park cycles.
// A holder must check [FrameTable.Binding] after acquiring: the frame may have
// been rebound before the acquisition.
func (t *FrameTable) SharedAcquire(ctx context.Context, f uint32) error {
	w := &t.state[f]
	for spins := 0; ; spins++ {
		s := w.Load()
		if !sharedBlocked(s) {
			if w.CompareAndSwap(s, s+sharedOne) {
				return nil
			}
			continue
		}
		if spins < spinAttempts {
			if spins > 0 {
				runtime.Gosched()
			}
			continue
		}
		if err := t.park(ctx, f, waitShared); err != nil {
			return err
		}
		spins = 0
	}
}

// SharedRelease releases one shared latch of frame f. It wakes the frame's
// parked goroutines when the last shared holder leaves or when the count leaves
// saturation.
func (t *FrameTable) SharedRelease(f uint32) {
	w := &t.state[f]
	for {
		s := w.Load()
		if s&sharedMask == 0 {
			// Releasing an unheld shared latch is a caller defect; subtracting
			// would borrow from the X bit, so the word is left untouched.
			return
		}
		ns := s - sharedOne
		wake := false
		if s&bitWaiters != 0 && (ns&sharedMask == 0 || s&sharedMask == sharedMask) {
			ns &^= bitWaiters
			wake = true
		}
		if w.CompareAndSwap(s, ns) {
			if wake {
				t.waits.wakeAll(f)
			}
			return
		}
	}
}

// --- exclusive mode --------------------------------------------------------

// exclusiveBlocked reports whether an exclusive acquisition must wait on s.
func exclusiveBlocked(s uint64) bool { return s&(bitX|sharedMask) != 0 }

// ExclusiveTryAcquire takes the exclusive latch of frame f without waiting. It
// fails when the frame is latched in any mode. On success X_PENDING is cleared.
func (t *FrameTable) ExclusiveTryAcquire(f uint32) bool {
	w := &t.state[f]
	for {
		s := w.Load()
		if exclusiveBlocked(s) {
			return false
		}
		if w.CompareAndSwap(s, (s|bitX)&^bitXPending) {
			return true
		}
	}
}

// ExclusiveAcquire takes the exclusive latch of frame f, waiting while it is
// latched in any mode; while it waits, new shared acquirers wait too
// (X_PENDING). It returns ctx's error if ctx ends first; nothing is held then.
//
// A holder must check [FrameTable.Binding] after acquiring, as for the shared
// latch. Per §15.1 and 3390 C8, nothing that can wait (I/O, a WAL force, a free
// frame) is awaited while X is held, except along the fixed latch order.
func (t *FrameTable) ExclusiveAcquire(ctx context.Context, f uint32) error {
	w := &t.state[f]
	for spins := 0; ; spins++ {
		s := w.Load()
		if !exclusiveBlocked(s) {
			if w.CompareAndSwap(s, (s|bitX)&^bitXPending) {
				return nil
			}
			continue
		}
		if spins < spinAttempts {
			if spins > 0 {
				runtime.Gosched()
			}
			continue
		}
		if err := t.park(ctx, f, waitExclusive); err != nil {
			return err
		}
		spins = 0
	}
}

// ExclusiveRelease releases the exclusive latch of frame f and bumps its
// version (modulo 2^40), invalidating every optimistic section that began
// before; it wakes the frame's parked goroutines.
func (t *FrameTable) ExclusiveRelease(f uint32) {
	w := &t.state[f]
	for {
		s := w.Load()
		ns := (s &^ (bitX | bitWaiters | versionMask)) | ((s + 1) & versionMask)
		if w.CompareAndSwap(s, ns) {
			if s&bitWaiters != 0 {
				t.waits.wakeAll(f)
			}
			return
		}
	}
}

// SetFrameState sets the life-cycle state of frame f. The caller holds the
// exclusive latch (fill, eviction and page I/O transitions).
func (t *FrameTable) SetFrameState(f uint32, st FrameState) {
	w := &t.state[f]
	for {
		s := w.Load()
		ns := s&^frameStateMask | uint64(st&3)<<frameStateShift
		if w.CompareAndSwap(s, ns) {
			return
		}
	}
}

// Bind records that frame f holds page b ([Unbound] to detach it). The caller
// holds the exclusive latch, so the version bump of its release invalidates
// every optimistic section that saw the previous binding (3390 C3).
func (t *FrameTable) Bind(f uint32, b Binding) { t.binding[f].Store(uint64(b)) }

// --- pins ------------------------------------------------------------------

// Pin adds one pin to frame f, holding it against eviction. It does not latch
// the frame. It returns false, adding nothing, when the frame already holds
// [MaxPins] pins. The routine read path takes no pins (3390 C1).
func (t *FrameTable) Pin(f uint32) bool {
	w := &t.state[f]
	for {
		s := w.Load()
		if s&pinMask == pinMask {
			return false
		}
		if w.CompareAndSwap(s, s+pinOne) {
			return true
		}
	}
}

// Unpin removes one pin from frame f. Unpinning a frame with no pins is a
// caller defect and leaves the count at zero.
func (t *FrameTable) Unpin(f uint32) {
	w := &t.state[f]
	for {
		s := w.Load()
		if s&pinMask == 0 {
			return
		}
		if w.CompareAndSwap(s, s-pinOne) {
			return
		}
	}
}
