package pagecache

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// frameMetaBytes is the RAM metadata of one frame: state word, binding word and
// recLSN, 8 bytes each (docs/storage-format-v1.md §16), and the frame's check
// marks ([FrameTable.MarkChecked]).
const frameMetaBytes = 24 + checkMarks*8

// checkMarks is the number of check marks of one frame, one for each quarter of
// the page (rmp #4175).
const checkMarks = 4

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
	// arena is the memory the table's frames stand for, set by [NewPager]. Nothing
	// reads it: whoever still uses the table keeps the arena mapped.
	arena   *Arena
	state   []atomic.Uint64 // §16 state word per frame
	binding []atomic.Uint64 // §16 binding word per frame; written under X only
	recLSN  []atomic.Uint64 // §16 recLSN per frame; valid iff DIRTY
	checked []atomic.Uint64 // checkMarks per frame: the word checked << versionBits+1 | its Version

	waits waitTable

	acct  *memtrack.Account
	bytes int64 // reserved through acct
}

// FrameTableBytes returns the memory that [NewFrameTable] reserves for numFrames frames.
func FrameTableBytes(numFrames uint32) int64 { return int64(numFrames)*frameMetaBytes + waitTableBytes }

// NewFrameTable returns the metadata for numFrames frames, every frame FREE,
// clean and unbound. Its RAM (56 bytes per frame plus the fixed wait table) is
// reserved through acct before it is allocated; a refusal returns the budget's
// error (wrapping memtrack.ErrPoolExhausted) and allocates nothing. A nil acct
// leaves the metadata unaccounted.
func NewFrameTable(numFrames uint32, acct *memtrack.Account) (*FrameTable, error) {
	if numFrames == 0 || numFrames == math.MaxUint32 {
		return nil, fmt.Errorf("%w: frame count %d", ErrInvalidConfig, numFrames)
	}
	need := FrameTableBytes(numFrames)
	if acct != nil {
		if err := acct.Reserve(need); err != nil {
			return nil, fmt.Errorf("pagecache: frame metadata for %d frames: %w", numFrames, err)
		}
	}
	t := &FrameTable{
		state:   make([]atomic.Uint64, numFrames),
		binding: make([]atomic.Uint64, numFrames),
		recLSN:  make([]atomic.Uint64, numFrames),
		checked: make([]atomic.Uint64, int(numFrames)*checkMarks),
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

// retire detaches frame f for good, for [Arena.Retire]: unbound, FREE and with a
// new version. It reports false, leaving f as it is, when f is latched or pinned.
func (t *FrameTable) retire(f uint32) bool {
	if t.State(f).Pins() != 0 || !t.ExclusiveTryAcquire(f) {
		return false
	}
	if t.State(f).Pins() != 0 { // pinned before the latch was taken
		t.ExclusiveRelease(f)
		return false
	}
	t.Bind(f, Unbound)
	t.SetFrameState(f, FrameFree)
	t.ExclusiveRelease(f)
	return true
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

// Checked reports whether [FrameTable.MarkChecked] recorded, for version v of
// frame f, the check of what starts at word word of its page.
func (t *FrameTable) Checked(f uint32, v Version, word int) bool {
	return t.checked[checkMark(f, word)].Load() == checkedAt(v, word)
}

// MarkChecked records that a reader has found right what starts at word word of
// the page, in version v of frame f, the version its section validated
// ([FrameTable.Validate]). What is checked must follow from the bytes of the
// page alone.
//
// No writer has to clear a mark. The mark holds the version it was made for, and
// whatever changes the bytes or the page of a frame holds the exclusive latch,
// whose release makes a new version, so the mark no longer answers for the
// frame. For the same reason a reader that is late with its mark does no harm.
//
// A mark is taken by the first reader that comes after a change; another check
// in the same quarter of the page is then not recorded, so that readers of one
// version write it once and do not take the cache line from each other.
func (t *FrameTable) MarkChecked(f uint32, v Version, word int) {
	m := &t.checked[checkMark(f, word)]
	if old := m.Load(); old != 0 && Version(old&validateMask) == v || !t.Validate(f, v) {
		return
	}
	m.Store(checkedAt(v, word))
}

// checkMark returns the index of the mark for word word of frame f's page.
func checkMark(f uint32, word int) int {
	return int(f)*checkMarks + word/(pagefile.PageSize/8/checkMarks)
}

// checkedAt returns the mark of word word, above 0, in version v. Bit 40 of a
// validated version, the exclusive latch, is zero, and word needs 11 bits.
func checkedAt(v Version, word int) uint64 { return uint64(word)<<(versionBits+1) | uint64(v) } //nolint:gosec // G115: 0 < word < PageSize/8

// WaitUnlocked parks until frame f is not exclusively latched, honouring ctx.
// It is the fallback of an optimistic reader that failed its bounded retries
// (3390 C4): the reader then retries optimistically, and takes the shared latch
// only after a bounded number of such park cycles.
//
// WaitUnlocked waits on the frame whatever page it holds. A caller that holds
// another latch and found f through a page-table lookup or a fault uses
// [FrameTable.WaitUnlockedBound] instead: eviction may hand f to another page
// meanwhile, whose holder may wait for the caller's latch.
func (t *FrameTable) WaitUnlocked(ctx context.Context, f uint32) error {
	_, err := t.waitUnlocked(ctx, f, anyBinding)
	return err
}

// WaitUnlockedBound is [FrameTable.WaitUnlocked] for a frame the caller
// expects to hold page b: it also returns, with nil, as soon as f neither
// holds b nor is being filled ([FrameTable.Holds]). The caller then looks the
// page up again. A goroutine that holds a latch never waits on a frame that
// eviction gave to another page (sprint 382 task 3436, FINDING 4651).
func (t *FrameTable) WaitUnlockedBound(ctx context.Context, f uint32, b Binding) error {
	_, err := t.waitUnlocked(ctx, f, b)
	return err
}

// waitUnlocked is WaitUnlocked; with want other than anyBinding it stops
// (false, nil) once f stops holding want.
func (t *FrameTable) waitUnlocked(ctx context.Context, f uint32, want Binding) (bool, error) {
	for spins := 0; ; spins++ {
		if want != anyBinding && !t.Holds(f, want) {
			return false, nil
		}
		st := t.state[f].Load()
		if st&bitX == 0 {
			return true, nil
		}
		if want != anyBinding && st&frameStateMask != uint64(FrameFilling)<<frameStateShift && tryOnly(ctx) {
			// A try-only caller does not wait for a latch holder; it retries
			// (and, past its optimistic attempts, try-acquires) instead. A
			// fill is I/O, not a latch hold, and is waited for.
			return true, nil
		}
		if spins < spinAttempts {
			if spins > 0 {
				runtime.Gosched()
			}
			continue
		}
		if err := t.park(ctx, f, waitUnlocked, want); err != nil {
			if errors.Is(err, errRebound) {
				return false, nil
			}
			return false, err
		}
		spins = 0
	}
}

// ErrWouldBlock is returned by a binding-checked page-latch acquisition
// ([FrameTable.ExclusiveAcquireBound], [FrameTable.SharedAcquireBound],
// [Pager.LatchExclusive], [Pager.NewPage] on a resident page) made under a
// [TryOnly] context when the latch is held: nothing is held then. The
// background caller releases everything it holds and retries later.
var ErrWouldBlock = errors.New("pagecache: page latch busy (try-only acquisition)")

// tryOnlyKey is the context key of [TryOnly].
type tryOnlyKey struct{}

// TryOnly returns a copy of ctx under which every binding-checked page-latch
// acquisition of this package is a try-acquisition: it fails at once with
// [ErrWouldBlock] instead of spinning or parking behind a holder, and
// [FrameTable.WaitUnlockedBound] returns at once instead of waiting for a
// latch holder (a page being filled is still waited for: the fill is I/O, not
// a latch hold). Background paths — purge, page reclamation, undo purge — run
// under it, as format §15.1 requires ("background paths use try-acquisition
// only"; sprint 382 task 3436, coordinator DECISION 4660), so they never wait
// on a foreground writer while holding latches. Faults, I/O slots and free
// frames are still waited for, honouring ctx.
//
// The mode is a property of the whole background operation, carried as a
// context value like its deadline; it is read only on the blocked path, so an
// uncontended acquisition pays nothing for it.
func TryOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, tryOnlyKey{}, true)
}

// IsTryOnly reports whether ctx was derived from [TryOnly].
func IsTryOnly(ctx context.Context) bool { return tryOnly(ctx) }

func tryOnly(ctx context.Context) bool {
	v, _ := ctx.Value(tryOnlyKey{}).(bool)
	return v
}

// anyBinding is the binding argument of a wait that does not depend on the
// page a frame holds. Its reserved bits (56-63) are not all ones, so it is
// neither a page binding nor [Unbound].
const anyBinding = Binding(^uint64(0) &^ (uint64(1) << 63))

// errRebound is the internal result of a park whose frame stopped holding the
// page the waiter expects.
var errRebound = errors.New("pagecache: frame rebound")

// Holds reports whether frame f holds page b, or is being filled (FILLING,
// not yet bound): a frame a goroutine may wait on for b without risking a
// wait on an unrelated page. A fill holds only its frame's exclusive latch
// and an I/O slot, so waiting on any filling frame ends when its read ends.
func (t *FrameTable) Holds(f uint32, b Binding) bool {
	got := Binding(t.binding[f].Load())
	if got == b {
		return true
	}
	return got == Unbound && t.state[f].Load()&frameStateMask == uint64(FrameFilling)<<frameStateShift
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
// been rebound before the acquisition. A caller that holds another latch uses
// [FrameTable.SharedAcquireBound].
func (t *FrameTable) SharedAcquire(ctx context.Context, f uint32) error {
	_, err := t.sharedAcquire(ctx, f, anyBinding)
	return err
}

// SharedAcquireBound takes the shared latch of frame f for page b. It returns
// true holding the latch when f is BOUND to b; false, holding nothing, when f
// stopped holding b before or while it waited — eviction detached it, and it
// may now hold another page whose holder waits for the caller's latches
// (sprint 382 task 3436, FINDING 4651). The caller then faults the page again.
// It returns ctx's error if ctx ends first; nothing is held then.
func (t *FrameTable) SharedAcquireBound(ctx context.Context, f uint32, b Binding) (bool, error) {
	ok, err := t.sharedAcquire(ctx, f, b)
	if !ok || err != nil {
		return false, err
	}
	if !t.boundTo(f, b) {
		t.SharedRelease(f)
		return false, nil
	}
	return true, nil
}

// sharedAcquire is SharedAcquire; with want other than anyBinding it gives up
// (false, nil) once f stops holding want.
func (t *FrameTable) sharedAcquire(ctx context.Context, f uint32, want Binding) (bool, error) {
	w := &t.state[f]
	for spins := 0; ; spins++ {
		s := w.Load()
		if !sharedBlocked(s) {
			if w.CompareAndSwap(s, s+sharedOne) {
				return true, nil
			}
			continue
		}
		if want != anyBinding {
			if !t.Holds(f, want) {
				return false, nil
			}
			if tryOnly(ctx) {
				return false, ErrWouldBlock
			}
		}
		if spins < spinAttempts {
			if spins > 0 {
				runtime.Gosched()
			}
			continue
		}
		if err := t.park(ctx, f, waitShared, want); err != nil {
			if errors.Is(err, errRebound) {
				return false, nil
			}
			return false, err
		}
		spins = 0
	}
}

// boundTo reports whether frame f, latched by the caller, is BOUND to b.
func (t *FrameTable) boundTo(f uint32, b Binding) bool {
	return Binding(t.binding[f].Load()) == b && t.state[f].Load()&frameStateMask == uint64(FrameBound)<<frameStateShift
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
// frame) is awaited while X is held, except along the fixed latch order. A
// caller that holds another latch, or addresses a page rather than a free
// frame, uses [FrameTable.ExclusiveAcquireBound] or [Pager.LatchExclusive].
func (t *FrameTable) ExclusiveAcquire(ctx context.Context, f uint32) error {
	_, err := t.exclusiveAcquire(ctx, f, anyBinding)
	return err
}

// ExclusiveAcquireBound takes the exclusive latch of frame f for page b. It
// returns true holding the latch when f is BOUND to b; false, holding
// nothing, when f stopped holding b before or while it waited (see
// [FrameTable.SharedAcquireBound]); ctx's error if ctx ends first.
//
// A frame index found by a fault or a page-table lookup is only a hint: once
// the caller stops looking, eviction may detach the frame and hand it, still
// exclusively latched, to another page's NewPage or fault. A plain
// [FrameTable.ExclusiveAcquire] would then wait on that other page, whose
// holder may wait for a latch the caller holds (sprint 382 task 3436,
// FINDING 4651). Eviction's rebinding wakes this waiter ([FrameTable.Bind]),
// which then gives up.
func (t *FrameTable) ExclusiveAcquireBound(ctx context.Context, f uint32, b Binding) (bool, error) {
	ok, err := t.exclusiveAcquire(ctx, f, b)
	if !ok || err != nil {
		return false, err
	}
	if !t.boundTo(f, b) {
		t.ExclusiveRelease(f)
		return false, nil
	}
	return true, nil
}

// exclusiveAcquire is ExclusiveAcquire; with want other than anyBinding it
// gives up (false, nil) once f stops holding want. ctx is used on the blocked
// path only.
func (t *FrameTable) exclusiveAcquire(ctx context.Context, f uint32, want Binding) (bool, error) {
	w := &t.state[f]
	if s := w.Load(); !exclusiveBlocked(s) && w.CompareAndSwap(s, (s|bitX)&^bitXPending) {
		return true, nil
	}
	return t.exclusiveWait(ctx, f, want)
}

// exclusiveWait is exclusiveAcquire past its first attempt.
func (t *FrameTable) exclusiveWait(ctx context.Context, f uint32, want Binding) (bool, error) {
	w := &t.state[f]
	parked, returned := false, false
	defer func() {
		if !returned && parked {
			// A method of ctx panicked (rmp #3969): withdraw the X_PENDING of an
			// earlier park, as a waiter that gives up does.
			t.dropPending(f)
		}
	}()
	ok, err := t.exclusiveLoop(ctx, w, f, want, &parked)
	returned = true
	return ok, err
}

// exclusiveLoop is the loop of exclusiveWait. It sets *parked once a park may
// have set X_PENDING.
func (t *FrameTable) exclusiveLoop(ctx context.Context, w *atomic.Uint64, f uint32, want Binding, parked *bool) (bool, error) {
	for spins := 0; ; spins++ {
		s := w.Load()
		if !exclusiveBlocked(s) {
			if w.CompareAndSwap(s, (s|bitX)&^bitXPending) {
				return true, nil
			}
			continue
		}
		if want != anyBinding {
			if !t.Holds(f, want) {
				if *parked {
					// An earlier park set X_PENDING; a waiter that gives up
					// withdraws it, or shared acquirers of the frame's next
					// page would wait for a writer that never comes.
					t.dropPending(f)
				}
				return false, nil
			}
			if tryOnly(ctx) {
				return false, ErrWouldBlock
			}
		}
		if spins < spinAttempts {
			if spins > 0 {
				runtime.Gosched()
			}
			continue
		}
		if err := t.park(ctx, f, waitExclusive, want); err != nil {
			if errors.Is(err, errRebound) {
				return false, nil
			}
			return false, err
		}
		*parked = true
		spins = 0
	}
}

// dropPending withdraws an exclusive waiter of frame f that gave up after a
// park: X_PENDING is cleared unless another exclusive waiter of f is parked.
func (t *FrameTable) dropPending(f uint32) {
	sh := &t.waits.shards[f&(waitShards-1)]
	sh.mu.Lock()
	t.dropPendingLocked(sh, f)
	sh.mu.Unlock()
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
//
// Bind wakes the goroutines parked on f: a binding-checked waiter
// ([FrameTable.ExclusiveAcquireBound], [FrameTable.SharedAcquireBound],
// [FrameTable.WaitUnlockedBound]) that expects another page then gives up
// instead of waiting for the new holder's release. A parked waiter set WAITERS
// before it re-checked the binding, and Bind stores the binding before it
// reads WAITERS, so one of the two sees the other (sequentially consistent
// atomics).
func (t *FrameTable) Bind(f uint32, b Binding) {
	t.binding[f].Store(uint64(b))
	if t.state[f].Load()&bitWaiters != 0 {
		t.waits.wakeAll(f)
	}
}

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
