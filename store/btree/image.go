package btree

import (
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// This file is the canonical semantics of every op a B+tree or root-directory
// page is changed by (docs/storage-format-v1.md §11, §14.4). The live write
// path applies the same functions to a private image of the page, or of the
// ranges that one change of an entry touches ([pageEdit]), that redo
// applies through [ApplyOp], so a page rebuilt by redo is byte-identical to
// the page the writer published, SLOTTED compaction included (§11.3:
// "Compaction is a deterministic part of the op, so redo reproduces it").
//
// Every function checks its operands against the page geometry before it
// writes, so a failed check leaves the image unchanged, and reports the byte
// range [lo, hi) it changed.

var le = binary.LittleEndian

// Byte offsets of header fields (§4.1, §11.1).
const (
	offType       = 12
	offFmtVersion = 13
	offOwner      = 16
	offLower      = 24
	offUpper      = 26
	offCount      = 28
	offLevel      = 48
	offLayout     = 49
	offEntryWidth = 54
)

// opErr returns the error of an op that does not apply to the image.
func opErr(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalidOp}, args...)...)
}

// span is a changed byte range [lo, hi) of an image; the zero value is empty.
type span struct{ lo, hi int }

// add widens s to cover [lo, hi).
func (s *span) add(lo, hi int) {
	if lo >= hi {
		return
	}
	if s.lo == s.hi {
		s.lo, s.hi = lo, hi
		return
	}
	s.lo, s.hi = min(s.lo, lo), max(s.hi, hi)
}

// holeOf returns lower, upper and itemCount of img.
func holeOf(img *[PageSize]byte) (lower, upper, count int) {
	return int(le.Uint16(img[offLower:])), int(le.Uint16(img[offUpper:])), int(le.Uint16(img[offCount:]))
}

// setHole stores lower, upper and itemCount into img.
func setHole(img *[PageSize]byte, lower, upper, count int) {
	le.PutUint16(img[offLower:], uint16(lower)) //nolint:gosec // G115: callers bound lower, upper <= PageSize and count by capacity
	le.PutUint16(img[offUpper:], uint16(upper)) //nolint:gosec // G115: idem
	le.PutUint16(img[offCount:], uint16(count)) //nolint:gosec // G115: idem
}

// isBTreeType reports whether t is a B+tree page type.
func isBTreeType(t pagefile.PageType) bool {
	return t == pagefile.PageTypeBTreeLeaf || t == pagefile.PageTypeBTreeInternal
}

// applyInit is INIT: the page is zeroed, then pageType, formatVersion, owner
// and hdr (the bytes from offset 32) are written; a B+tree page gets the empty
// hole [64, PageSize) and every other type lower = upper = 0.
func applyInit(img *[PageSize]byte, typ pagefile.PageType, owner uint64, hdr []byte) (span, error) {
	switch typ {
	case pagefile.PageTypeBTreeLeaf, pagefile.PageTypeBTreeInternal, pagefile.PageTypeRootDirectory, pagefile.PageTypeSpaceMap:
	default:
		return span{}, opErr("INIT of page type %d", typ)
	}
	if len(hdr) > PageSize-pagefile.PageHeaderBytes {
		return span{}, opErr("INIT header of %d bytes", len(hdr))
	}
	clear(img[:])
	img[offType] = uint8(typ)
	img[offFmtVersion] = pageFormatVersion
	le.PutUint64(img[offOwner:], owner)
	copy(img[pagefile.PageHeaderBytes:], hdr)
	if isBTreeType(typ) {
		setHole(img, HeaderBytes, PageSize, 0)
	}
	return span{0, PageSize}, nil
}

// applyPut is PUT: data is written at off (>= 32).
func applyPut(img *[PageSize]byte, off int, data []byte) (span, error) {
	if off < pagefile.PageHeaderBytes || len(data) > PageSize-off {
		return span{}, opErr("PUT [%d, +%d)", off, len(data))
	}
	copy(img[off:], data)
	return span{off, off + len(data)}, nil
}

