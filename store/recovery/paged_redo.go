package recovery

import (
	"context"
	"encoding/binary"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/internal/pageredo"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Page redo of the paged engine (storage format §14.3, §14.4, §15.7 step 4).
//
// A block is redone on a private copy of its page (internal/pageredo): the copy is built (image
// restored, or ops applied to the frame's current content), given the record's
// LSN, header-validated (§4.4), and only then stored into the frame under its
// exclusive latch, after the frame is marked dirty with the record's start as
// its recLSN. A failure therefore never leaves a half-applied frame that
// eviction could write back. The frame is written with sync/atomic stores
// (Arena.StoreWords, 3392 R1) although no optimistic reader runs before Open
// returns: the frame stays a frame of the shared cache.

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

// redoer applies blocks to pages through the page cache. Its scratch buffers
// are reused for every block. It is owned by the recovery goroutine.
type redoer struct {
	pager  *pagecache.Pager
	frames *pagecache.FrameTable
	arena  *pagecache.Arena
	stats  *PagedStats
	words  [pageWordCount]uint64
	page   [pagefile.PageSize]byte
	// named[k] is one past the highest page of file kind k a block named
	// (0: none); [coverRedone] raises the allocators' extents to it.
	named [pagefile.FileKindUndo + 1]uint64
}

// block redoes one block of the record that starts at pos and ends at lsn.
func (r *redoer) block(ctx context.Context, b wal.BlockView, pos, lsn uint64) error {
	k := pagefile.FileKind(b.FileKind)
	if k.Valid() {
		r.named[k] = max(r.named[k], b.PageNo+1)
	}
	switch {
	case pageredo.Rebuilds(b):
		// The page is rebuilt from nothing before the frame is taken (NewPage zeroes a
		// resident page).
		if err := pageredo.Rebuild(&r.page, b, lsn); err != nil {
			return pagedCorrupt(pos, "redo", err)
		}
		if err := r.install(ctx, k, b.PageNo, pos); err != nil {
			return err
		}
		if b.Flags&wal.BlockImage != 0 {
			r.stats.Images++
		} else {
			r.stats.Inits++
		}
		return nil
	case b.Flags&wal.BlockOps != 0:
		return r.applyBlock(ctx, k, b, pos, lsn)
	}
	// A block reference without image or ops changes nothing.
	return nil
}

// install stores r.page, the complete new content of page pageNo of file k,
// into a frame bound without reading the file (an image or a WILL_INIT
// rebuild: a torn on-disk copy is never read, D13a).
func (r *redoer) install(ctx context.Context, k pagefile.FileKind, pageNo, pos uint64) error {
	f, err := r.pager.NewPage(ctx, k, pageNo)
	if err != nil {
		return fmt.Errorf("recovery: redo record at %d: bind %s page %d: %w", pos, k, pageNo, err)
	}
	defer r.frames.ExclusiveRelease(f)
	r.finish(f, pos)
	return nil
}

// applyBlock faults the page of an op block and applies the ops iff the page
// LSN is below the record's LSN (§15.7 step 4). A page that fails its
// verification fails the fault (Pager fail-stop): no image or init preceded
// it after the redo position, so nothing can repair it.
func (r *redoer) applyBlock(ctx context.Context, k pagefile.FileKind, b wal.BlockView, pos, lsn uint64) error {
	f, err := r.pager.LatchExclusive(ctx, k, b.PageNo)
	if err != nil {
		return fmt.Errorf("recovery: redo record at %d: fault %s page %d: %w", pos, k, b.PageNo, err)
	}
	defer r.frames.ExclusiveRelease(f)
	r.arena.CopyWords(f, 0, r.words[:])
	if r.words[0] >= lsn {
		r.stats.Skipped++
		return nil
	}
	for i, w := range &r.words { // &: ranging over the array would copy 16 KiB
		binary.LittleEndian.PutUint64(r.page[8*i:], w)
	}
	applied, err := pageredo.Apply(&r.page, b, lsn)
	if err != nil {
		return pagedCorrupt(pos, "redo", err)
	}
	if !applied {
		return nil // no operation; the page LSN was compared above
	}
	r.finish(f, pos)
	r.stats.Applied++
	return nil
}

// finish stores r.page, which redo has completed and validated, into frame f, which the
// caller holds exclusively.
func (r *redoer) finish(f uint32, pos uint64) {
	for i := range r.words {
		r.words[i] = binary.LittleEndian.Uint64(r.page[8*i:])
	}
	r.frames.MarkDirty(f, pos)
	r.arena.StoreWords(f, 0, r.words[:])
}
