package record

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// optimisticAttempts is the number of optimistic sections a reader tries on a
// page before it copies under the shared latch (3390 C4, as
// pagecache.Pager.ReadPage).
const optimisticAttempts = 4

// frameIO bundles the page-cache handles the record stores latch and copy
// through. It holds no mutable state and is safe for concurrent use.
type frameIO struct {
	pager  *pagecache.Pager
	frames *pagecache.FrameTable
	arena  *pagecache.Arena
}

// copyWords copies, as one consistent image of page of data file k, words
// [0, len(head)) into head and words [first, first+len(dst)) into dst: up to
// optimisticAttempts optimistic sections (fault, copy with atomic loads,
// validate; §1.3), parking on the exclusive latch between them, then a copy
// under the shared latch. first+len(dst) must not exceed the page; the caller
// checks it against validated values before calling (§1.4 rule 2).
func (io *frameIO) copyWords(ctx context.Context, k pagefile.FileKind, page uint64, head []uint64, first int, dst []uint64) error {
	b := pagecache.MakeBinding(uint8(k), page)
	for attempt := 0; ; attempt++ {
		f, err := io.pager.Fault(ctx, k, page)
		if err != nil {
			return err
		}
		if attempt < optimisticAttempts {
			if v, ok := io.frames.OptimisticBegin(f, b); ok {
				io.arena.CopyWords(f, 0, head)
				io.arena.CopyWords(f, first, dst)
				if io.frames.Validate(f, v) {
					return nil
				}
			}
			if err := io.frames.WaitUnlocked(ctx, f); err != nil {
				return err
			}
			continue
		}
		if err := io.frames.SharedAcquire(ctx, f); err != nil {
			return err
		}
		if io.frames.Binding(f) == b && io.frames.State(f).FrameState() == pagecache.FrameBound {
			io.arena.CopyWords(f, 0, head)
			io.arena.CopyWords(f, first, dst)
			io.frames.SharedRelease(f)
			return nil
		}
		io.frames.SharedRelease(f)
		attempt = -1 // rebound: fault again, optimistically first
	}
}

// latchX makes page of file k resident and returns its frame with the
// exclusive latch held, faulting again when the frame was rebound meanwhile.
func (io *frameIO) latchX(ctx context.Context, k pagefile.FileKind, page uint64) (uint32, error) {
	b := pagecache.MakeBinding(uint8(k), page)
	for {
		f, err := io.pager.Fault(ctx, k, page)
		if err != nil {
			return pagecache.UnmappedFrame, err
		}
		if err := io.frames.ExclusiveAcquire(ctx, f); err != nil {
			return pagecache.UnmappedFrame, err
		}
		if io.frames.Binding(f) == b && io.frames.State(f).FrameState() == pagecache.FrameBound {
			return f, nil
		}
		io.frames.ExclusiveRelease(f)
	}
}

// pin faults page of file k and pins its frame, so it stays resident until
// unpin (3390 C1). The pin is best effort: a saturated pin count, or a frame
// rebound before the pin, leaves the page unpinned and the later latch faults
// it again. It returns the pinned frame and whether a pin is held.
func (io *frameIO) pin(ctx context.Context, k pagefile.FileKind, page uint64) (uint32, bool, error) {
	f, err := io.pager.Fault(ctx, k, page)
	if err != nil {
		return pagecache.UnmappedFrame, false, err
	}
	if !io.frames.Pin(f) {
		return f, false, nil
	}
	if io.frames.Binding(f) != pagecache.MakeBinding(uint8(k), page) {
		io.frames.Unpin(f)
		return f, false, nil
	}
	return f, true, nil
}

// heldPin is a best-effort pin taken by [frameIO.pin].
type heldPin struct {
	frame uint32
	held  bool
}

// release drops the pin, if held.
func (p *heldPin) release(io *frameIO) {
	if p.held {
		io.frames.Unpin(p.frame)
		p.held = false
	}
}
