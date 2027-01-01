package record

import (
	"context"
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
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
	return io.copyWordsVia(ctx, nil, k, page, head, first, dst)
}

// copyWordsVia is copyWords with every fault taken through ring r when r is
// not nil ([pagecache.Ring.Fault]: a miss fills a frame the ring recycles, a
// hit raises the frame's usage to 1 at most), else through the pager's
// default strategy. r must be a ring over io.pager.
func (io *frameIO) copyWordsVia(ctx context.Context, r *pagecache.Ring, k pagefile.FileKind, page uint64, head []uint64, first int, dst []uint64) error {
	_, err := io.copyWordsSection(ctx, r, k, page, head, first, dst)
	return err
}

// copySection identifies the optimistic section a copy was validated in: its
// frame and version. ok is false when the copy was taken under the shared
// latch, which leaves no version to validate later.
type copySection struct {
	frame   uint32
	version pagecache.Version
	ok      bool
}

// copyWordsSection is [frameIO.copyWordsVia] that also returns the section
// the copy was validated in, so that the caller can later learn, with
// [frameIO.unchangedSince], that the page has not changed since the copy.
//
// Without a ring, the first attempt is [pagecache.Pager.ReadResident]: a
// resident, unlatched page is copied with one load of the frame's state and
// binding (task 3610); any other case takes the loop below.
func (io *frameIO) copyWordsSection(ctx context.Context, r *pagecache.Ring, k pagefile.FileKind, page uint64, head []uint64, first int, dst []uint64) (copySection, error) {
	if r == nil {
		if f, v, ok := io.pager.ReadResident(k, page, head, first, dst); ok {
			return copySection{frame: f, version: v, ok: true}, nil
		}
	}
	b := pagecache.MakeBinding(uint8(k), page)
	for attempt := 0; ; attempt++ {
		f, err := io.fault(ctx, r, k, page)
		if err != nil {
			if noRecordThere(k, err) {
				clear(head)
				clear(dst)
				return copySection{}, nil
			}
			return copySection{}, err
		}
		if attempt < optimisticAttempts {
			if v, ok := io.frames.OptimisticBegin(f, b); ok {
				io.arena.CopyWords(f, 0, head)
				io.arena.CopyWords(f, first, dst)
				if io.frames.Validate(f, v) {
					return copySection{frame: f, version: v, ok: true}, nil
				}
			}
			if err := io.frames.WaitUnlockedBound(ctx, f, b); err != nil {
				return copySection{}, err
			}
			continue
		}
		ok, err := io.frames.SharedAcquireBound(ctx, f, b)
		if err != nil {
			return copySection{}, err
		}
		if ok {
			io.arena.CopyWords(f, 0, head)
			io.arena.CopyWords(f, first, dst)
			io.frames.SharedRelease(f)
			return copySection{}, nil
		}
		attempt = -1 // rebound: fault again, optimistically first
	}
}

// copyMore copies words [first, first+len(dst)) of the page copied in section sc
// into dst, as a further piece of that section: it reports whether the page was
// still the version of sc when the copy ended, so that the two copies are one
// image of the page. When it reports false, dst holds nothing of use. The caller
// checks that the range lies in the page, against values that sc validated. A
// section without a version (ok false) has no further piece. It waits for
// nothing and faults nothing.
func (io *frameIO) copyMore(sc copySection, first int, dst []uint64) bool {
	if !io.unchangedSince(sc) {
		return false
	}
	io.arena.CopyWords(sc.frame, first, dst)
	return io.unchangedSince(sc)
}

// noRecordThere reports whether err says that a page of node or relationship records lies far
// past the end of its file. Its place follows from an id, and an id that a caller made up is
// no damage: the page reads as empty, like one just past the end, and holds no record.
func noRecordThere(k pagefile.FileKind, err error) bool {
	return (k == pagefile.FileKindNodes || k == pagefile.FileKindRels) && errors.Is(err, pagecache.ErrPageOutOfRange)
}

// unchangedSince reports whether the page copied in section sc is still bound
// to its frame with every word as copied: the section's version still
// validates ([pagecache.FrameTable.Validate]), and every exclusive latch
// release bumps the version, a rebinding included. False is not a change: the
// caller then compares a new copy. A section without a version (ok false) is
// never reported unchanged.
func (io *frameIO) unchangedSince(sc copySection) bool {
	return sc.ok && io.frames.Validate(sc.frame, sc.version)
}

// stampedBy reports whether the record header whose first word is word of page
// of file k is stamped by the uncommitted transaction stamp.
func (io *frameIO) stampedBy(ctx context.Context, k pagefile.FileKind, page uint64, word int, stamp uint64) (bool, error) {
	var w [1]uint64
	if err := io.copyWords(ctx, k, page, nil, word, w[:]); err != nil {
		return false, err
	}
	return sameWriter(w[0], stamp), nil
}

// sameWriter reports whether the stamps a and b name one uncommitted
// transaction.
func sameWriter(a, b uint64) bool {
	return a >= mvcc.TxIDBase && b >= mvcc.TxIDBase && mvcc.SameTx(a, b)
}

// fault makes page of file k resident through ring r, or through the pager's
// default strategy when r is nil, and returns its frame.
func (io *frameIO) fault(ctx context.Context, r *pagecache.Ring, k pagefile.FileKind, page uint64) (uint32, error) {
	if r != nil {
		return r.Fault(ctx, k, page)
	}
	return io.pager.Fault(ctx, k, page)
}

// latchX makes page of file k resident and returns its frame with the
// exclusive latch held ([pagecache.Pager.LatchExclusive]): the wait gives up
// and faults again when eviction hands the frame to another page, so a caller
// holding other latches never waits on an unrelated page (FINDING 4651).
func (io *frameIO) latchX(ctx context.Context, k pagefile.FileKind, page uint64) (uint32, error) {
	return io.pager.LatchExclusive(ctx, k, page)
}

// latchS makes page of file k resident, through ring r when r is not nil, and
// returns its frame with the shared latch held and the binding checked. Like
// latchX it never waits on a frame that eviction gave to another page.
func (io *frameIO) latchS(ctx context.Context, r *pagecache.Ring, k pagefile.FileKind, page uint64) (uint32, error) {
	b := pagecache.MakeBinding(uint8(k), page)
	for {
		f, err := io.fault(ctx, r, k, page)
		if err != nil {
			return pagecache.UnmappedFrame, err
		}
		ok, err := io.frames.SharedAcquireBound(ctx, f, b)
		if err != nil {
			return pagecache.UnmappedFrame, err
		}
		if ok {
			return f, nil
		}
	}
}

// pin faults page of file k and pins its frame, so it stays resident until
// unpin (3390 C1). A saturated pin count leaves the page unpinned: MaxPins others
// hold it then, and the later latch faults it again if they let go. It returns the pinned frame and whether a pin is held.
func (io *frameIO) pin(ctx context.Context, k pagefile.FileKind, page uint64) (uint32, bool, error) {
	for {
		f, err := io.pager.Fault(ctx, k, page)
		if noRecordThere(k, err) {
			return pagecache.UnmappedFrame, false, nil // the caller finds no record there
		}
		if err != nil {
			return pagecache.UnmappedFrame, false, err
		}
		if !io.frames.Pin(f) {
			return f, false, nil
		}
		if io.frames.Binding(f) == pagecache.MakeBinding(uint8(k), page) {
			return f, true, nil
		}
		io.frames.Unpin(f) // eviction gave the frame to another page
	}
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