// applyZero is ZERO: n bytes at off (>= 32) are zeroed.
func applyZero(img *[PageSize]byte, off, n int) (span, error) {
	if off < pagefile.PageHeaderBytes || n > PageSize-off {
		return span{}, opErr("ZERO [%d, +%d)", off, n)
	}
	clear(img[off : off+n])
	return span{off, off + n}, nil
}

// applyHdr is HDR: lower, upper and itemCount are set.
func applyHdr(img *[PageSize]byte, lower, upper, count int) (span, error) {
	if lower > upper || upper > PageSize {
		return span{}, opErr("HDR lower %d upper %d", lower, upper)
	}
	setHole(img, lower, upper, count)
	return span{offLower, offCount + 2}, nil
}

// layoutOfImage checks that img is a B+tree page of layout want and returns
// its item count, lower and upper.
func layoutOfImage(img *[PageSize]byte, want Layout) (count, lower, upper int, err error) {
	if !isBTreeType(pagefile.PageType(img[offType])) || Layout(img[offLayout]) != want {
		return 0, 0, 0, opErr("layout %d op on page type %d layout %d", want, img[offType], img[offLayout])
	}
	lower, upper, count = holeOf(img)
	if lower < HeaderBytes || lower > upper || upper > PageSize {
		return 0, 0, 0, opErr("hole [%d, %d)", lower, upper)
	}
	// A SLOTTED page's slot array is exactly [64, lower): the appliers index
	// slots up to count, so a count the array cannot hold (a damaged page
	// read from disk) must be refused here, before any slot is read
	// (§1.4 rule 7; conforms states the same invariant for readers).
	if want == LayoutSlotted && (count > maxSlotted || lower != pad8(HeaderBytes+2*count)) {
		return 0, 0, 0, opErr("SLOTTED count %d with lower %d", count, lower)
	}
	return count, lower, upper, nil
}

// ---- SLOTTED ----

// slotAt returns the entry offset of slot i.
func slotAt(img *[PageSize]byte, i int) int { return int(le.Uint16(img[HeaderBytes+2*i:])) }

// imgEntrySize decodes and checks the SLOTTED entry at off: 8-aligned, at or
// above upper, inside the page and at most MaxEntryBytes.
func imgEntrySize(img *[PageSize]byte, off, upper int) (int, error) {
	if off%8 != 0 || off < upper || off > PageSize-entryHeaderBytes {
		return 0, opErr("entry offset %d", off)
	}
	h := le.Uint64(img[off:])
	size := slottedEntrySize(int(lo16(h)), int(lo16(h>>16)))
	if size > MaxEntryBytes || size > PageSize-off {
		return 0, opErr("entry at %d of %d bytes", off, size)
	}
	return size, nil
}

// checkEntry checks the bytes of a SLOTTED entry to store: 8-aligned, at most
// MaxEntryBytes, a key of at least one byte (§11.4) and its header consistent
// with its length.
func checkEntry(entry []byte) error {
	n := len(entry)
	if n < entryHeaderBytes || n%8 != 0 || n > MaxEntryBytes {
		return opErr("entry of %d bytes", n)
	}
	h := le.Uint64(entry)
	if lo16(h) == 0 {
		return opErr("entry with an empty key")
	}
	if slottedEntrySize(int(lo16(h)), int(lo16(h>>16))) != n || EntryFlags(lo16(h>>32))&^entryFlagsMask != 0 || h>>48 != 0 {
		return opErr("entry header does not match its %d bytes", n)
	}
	return nil
}

// slottedLive returns the total size of the live entries of a SLOTTED image.
func slottedLive(img *[PageSize]byte, count, upper int) (int, error) {
	live := 0
	for i := range count {
		size, err := imgEntrySize(img, slotAt(img, i), upper)
		if err != nil {
			return 0, err
		}
		live += size
	}
	return live, nil
}

