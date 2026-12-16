package recovery

import (
	"context"
	"encoding/binary"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Page redo of the paged engine (storage format §14.3, §14.4, §15.7 step 4).
//
// A block is redone on a private copy of its page: the copy is built (image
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
	case b.Flags&wal.BlockImage != 0:
		if err := b.RestoreImage(r.page[:]); err != nil {
			return pagedCorrupt(pos, fmt.Sprintf("full-page image of %s page %d", k, b.PageNo), err)
		}
		if err := r.install(ctx, k, b.PageNo, pos, lsn); err != nil {
			return err
		}
		r.stats.Images++
		return nil
	case b.Flags&wal.BlockWillInit != 0:
		// The page is rebuilt from nothing: validate and apply the whole
		// stream before the frame is taken (NewPage zeroes a resident page).
		if err := wal.ValidateOps(b.Ops, 0); err != nil {
			return pagedCorrupt(pos, fmt.Sprintf("WILL_INIT ops of %s page %d", k, b.PageNo), err)
		}
		clear(r.page[:])
		if err := applyOps(k, b.PageNo, &r.page, b.Ops, 0); err != nil {
			return pagedCorrupt(pos, fmt.Sprintf("WILL_INIT ops of %s page %d", k, b.PageNo), err)
		}
		if err := r.install(ctx, k, b.PageNo, pos, lsn); err != nil {
			return err
		}
		r.stats.Inits++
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
func (r *redoer) install(ctx context.Context, k pagefile.FileKind, pageNo, pos, lsn uint64) error {
	f, err := r.pager.NewPage(ctx, k, pageNo)
	if err != nil {
		return fmt.Errorf("recovery: redo record at %d: bind %s page %d: %w", pos, k, pageNo, err)
	}
	return r.finish(f, k, pageNo, pos, lsn)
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
	r.arena.CopyWords(f, 0, r.words[:])
	if r.words[0] >= lsn {
		r.frames.ExclusiveRelease(f)
		r.stats.Skipped++
		return nil
	}
	for i, w := range &r.words { // &: ranging over the array would copy 16 KiB
		binary.LittleEndian.PutUint64(r.page[8*i:], w)
	}
	width := fixedEntryWidth(&r.page)
	if err := wal.ValidateOps(b.Ops, width); err != nil {
		r.frames.ExclusiveRelease(f)
		return pagedCorrupt(pos, fmt.Sprintf("ops of %s page %d", k, b.PageNo), err)
	}
	if err := applyOps(k, b.PageNo, &r.page, b.Ops, width); err != nil {
		r.frames.ExclusiveRelease(f)
		return pagedCorrupt(pos, fmt.Sprintf("ops of %s page %d", k, b.PageNo), err)
	}
	if err := r.finish(f, k, b.PageNo, pos, lsn); err != nil {
		return err
	}
	r.stats.Applied++
	return nil
}

// finish sets the record's LSN on r.page, validates its header, and stores it
// into frame f, which the caller holds exclusively; it releases f.
func (r *redoer) finish(f uint32, k pagefile.FileKind, pageNo, pos, lsn uint64) error {
	binary.LittleEndian.PutUint64(r.page[0:], lsn)
	for i := range r.words {
		r.words[i] = binary.LittleEndian.Uint64(r.page[8*i:])
	}
	h := pagefile.HeaderFromWords([4]uint64{r.words[0], r.words[1], r.words[2], r.words[3]})
	if err := h.Validate(k, pageNo); err != nil {
		r.frames.ExclusiveRelease(f)
		return pagedCorrupt(pos, fmt.Sprintf("%s page %d after redo", k, pageNo), err)
	}
	r.frames.MarkDirty(f, pos)
	r.arena.StoreWords(f, 0, r.words[:])
	r.frames.ExclusiveRelease(f)
	return nil
}

// fixedEntryWidth returns the FIXED entry width of a B+tree page (§11.1), or 0
// for any other page: the width wal.ValidateOps and wal.OpCursor need for the
// FIXED ops of a block that does not start with INIT.
func fixedEntryWidth(page *[pagefile.PageSize]byte) uint16 {
	switch pagefile.PageType(page[offPageType]) {
	case pagefile.PageTypeBTreeLeaf, pagefile.PageTypeBTreeInternal:
		if page[offBTLayout] == btLayoutFixed {
			return binary.LittleEndian.Uint16(page[offBTEntryW:])
		}
	}
	return 0
}

// applyOps applies a validated op stream to page, page pageNo of file k, whose
// FIXED entry width is width. The page type in force selects the applier and
// an INIT op changes it. An op on a page that is still all zero and not
// initialised by the stream is corruption: the first change of every page
// after the redo position is an image or an INIT (§15.2).
func applyOps(k pagefile.FileKind, pageNo uint64, page *[pagefile.PageSize]byte, ops []byte, width uint16) error {
	typ := pagefile.PageType(page[offPageType])
	c := wal.NewOpCursor(ops, width)
	for {
		op, ok, err := c.Next()
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if op.Code == wal.OpInit {
			typ = pagefile.PageType(op.PageType)
		} else if typ == pagefile.PageTypeNone {
			return redoCorrupt(k, pageNo, "op on a page that was never initialised")
		}
		if err := applyOp(k, pageNo, typ, page, op); err != nil {
			return err
		}
	}
}

// applyOp applies one op to page, of page type typ, with the semantics of the
// live write path that logged it (§14.4): B+tree and root-directory pages
// through btree.ApplyOp, dynamic pages through record.ApplyDynamicOp, every
// other page type through the generic appliers below, each accepting only the
// ops its type is written with.
func applyOp(k pagefile.FileKind, pageNo uint64, typ pagefile.PageType, page *[pagefile.PageSize]byte, op wal.Op) error {
	switch typ {
	case pagefile.PageTypeBTreeLeaf, pagefile.PageTypeBTreeInternal, pagefile.PageTypeRootDirectory:
		return btree.ApplyOp(k, pageNo, page, op)
	case pagefile.PageTypeDynamic:
		return record.ApplyDynamicOp(pageNo, page, op)
	case pagefile.PageTypeSpaceMap:
		switch op.Code {
		case wal.OpInit:
			return applyInit(k, pageNo, page, op)
		case wal.OpMapSet:
			return applyMapSet(k, pageNo, page, op)
		}
	case pagefile.PageTypeMeta:
		if op.Code == wal.OpMetaSet {
			return applyMetaSet(k, pageNo, page, op)
		}
	case pagefile.PageTypeNodeRecords, pagefile.PageTypeRelRecords:
		switch op.Code {
		case wal.OpPut:
			return applyPut(k, pageNo, page, op)
		case wal.OpZero:
			return applyZero(k, pageNo, page, op)
		}
	case pagefile.PageTypeOverflow:
		switch op.Code {
		case wal.OpInit:
			return applyInit(k, pageNo, page, op)
		case wal.OpHdr:
			return applyHdr(k, pageNo, page, op)
		case wal.OpPut:
			return applyPut(k, pageNo, page, op)
		case wal.OpZero:
			return applyZero(k, pageNo, page, op)
		}
	case pagefile.PageTypeUndo:
		switch op.Code {
		case wal.OpInit:
			return applyInit(k, pageNo, page, op)
		case wal.OpHdr:
			return applyHdr(k, pageNo, page, op)
		case wal.OpAppend:
			return applyAppend(k, pageNo, page, op)
		case wal.OpPut:
			return applyPut(k, pageNo, page, op)
		case wal.OpZero:
			return applyZero(k, pageNo, page, op)
		}
	case pagefile.PageTypeUndoDirectory:
		switch op.Code {
		case wal.OpInit:
			return applyInit(k, pageNo, page, op)
		case wal.OpPut:
			return applyPut(k, pageNo, page, op)
		case wal.OpZero:
			return applyZero(k, pageNo, page, op)
		}
	}
	return redoCorrupt(k, pageNo, "op not applicable to the page type")
}

// applyInit is INIT on a page type without a B+tree layout: the page is
// zeroed, then pageType, formatVersion, owner and the header bytes from offset
// 32 are written; lower, upper and itemCount stay 0 until an HDR op sets them
// (§14.4; undo and overflow writers log INIT then HDR).
func applyInit(k pagefile.FileKind, pageNo uint64, page *[pagefile.PageSize]byte, op wal.Op) error {
	if len(op.Data) > pagefile.PageSize-pagefile.PageHeaderBytes {
		return redoCorrupt(k, pageNo, "INIT header bytes overrun the page")
	}
	clear(page[:])
	page[offPageType] = op.PageType
	page[offFmtVersion] = pagefile.PageFormatVersion
	binary.LittleEndian.PutUint64(page[offOwner:], op.Owner)
	copy(page[pagefile.PageHeaderBytes:], op.Data)
	return nil
}

// applyPut is PUT: bytes at an offset inside the page body.
func applyPut(k pagefile.FileKind, pageNo uint64, page *[pagefile.PageSize]byte, op wal.Op) error {
	off := int(op.Offset)
	if off < pagefile.PageHeaderBytes || len(op.Data) > pagefile.PageSize-off {
		return redoCorrupt(k, pageNo, "PUT outside the page body")
	}
	copy(page[off:], op.Data)
	return nil
}

// applyZero is ZERO: a byte range inside the page body is cleared.
func applyZero(k pagefile.FileKind, pageNo uint64, page *[pagefile.PageSize]byte, op wal.Op) error {
	off, n := int(op.Offset), int(op.Length)
	if off < pagefile.PageHeaderBytes || n > pagefile.PageSize-off {
		return redoCorrupt(k, pageNo, "ZERO outside the page body")
	}
	clear(page[off : off+n])
	return nil
}

// applyHdr is HDR: the common header's lower, upper and itemCount.
func applyHdr(k pagefile.FileKind, pageNo uint64, page *[pagefile.PageSize]byte, op wal.Op) error {
	if op.Lower > op.Upper || int(op.Upper) > pagefile.PageSize {
		return redoCorrupt(k, pageNo, "HDR bounds out of range")
	}
	binary.LittleEndian.PutUint16(page[offLower:], op.Lower)
	binary.LittleEndian.PutUint16(page[offUpper:], op.Upper)
	binary.LittleEndian.PutUint16(page[offItemCount:], op.ItemCount)
	return nil
}

// applyAppend is APPEND on an undo page (§13.1, §14.4): the record is written
// at lower, lower advances by its length and itemCount by one, with upper =
// PageSize — exactly the header word the undo store's live append stores.
func applyAppend(k pagefile.FileKind, pageNo uint64, page *[pagefile.PageSize]byte, op wal.Op) error {
	lower := int(binary.LittleEndian.Uint16(page[offLower:]))
	upper := int(binary.LittleEndian.Uint16(page[offUpper:]))
	items := binary.LittleEndian.Uint16(page[offItemCount:])
	n := len(op.Data)
	switch {
	case upper != pagefile.PageSize || lower < undo.PageHeaderBytes || lower%8 != 0:
		return redoCorrupt(k, pageNo, "APPEND on an undo page with an invalid free offset")
	case n > upper-lower:
		return redoCorrupt(k, pageNo, "APPEND overruns the undo page")
	case items == ^uint16(0):
		return redoCorrupt(k, pageNo, "APPEND overflows the undo page item count")
	}
	copy(page[lower:], op.Data)
	binary.LittleEndian.PutUint16(page[offLower:], uint16(lower+n)) //nolint:gosec // G115: lower+n <= upper == PageSize, checked above
	binary.LittleEndian.PutUint16(page[offUpper:], pagefile.PageSize)
	binary.LittleEndian.PutUint16(page[offItemCount:], items+1)
	binary.LittleEndian.PutUint16(page[offReserved:], 0)
	return nil
}

// applyMapSet is MAP_SET: one page's 2-bit space-map code, 0–3 (3 RETIRED,
// storage format amendment D542).
func applyMapSet(k pagefile.FileKind, pageNo uint64, page *[pagefile.PageSize]byte, op wal.Op) error {
	word, shift, ok := pagefile.SpaceMapField(op.PageInGroup)
	if !ok || op.MapCode > uint8(pagefile.SpaceRetired) {
		return redoCorrupt(k, pageNo, "MAP_SET field or code out of range")
	}
	w := binary.LittleEndian.Uint64(page[8*word:])
	binary.LittleEndian.PutUint64(page[8*word:], pagefile.WithSpaceCode(w, shift, pagefile.SpaceCode(op.MapCode)))
	return nil
}

// applyMetaSet is META_SET: one u64 meta slot (§5.2).
func applyMetaSet(k pagefile.FileKind, pageNo uint64, page *[pagefile.PageSize]byte, op wal.Op) error {
	word, ok := pagefile.MetaSlotWord(int(op.Slot))
	if !ok {
		return redoCorrupt(k, pageNo, "META_SET slot out of range")
	}
	binary.LittleEndian.PutUint64(page[8*word:], op.Value)
	return nil
}

// redoCorrupt returns the corruption error of an op that does not apply.
func redoCorrupt(k pagefile.FileKind, pageNo uint64, reason string) error {
	return &pagefile.CorruptError{Reason: reason, Page: pageNo, File: k}
}
