package pagecache

import (
	"errors"
	"fmt"
	"math"
	"math/bits"
	"os"
	"runtime"
	"sync/atomic"
)

// MaxPageSize is the largest page size an arena accepts: a PagePtr carries the
// byte offset in 16 bits (docs/storage-format-v1.md §1.6).
const MaxPageSize = 1 << 16

// minPageSize is the smallest page size an arena accepts. It keeps the frame
// count of a given cache size, and therefore the frame metadata, bounded.
const minPageSize = 512

// Arena is the page cache's frame memory: one allocation of exactly the
// configured cache size, cut into frames of PageSize bytes. Frame i is bytes
// [i*PageSize, (i+1)*PageSize). The arena holds bytes only, never a Go pointer
// (§1.5); frames are identified by index, never by address.
//
// Arena has no lock. Its methods may be called from any number of goroutines,
// but the bytes of a frame are read and written only under the latch protocol
// of [FrameTable]: plain byte access ([Arena.Frame]) only while holding the
// frame's exclusive latch — writes only while no optimistic reader can be
// inside the frame (frame state FILLING or FREE), reads also in a BOUND frame
// (see [Arena.Frame]); every other access goes through the atomic word
// helpers. [Arena.ReleaseFrames] must not run concurrently with any access to
// the frames it affects; [Arena.Retire] and [Arena.Close] may.
type Arena struct {
	// mem is the whole arena as bytes; words is the same memory as 64-bit words.
	// Both views are created once by allocFrames (the single unsafe helper of the
	// package, 3392 R4) and never re-sliced to a different base.
	mem           []byte
	words         []uint64
	pageSize      int
	wordsPerPage  int
	numFrames     uint32
	osPageSize    int
	framesPerUnit uint32 // frames per OS VM page (1 when PageSize >= VM page)

	closed atomic.Bool
}

// NewArena allocates an arena of exactly cacheBytes bytes of frames of pageSize
// bytes. Validation (docs/storage-format-v1.md §16, 3392 R4) runs before any
// allocation: pageSize is a power of two in [512, MaxPageSize]; cacheBytes is a
// whole, positive number of pages that fits the address space; the frame count
// is at most math.MaxUint32 (the value math.MaxUint32 itself is never a frame
// index: it is [UnmappedFrame]). A violation returns an error wrapping
// [ErrInvalidConfig].
//
// The memory is an anonymous private mapping on Linux, Darwin and the BSDs, an
// anonymous mapping through github.com/edsrzf/mmap-go elsewhere, and a Go heap
// []uint64 under the race build. It reads as zero until written.
func NewArena(cacheBytes int64, pageSize int) (*Arena, error) {
	if pageSize < minPageSize || pageSize > MaxPageSize || bits.OnesCount(uint(pageSize)) != 1 {
		return nil, fmt.Errorf("%w: page size %d is not a power of two in [%d, %d]",
			ErrInvalidConfig, pageSize, minPageSize, MaxPageSize)
	}
	if cacheBytes <= 0 || cacheBytes%int64(pageSize) != 0 {
		return nil, fmt.Errorf("%w: cache size %d is not a positive multiple of the page size %d",
			ErrInvalidConfig, cacheBytes, pageSize)
	}
	if uint64(cacheBytes) > uint64(math.MaxInt) {
		return nil, fmt.Errorf("%w: cache size %d exceeds the address space", ErrInvalidConfig, cacheBytes)
	}
	frames := cacheBytes / int64(pageSize)
	if frames > math.MaxUint32 {
		return nil, fmt.Errorf("%w: %d frames exceed the frame-index range", ErrInvalidConfig, frames)
	}
	osPage := os.Getpagesize()
	perUnit := uint32(1)
	if osPage > pageSize {
		perUnit = uint32(osPage / pageSize) //nolint:gosec // G115: both are positive powers of two and osPage/pageSize <= osPage.
	}
	mem, words, owner, err := allocFrames(int(cacheBytes))
	if err != nil {
		return nil, fmt.Errorf("pagecache: allocate %d-byte arena: %w", cacheBytes, err)
	}
	a := &Arena{
		mem:           mem,
		words:         words,
		pageSize:      pageSize,
		wordsPerPage:  pageSize / 8,
		numFrames:     uint32(frames), //nolint:gosec // G115: 0 < frames <= MaxUint32, checked above.
		osPageSize:    osPage,
		framesPerUnit: perUnit,
	}
	// The mapping goes when no goroutine can reach the arena any more, never
	// before: an access to an unmapped page kills the host process (rmp #4010).
	runtime.AddCleanup(a, func(o allocation) { _ = freeFrames(o) }, owner) // nobody is left to take an error
	return a, nil
}