// compactSlotted rewrites the live entries packed from PageSize downward in
// slot order and zeroes the hole (§11.3).
func compactSlotted(img *[PageSize]byte) (span, error) {
	count, lower, upper, err := layoutOfImage(img, LayoutSlotted)
	if err != nil {
		return span{}, err
	}
	var tmp [PageSize]byte
	top := PageSize
	for i := range count {
		off := slotAt(img, i)
		size, err := imgEntrySize(img, off, upper)
		if err != nil {
			return span{}, err
		}
		if size > top-lower {
			return span{}, opErr("compaction overflow")
		}
		top -= size
		copy(tmp[top:top+size], img[off:off+size])
		le.PutUint16(img[HeaderBytes+2*i:], uint16(top)) //nolint:gosec // G115: top < PageSize
	}
	clear(img[lower:top])
	copy(img[top:], tmp[top:])
	setHole(img, lower, top, count)
	return span{offLower, PageSize}, nil
}

// applySlotInsert is SLOT_INSERT: entry is placed below upper (compacting
// first when it does not fit the hole but fits after compaction) and its
// offset inserted at slot index.
func applySlotInsert(img *[PageSize]byte, index int, entry []byte) (span, error) {
	count, _, upper, err := layoutOfImage(img, LayoutSlotted)
	if err != nil {
		return span{}, err
	}
	if err := checkEntry(entry); err != nil {
		return span{}, err
	}
	if index > count || count+1 > maxSlotted {
		return span{}, opErr("SLOT_INSERT index %d of %d", index, count)
	}
	e := len(entry)
	newLower := pad8(HeaderBytes + 2*(count+1))
	var s span
	if newLower > upper-e {
		live, err := slottedLive(img, count, upper)
		if err != nil {
			return span{}, err
		}
		if newLower > PageSize-live-e {
			return span{}, opErr("SLOT_INSERT of %d bytes does not fit", e)
		}
		cs, err := compactSlotted(img)
		if err != nil {
			return span{}, err
		}
		s = cs
		_, upper, _ = holeOf(img)
	}
	upper -= e
	copy(img[upper:], entry)
	base := HeaderBytes + 2*index
	copy(img[base+2:HeaderBytes+2*(count+1)], img[base:HeaderBytes+2*count])
	le.PutUint16(img[base:], uint16(upper)) //nolint:gosec // G115: upper < PageSize
	setHole(img, newLower, upper, count+1)
	s.add(offLower, offCount+2)
	s.add(base, newLower)
	s.add(upper, upper+e)
	return s, nil
}

// applySlotDelete is SLOT_DELETE: slot index is removed; its entry becomes
// dead space until compaction.
func applySlotDelete(img *[PageSize]byte, index int) (span, error) {
	count, lower, upper, err := layoutOfImage(img, LayoutSlotted)
	if err != nil {
		return span{}, err
	}
	if index >= count {
		return span{}, opErr("SLOT_DELETE index %d of %d", index, count)
	}
	base := HeaderBytes + 2*index
	end := HeaderBytes + 2*count
	copy(img[base:end-2], img[base+2:end])
	newLower := pad8(HeaderBytes + 2*(count-1))
	clear(img[end-2 : lower])
	setHole(img, newLower, upper, count-1)
	s := span{offLower, offCount + 2}
	s.add(base, lower)
	return s, nil
}

// applySlotReplace is SLOT_REPLACE: an entry of the same size is overwritten
// in place; otherwise the op is SLOT_DELETE then SLOT_INSERT at index.
func applySlotReplace(img *[PageSize]byte, index int, entry []byte) (span, error) {
	count, _, upper, err := layoutOfImage(img, LayoutSlotted)
	if err != nil {
		return span{}, err
	}
	if err := checkEntry(entry); err != nil {
		return span{}, err
	}
	if index >= count {
		return span{}, opErr("SLOT_REPLACE index %d of %d", index, count)
	}
	off := slotAt(img, index)
	size, err := imgEntrySize(img, off, upper)
	if err != nil {
		return span{}, err
	}
	if size == len(entry) {
		copy(img[off:], entry)
		return span{off, off + size}, nil
	}
	// Check that the insert will fit before deleting, so a failure leaves the
	// image unchanged.
	live, err := slottedLive(img, count, upper)
	if err != nil {
		return span{}, err
	}
	if pad8(HeaderBytes+2*count) > PageSize-(live-size)-len(entry) {
		return span{}, opErr("SLOT_REPLACE of %d bytes does not fit", len(entry))
	}
	s, err := applySlotDelete(img, index)
	if err != nil {
		return span{}, err
	}
	s2, err := applySlotInsert(img, index, entry)
	if err != nil {
		return span{}, err
	}
	s.add(s2.lo, s2.hi)
	return s, nil
}

