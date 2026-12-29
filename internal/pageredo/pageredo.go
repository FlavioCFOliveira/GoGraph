// Package pageredo applies the blocks of the write-ahead log to page images (storage format
// §14.3, §14.4).
//
// # Responsibility
//
// It is the one implementation of redo. Recovery (store/recovery) runs it on the frames of the
// page cache, and the offline checker (internal/storecheck) on images of its own, so a store
// that recovery accepts is not called damaged by a check with other rules (rmp #4049). It
// reads and writes no file and knows nothing of the order of the records, of torn pages or of
// transactions: those are the callers' business.
//
// # Concurrency
//
// The functions are pure functions of their arguments: safe for concurrent use on distinct
// pages.
package pageredo

import (
	"encoding/binary"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Header offsets of the common page header (§4.1) and of the B+tree node
// header (§11.1) that redo reads from a page.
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
)

// Rebuilds reports whether block b holds its page whole, as an image or as operations that
// begin with INIT: its redo does not need the page as it was, which may be torn.
func Rebuilds(b wal.BlockView) bool { return b.Flags&(wal.BlockImage|wal.BlockWillInit) != 0 }

// Rebuild makes page the page of block b, for which [Rebuilds] is true, as of the record that
// ends at lsn. On an error the content of page is undefined.
func Rebuild(page *[pagefile.PageSize]byte, b wal.BlockView, lsn uint64) error {
	k := pagefile.FileKind(b.FileKind)
	if b.Flags&wal.BlockImage != 0 {
		if err := b.RestoreImage(page[:]); err != nil {
			return fmt.Errorf("full-page image of %s page %d: %w", k, b.PageNo, err)
		}
		return finish(page, k, b.PageNo, lsn)
	}
	if err := wal.ValidateOps(b.Ops, 0); err != nil {
		return fmt.Errorf("WILL_INIT ops of %s page %d: %w", k, b.PageNo, err)
	}
	clear(page[:])
	if err := applyOps(k, b.PageNo, page, b.Ops, 0); err != nil {
		return fmt.Errorf("WILL_INIT ops of %s page %d: %w", k, b.PageNo, err)
	}
	return finish(page, k, b.PageNo, lsn)
}

// Apply applies the operations of block b, for which [Rebuilds] is false, to page, the page as
// it was, for the record that ends at lsn. It returns false, and leaves the page alone, when
// the page holds the change already or the block has none. On an error the content of page is
// undefined.
func Apply(page *[pagefile.PageSize]byte, b wal.BlockView, lsn uint64) (bool, error) {
	if b.Flags&wal.BlockOps == 0 || binary.LittleEndian.Uint64(page[:]) >= lsn {
		return false, nil
	}
	k := pagefile.FileKind(b.FileKind)
	width := fixedEntryWidth(page)
	if err := wal.ValidateOps(b.Ops, width); err != nil {
		return false, fmt.Errorf("ops of %s page %d: %w", k, b.PageNo, err)
	}
	if err := applyOps(k, b.PageNo, page, b.Ops, width); err != nil {
		return false, fmt.Errorf("ops of %s page %d: %w", k, b.PageNo, err)
	}
	return true, finish(page, k, b.PageNo, lsn)
}

// finish sets the LSN of the record on page and validates the header.
func finish(page *[pagefile.PageSize]byte, k pagefile.FileKind, pageNo, lsn uint64) error {
	binary.LittleEndian.PutUint64(page[:], lsn)
	h, err := pagefile.DecodeHeader(page[:])
	if err == nil {
		err = h.Validate(k, pageNo)
	}
	if err != nil {
		return fmt.Errorf("%s page %d after redo: %w", k, pageNo, err)
	}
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
		case wal.OpInit:
			return applyInit(k, pageNo, page, op)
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