// PageSize returns the frame size in bytes.
func (a *Arena) PageSize() int { return a.pageSize }

// NumFrames returns the number of frames.
func (a *Arena) NumFrames() uint32 { return a.numFrames }

// Bytes returns the arena size in bytes (NumFrames * PageSize).
func (a *Arena) Bytes() int64 { return int64(a.numFrames) * int64(a.pageSize) }

// Frame returns frame i as a byte slice of exactly PageSize bytes, capacity
// capped so it cannot reach the next frame. i must be below NumFrames.
//
// Plain byte writes are permitted only to a goroutine that holds the frame's
// exclusive latch while the frame state is FILLING or FREE (no optimistic reader
// can be inside it, because [FrameTable.OptimisticBegin] rejects both states).
// Plain byte reads are permitted in those states and also to the holder of the
// exclusive latch of a BOUND frame: that holder is the frame's only writer,
// shared holders are excluded, and optimistic readers only load, so a plain
// read cannot race ([PageLogger] copies full-page images this way). For a
// BOUND frame, writers store every word an optimistic reader may read with
// [Arena.StoreWords] (§1.3), and other readers copy with [Arena.CopyWords].
//
// During recovery no optimistic reader exists before the store is open, so redo changes a
// BOUND frame with plain writes under its exclusive latch.
func (a *Arena) Frame(i uint32) []byte {
	off := int(i) * a.pageSize
	return a.mem[off : off+a.pageSize : off+a.pageSize]
}

// Words returns frame i as a slice of PageSize/8 64-bit words, capacity capped
// at the frame. Callers access its elements with sync/atomic only (§1.3).
func (a *Arena) Words(i uint32) []uint64 {
	off := int(i) * a.wordsPerPage
	return a.words[off : off+a.wordsPerPage : off+a.wordsPerPage]
}

// CopyWords copies len(dst) words of frame i, starting at word index first, into
// dst with sync/atomic 64-bit loads: the copy step of an optimistic section
// (§1.3). It panics, like any slice expression, if the range leaves the frame.
func (a *Arena) CopyWords(i uint32, first int, dst []uint64) {
	src := a.Words(i)[first : first+len(dst)]
	for k := range dst {
		dst[k] = atomic.LoadUint64(&src[k])
	}
}

// StoreWords stores src into frame i, starting at word index first, with
// sync/atomic 64-bit stores: the write step of an exclusive-latch holder on a
// frame optimistic readers may be reading (§1.3). It panics, like any slice
// expression, if the range leaves the frame.
func (a *Arena) StoreWords(i uint32, first int, src []uint64) {
	dst := a.Words(i)[first : first+len(src)]
	for k, v := range src {
		atomic.StoreUint64(&dst[k], v)
	}
}