// applySlotTruncate is SLOT_TRUNCATE: slots from index from on are removed;
// their entries become dead space.
func applySlotTruncate(img *[PageSize]byte, from int) (span, error) {
	count, lower, upper, err := layoutOfImage(img, LayoutSlotted)
	if err != nil {
		return span{}, err
	}
	if from > count {
		return span{}, opErr("SLOT_TRUNCATE from %d of %d", from, count)
	}
	start := HeaderBytes + 2*from
	clear(img[start:lower])
	setHole(img, pad8(start), upper, from)
	s := span{offLower, offCount + 2}
	s.add(start, lower)
	return s, nil
}

// ---- FIXED ----

// fixedGeom returns count, entry width and capacity of a FIXED image.
func fixedGeom(img *[PageSize]byte) (count, w, capacity int, err error) {
	count, lower, upper, err := layoutOfImage(img, LayoutFixed)
	if err != nil {
		return 0, 0, 0, err
	}
	w = int(le.Uint16(img[offEntryWidth:]))
	if w == 0 || w%8 != 0 || w > bodyBytes/4 {
		return 0, 0, 0, opErr("FIXED entry width %d", w)
	}
	capacity = bodyBytes / w
	if count > capacity || lower != HeaderBytes+count*w || upper != PageSize {
		return 0, 0, 0, opErr("FIXED geometry count %d lower %d upper %d", count, lower, upper)
	}
	return count, w, capacity, nil
}

// setFixedCount stores count and the FIXED hole of count entries of width w.
func setFixedCount(img *[PageSize]byte, count, w int) {
	setHole(img, HeaderBytes+count*w, PageSize, count)
}

// applyFixedInsert is FIXED_INSERT: entry is inserted at index.
func applyFixedInsert(img *[PageSize]byte, index int, entry []byte) (span, error) {
	count, w, capacity, err := fixedGeom(img)
	if err != nil {
		return span{}, err
	}
	if len(entry) != w || index > count || count+1 > capacity {
		return span{}, opErr("FIXED_INSERT index %d of %d, %d bytes", index, count, len(entry))
	}
	at := HeaderBytes + index*w
	end := HeaderBytes + count*w
	copy(img[at+w:end+w], img[at:end])
	copy(img[at:], entry)
	setFixedCount(img, count+1, w)
	s := span{offLower, offCount + 2}
	s.add(at, end+w)
	return s, nil
}

// applyFixedDelete is FIXED_DELETE: the entry at index is removed.
func applyFixedDelete(img *[PageSize]byte, index int) (span, error) {
	count, w, _, err := fixedGeom(img)
	if err != nil {
		return span{}, err
	}
	if index >= count {
		return span{}, opErr("FIXED_DELETE index %d of %d", index, count)
	}
	at := HeaderBytes + index*w
	end := HeaderBytes + count*w
	copy(img[at:end-w], img[at+w:end])
	clear(img[end-w : end])
	setFixedCount(img, count-1, w)
	s := span{offLower, offCount + 2}
	s.add(at, end)
	return s, nil
}

// applyFixedPut is FIXED_PUT: data is written at offInEntry inside entry index.
func applyFixedPut(img *[PageSize]byte, index, offInEntry int, data []byte) (span, error) {
	count, w, _, err := fixedGeom(img)
	if err != nil {
		return span{}, err
	}
	if index >= count || offInEntry > w || len(data) > w-offInEntry {
		return span{}, opErr("FIXED_PUT index %d [%d, +%d)", index, offInEntry, len(data))
	}
	at := HeaderBytes + index*w + offInEntry
	copy(img[at:], data)
	return span{at, at + len(data)}, nil
}

// applyFixedTruncate is FIXED_TRUNCATE: entries from index from on are removed.
func applyFixedTruncate(img *[PageSize]byte, from int) (span, error) {
	count, w, _, err := fixedGeom(img)
	if err != nil {
		return span{}, err
	}
	if from > count {
		return span{}, opErr("FIXED_TRUNCATE from %d of %d", from, count)
	}
	at := HeaderBytes + from*w
	end := HeaderBytes + count*w
	clear(img[at:end])
	setFixedCount(img, from, w)
	s := span{offLower, offCount + 2}
	s.add(at, end)
	return s, nil
}

