package pagecache

import (
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// State-word layout, docs/storage-format-v1.md §16 (frozen):
//
//	bits  0-39  version (bumped by every exclusive release)
//	bit   40    X (exclusive latch held)
//	bits 41-47  shared count (max 127; the next acquirer parks)
//	bit   48    X_PENDING (a writer waits; new shared acquirers wait)
//	bit   49    WAITERS (a goroutine is parked on this frame)
//	bit   50    DIRTY
//	bits 51-53  usage (CLOCK, saturating at UsageMax)
//	bits 54-57  pin count (max 15)
//	bits 58-59  frame state (0 BOUND, 1 FREE, 2 FILLING, 3 EVICTING)
//	bits 60-63  reserved, zero
//
// Optimistic validation compares bits 0-40 only, so legal metadata writes
// (shared count, pins, usage, waiter bits) never invalidate a reader.
const (
	versionBits = 40
	versionMask = uint64(1)<<versionBits - 1

	bitX = uint64(1) << 40

	sharedShift = 41
	sharedOne   = uint64(1) << sharedShift
	sharedMask  = uint64(0x7F) << sharedShift
	// MaxShared is the largest shared-latch count a frame holds at once; the next
	// shared acquirer parks until a holder releases.
	MaxShared = 127

	bitXPending = uint64(1) << 48
	bitWaiters  = uint64(1) << 49
	bitDirty    = uint64(1) << 50

	usageShift = 51
	usageMask  = uint64(0x7) << usageShift
	// UsageMax is the saturation value of the CLOCK usage counter (§2.1).
	UsageMax = 4

	pinShift = 54
	pinOne   = uint64(1) << pinShift
	pinMask  = uint64(0xF) << pinShift
	// MaxPins is the largest pin count of one frame.
	MaxPins = 15

	frameStateShift = 58
	frameStateMask  = uint64(0x3) << frameStateShift

	// validateMask selects the bits an optimistic section compares.
	validateMask = versionMask | bitX
)

// FrameState is the life-cycle state of a frame, stored in bits 58-59 of its
// state word.
type FrameState uint8

// Frame states (§16).
const (
	// FrameBound: the frame holds the page named by its binding word.
	FrameBound FrameState = 0
	// FrameFree: the frame holds no page and is available for a fill.
	FrameFree FrameState = 1
	// FrameFilling: page I/O is filling the frame; the filler holds X.
	FrameFilling FrameState = 2
	// FrameEvicting: eviction is detaching the frame; the evictor holds X.
	FrameEvicting FrameState = 3
)

// State is a snapshot of one frame's 64-bit state word. It is a plain value:
// safe to copy and read from any goroutine, and stale as soon as it is loaded.
type State uint64

// Version returns the frame version (bits 0-39).
func (s State) Version() uint64 { return uint64(s) & versionMask }

// Exclusive reports whether the exclusive latch was held.
func (s State) Exclusive() bool { return uint64(s)&bitX != 0 }

// Shared returns the shared-latch count.
func (s State) Shared() int { return int((uint64(s) & sharedMask) >> sharedShift) }

// ExclusivePending reports whether a writer was waiting for the exclusive latch.
func (s State) ExclusivePending() bool { return uint64(s)&bitXPending != 0 }

// Waiters reports whether a goroutine was parked on the frame.
func (s State) Waiters() bool { return uint64(s)&bitWaiters != 0 }

// Dirty reports whether the frame held changes not yet written back.
func (s State) Dirty() bool { return uint64(s)&bitDirty != 0 }

// Usage returns the CLOCK usage counter (0 to UsageMax).
func (s State) Usage() int { return int((uint64(s) & usageMask) >> usageShift) }

// Pins returns the pin count.
func (s State) Pins() int { return int((uint64(s) & pinMask) >> pinShift) }

// FrameState returns the frame's life-cycle state.
func (s State) FrameState() FrameState {
	return FrameState((uint64(s) & frameStateMask) >> frameStateShift)
}

// Version is the value an optimistic section captures with
// [FrameTable.OptimisticBegin] and checks with [FrameTable.Validate]: bits 0-40
// of the state word (version and X). It is a plain value.
type Version uint64

// Binding-word layout (§16): bits 0-47 page number, bits 48-55 file kind,
// bits 56-63 reserved zero; all ones means unbound.
const (
	pageBits = 48
	// MaxPageNo is the largest page number a binding word or the page table
	// accepts.
	MaxPageNo = uint64(1)<<pageBits - 1
	fileShift = 48
	// MaxFiles is the number of distinct file kinds a binding word can name.
	MaxFiles = 256
)

// Binding names the data-file page a frame holds: (file kind, page number). It
// is a plain value.
type Binding uint64

// Unbound is the binding word of a frame that holds no page.
const Unbound = Binding(^uint64(0))

// MakeBinding returns the binding of page in file. page must not exceed
// [MaxPageNo]; callers validate page numbers before use (§1.4 rule 5), and an
// out-of-range page yields [Unbound], which no frame ever matches.
func MakeBinding(file uint8, page uint64) Binding {
	if page > MaxPageNo {
		return Unbound
	}
	return Binding(uint64(file)<<fileShift | page)
}

// File returns the file kind of b.
func (b Binding) File() uint8 {
	return uint8(uint64(b) >> fileShift) //nolint:gosec // G115: intended truncation to bits 48-55; bits 56-63 are reserved.
}

// Page returns the page number of b.
func (b Binding) Page() uint64 { return uint64(b) & MaxPageNo }

// UnmappedFrame is the page-table entry of a page that no frame holds (§16).
const UnmappedFrame = ^uint32(0)

// ErrInvalidConfig reports an arena, frame-table or page-table parameter that
// violates docs/storage-format-v1.md §16 (size not a whole number of pages, no
// frame, too many frames, overflow, bad page size or file count).
var ErrInvalidConfig = errors.New("pagecache: invalid configuration")

// ErrPageOutOfRange reports a page number above [MaxPageNo] or a file kind the
// page table was not built for.
var ErrPageOutOfRange = errors.New("pagecache: page out of range")

// ErrClosed reports an operation on an arena or page table after Close.
var ErrClosed = fmt.Errorf("pagecache: closed: %w", pagefile.ErrStoreClosed)