// ReleaseFrames returns the physical memory of frames [first, first+n) to the
// operating system; afterwards the frames read as zero and are refaulted on
// first touch. It is the arena's only release primitive (task 3384 DECISION
// 4206): frames are otherwise reused in place, and no eviction releases memory.
//
// The extent must be aligned to the OS VM page: first and n must be multiples
// of the frames per VM page (1 when PageSize is at least the VM page; 16 KiB on
// Darwin arm64), so a release never zeroes a neighbouring frame. The caller
// holds the exclusive latch of every frame in the extent, each FREE and clean.
//
// On Linux, Darwin and the BSDs the extent is replaced by a fresh anonymous
// mapping (mmap MAP_FIXED), the only primitive measured to drop RSS
// deterministically on Darwin; on Linux the effect is UNVERIFIED (decision D33).
// Under the race build and on other platforms the extent is zeroed and its RSS
// is not returned.
func (a *Arena) ReleaseFrames(first, n uint32) error {
	if a.closed.Load() {
		return ErrClosed
	}
	if n == 0 {
		return nil
	}
	if uint64(first)+uint64(n) > uint64(a.numFrames) {
		return fmt.Errorf("%w: release [%d, %d) beyond %d frames",
			ErrInvalidConfig, first, uint64(first)+uint64(n), a.numFrames)
	}
	if first%a.framesPerUnit != 0 || n%a.framesPerUnit != 0 {
		return fmt.Errorf("%w: release [%d, +%d) is not aligned to the %d-byte VM page",
			ErrInvalidConfig, first, n, a.osPageSize)
	}
	off := int(first) * a.pageSize
	end := off + int(n)*a.pageSize
	if err := releaseRange(a.mem[off:end:end]); err != nil {
		return fmt.Errorf("pagecache: release frames [%d, +%d): %w", first, n, err)
	}
	return nil
}

// Close ends the arena: ReleaseFrames fails from then on. It returns nil, is idempotent and
// may run while goroutines still read or write frames: the memory stays mapped,
// so a late access never faults. [Arena.Retire] returns the physical memory of the
// frames nobody uses; the address range is unmapped by the garbage collector once
// nothing refers to the arena, which includes every goroutine inside a frame,
// because it goes on to use a [FrameTable], and the table refers to the arena.
func (a *Arena) Close() error {
	a.closed.Store(true)
	return nil
}

// Retire returns to the operating system the memory of every frame of t that no
// goroutine has latched or pinned, and closes the arena. The store calls it when it
// has stopped handing out frames ([Evictor.Close], [PageTable.Close]) while a
// reader or a writer that did not end in time may still run (rmp #4010).
//
// A retired frame is unbound and FREE, and its version has moved: an optimistic
// section that began before fails [FrameTable.Validate], whatever it read, and no
// new one begins. Only then is the memory replaced by zero pages. A frame that is
// latched or pinned keeps its content for its holder, and its memory until the
// arena is unmapped; so do its neighbours in the same VM page.
//
// Under the race build and on platforms without mmap(MAP_FIXED) the frames are
// retired, and all memory is returned by the garbage collector.
func (a *Arena) Retire(t *FrameTable) error {
	if a.closed.Swap(true) {
		return nil
	}
	var errs []error
	first, n := uint32(0), uint32(0) // the run of retired frames not yet dropped
	drop := func() {
		if n > 0 {
			errs = append(errs, a.drop(first, n))
		}
		n = 0
	}
	for u := uint32(0); u+a.framesPerUnit <= a.numFrames; u += a.framesPerUnit {
		quiet := true
		for f := u; f < u+a.framesPerUnit; f++ {
			quiet = t.retire(f) && quiet
		}
		if !quiet {
			drop()
			continue
		}
		if n == 0 {
			first = u
		}
		n += a.framesPerUnit
	}
	drop()
	return errors.Join(errs...)
}

// drop replaces the memory of frames [first, first+n), whole VM pages that no
// frame of a [FrameTable] is bound to.
func (a *Arena) drop(first, n uint32) error {
	off := int(first) * a.pageSize
	end := off + int(n)*a.pageSize
	if err := dropRange(a.mem[off:end:end]); err != nil {
		return fmt.Errorf("pagecache: release frames [%d, +%d) at close: %w", first, n, err)
	}
	return nil
}
