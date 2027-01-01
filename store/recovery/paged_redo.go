package recovery

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/internal/pageredo"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Page redo of the paged engine (storage format §14.3, §14.4, §15.7 step 4).
//
// A block is redone in the frame of its page (internal/pageredo), under the exclusive latch of the
// frame: an image or a WILL_INIT block builds the page there, any other block changes only the bytes that
// its operations name. The page then gets the record's LSN, its header is validated (§4.4), and the
// frame is marked dirty with the record's start as its recLSN.
//
// # A failed block is never written back
//
// The evictor runs during redo and may write any frame that is dirty and not latched. An operation can
// fail after others of its block have changed the page, and the frame can be dirty from an earlier record. So
// a block that fails, or panics, fail-stops the Pager while its latch is still held
// ([redoer.redo]). A write-back copies a page under the shared latch, which it gets only after that, and asks
// the Pager for a failure between the copy and the write ([pagecache.Pager.WriteBack]): no copy of the
// page as the failed block left it reaches a file. A copy that was taken before the latch
// holds the page as it was. Nothing else writes a page: recovery has failed, so no checkpoint runs, and
// the pages stay as the next recovery needs them.
//
// # Plain writes
//
// The frame is written as bytes, which [pagecache.Arena.Frame] allows for a bound frame only when no
// optimistic reader can be inside. Recovery is that case: the goroutine that redoes is the only one that
// reads pages before Open returns, but for the write-backs, which take the shared latch. Whoever reads the
// frame later begins after the release of the latch. A host whose words are not little-endian uses a copy of the
// page instead ([redoer.scratch]).

// Header offsets of the common page header (§4.1) and of the B+tree node
// header (§11.1) that redo reads from a page copy.
const (
	offPageType   = 12
	offFmtVersion = 13
	offOwner      = 16
	offLower      = 24
	offUpper      = 26
	offItemCount  = 28
	offReserved   = 30
	offBTLayout   = 49
	offBTEntryW   = 54
	btLayoutFixed = 1
	pageWordCount = pagefile.PageSize / 8
)

// hostLittleEndian reports whether the memory of a frame holds its words as the bytes of the page.
var hostLittleEndian = binary.NativeEndian.Uint16([]byte{1, 0}) == 1

// redoer applies blocks to pages through the page cache. It is owned by the recovery goroutine.
type redoer struct {
	pager  *pagecache.Pager
	frames *pagecache.FrameTable
	arena  *pagecache.Arena
	stats  *PagedStats
	// copies makes every block go through a copy of its page, as a host needs that is not
	// little-endian; scratch is that copy, made at the first block.
	copies  bool
	scratch *pageCopy
	// named[k] is one past the highest page of file kind k a block named
	// (0: none); [coverRedone] raises the allocators' extents to it.
	named [pagefile.FileKindUndo + 1]uint64
}

// pageCopy is a page as words of a frame and as bytes.
type pageCopy struct {
	words [pageWordCount]uint64
	page  [pagefile.PageSize]byte
}

// block redoes one block of the record that starts at pos and ends at lsn.
//
// An image or a WILL_INIT block binds its page without reading the file: a torn on-disk copy is
// never read (D13a). Any other block faults the page and applies its ops iff the page LSN is below
// the record's LSN (§15.7 step 4). A page that fails its verification fails the fault (Pager
// fail-stop): no image or init preceded it after the redo position, so nothing can repair it.
func (r *redoer) block(ctx context.Context, b wal.BlockView, pos, lsn uint64) error {
	k := pagefile.FileKind(b.FileKind)
	if k.Valid() {
		r.named[k] = max(r.named[k], b.PageNo+1)
	}
	var (
		f    uint32
		err  error
		what = "fault"
	)
	switch {
	case pageredo.Rebuilds(b):
		what = "bind"
		f, err = r.pager.NewPage(ctx, k, b.PageNo)
	case b.Flags&wal.BlockOps != 0:
		f, err = r.pager.LatchExclusive(ctx, k, b.PageNo)
	default:
		return nil // a block reference without image or ops changes nothing
	}
	if err != nil {
		return fmt.Errorf("recovery: redo record at %d: %s %s page %d: %w", pos, what, k, b.PageNo, err)
	}
	defer r.frames.ExclusiveRelease(f)
	changed, err := r.redo(f, b, pos, lsn)
	switch {
	case err != nil:
		return pagedCorrupt(pos, "redo", err)
	case !changed:
		r.stats.Skipped++
	case b.Flags&wal.BlockImage != 0:
		r.stats.Images++
	case b.Flags&wal.BlockWillInit != 0:
		r.stats.Inits++
	default:
		r.stats.Applied++
	}
	return nil
}

// redo changes frame f, which the caller holds exclusively, by block b. It reports false when the page
// holds the change already. When it does not return in the regular way, the Pager has failed before the
// caller can release the latch, so that the frame is never written back.
func (r *redoer) redo(f uint32, b wal.BlockView, pos, lsn uint64) (changed bool, err error) {
	done := false
	defer func() {
		if !done {
			cause := err
			if cause == nil {
				cause = errRedoPanic
			}
			_ = r.pager.Fail(pagedCorrupt(pos, "redo", cause)) // err is what recovery reports
		}
	}()
	page := r.load(f)
	if pageredo.Rebuilds(b) {
		changed, err = true, pageredo.Rebuild(page, b, lsn)
	} else {
		changed, err = pageredo.Apply(page, b, lsn)
	}
	if err != nil {
		return false, err
	}
	if changed {
		r.store(f)
		r.frames.MarkDirty(f, pos)
	}
	done = true
	return changed, nil
}

// errRedoPanic is why the Pager fails when the redo of a block panics.
var errRedoPanic = errors.New("the redo of a block did not end")

// load returns the page in frame f: the frame itself, or a copy that [redoer.store] writes back to it.
func (r *redoer) load(f uint32) *[pagefile.PageSize]byte {
	if !r.copies {
		return (*[pagefile.PageSize]byte)(r.arena.Frame(f))
	}
	if r.scratch == nil {
		r.scratch = new(pageCopy)
	}
	r.arena.CopyWords(f, 0, r.scratch.words[:])
	for i, w := range &r.scratch.words { // &: ranging over the array would copy 16 KiB
		binary.LittleEndian.PutUint64(r.scratch.page[8*i:], w)
	}
	return &r.scratch.page
}

// store writes the page that [redoer.load] returned for f to the frame, when that was a copy.
func (r *redoer) store(f uint32) {
	if !r.copies {
		return
	}
	for i := range r.scratch.words {
		r.scratch.words[i] = binary.LittleEndian.Uint64(r.scratch.page[8*i:])
	}
	r.arena.StoreWords(f, 0, r.scratch.words[:])
}