// applyFixedAppend is FIXED_APPEND: n entries are appended.
func applyFixedAppend(img *[PageSize]byte, n int, entries []byte) (span, error) {
	count, w, capacity, err := fixedGeom(img)
	if err != nil {
		return span{}, err
	}
	if n <= 0 || len(entries) != n*w || n > capacity-count {
		return span{}, opErr("FIXED_APPEND of %d entries in %d bytes", n, len(entries))
	}
	at := HeaderBytes + count*w
	copy(img[at:], entries)
	setFixedCount(img, count+n, w)
	s := span{offLower, offCount + 2}
	s.add(at, at+len(entries))
	return s, nil
}

// ApplyOp applies op to page, the image of a B+tree page (BTREE_LEAF or
// BTREE_INTERNAL), a ROOT_DIRECTORY page or, for INIT only, a SPACE_MAP page
// of data file k, page number pageNo. It is the redo of every op this package
// logs and has exactly the semantics the live write path applies (§11, §14.4):
//
//   - INIT zeroes the page, writes pageType, formatVersion 1, owner and the
//     header bytes from offset 32; a B+tree page gets lower 64, upper
//     PageSize, itemCount 0;
//   - PUT, ZERO and HDR write their bytes or fields;
//   - SLOT_INSERT compacts the page first when the entry does not fit the
//     hole but fits after compaction; SLOT_DELETE and SLOT_TRUNCATE leave the
//     removed entries as dead space; SLOT_REPLACE overwrites an entry of the
//     same size in place and is SLOT_DELETE then SLOT_INSERT otherwise;
//   - the FIXED_* ops move whole entries and keep lower = 64 + count·W.
//
// The FIXED entry width is read from the page header, which an INIT earlier in
// the same block may have just written. Every operand is checked against the
// page geometry before anything is written; a failed check leaves the page
// unchanged and returns a corruption error wrapping pagefile.ErrCorrupt (§14.4:
// "each bounds-checked; failure = corruption"). The page LSN is the caller's.
//
// ApplyOp is a pure function of its arguments: safe for concurrent use on
// distinct pages.
func ApplyOp(k pagefile.FileKind, pageNo uint64, page *[PageSize]byte, op wal.Op) error {
	if _, err := applyOp(page, op); err != nil {
		return errors.Join(corrupt(k, pageNo, "B+tree redo op does not apply"), err)
	}
	return nil
}

// applyOp dispatches op to its function and returns the changed range.
func applyOp(img *[PageSize]byte, op wal.Op) (span, error) {
	switch op.Code {
	case wal.OpInit:
		return applyInit(img, pagefile.PageType(op.PageType), op.Owner, op.Data)
	case wal.OpPut:
		return applyPut(img, int(op.Offset), op.Data)
	case wal.OpZero:
		return applyZero(img, int(op.Offset), int(op.Length))
	case wal.OpHdr:
		return applyHdr(img, int(op.Lower), int(op.Upper), int(op.ItemCount))
	case wal.OpSlotInsert:
		return applySlotInsert(img, int(op.Index), op.Data)
	case wal.OpSlotDelete:
		return applySlotDelete(img, int(op.Index))
	case wal.OpSlotReplace:
		return applySlotReplace(img, int(op.Index), op.Data)
	case wal.OpSlotTruncate:
		return applySlotTruncate(img, int(op.Index))
	case wal.OpFixedInsert:
		return applyFixedInsert(img, int(op.Index), op.Data)
	case wal.OpFixedDelete:
		return applyFixedDelete(img, int(op.Index))
	case wal.OpFixedPut:
		return applyFixedPut(img, int(op.Index), int(op.OffInEntry), op.Data)
	case wal.OpFixedTruncate:
		return applyFixedTruncate(img, int(op.Index))
	case wal.OpFixedAppend:
		return applyFixedAppend(img, int(op.Count), op.Data)
	}
	return span{}, opErr("op 0x%02x", uint8(op.Code))
}
