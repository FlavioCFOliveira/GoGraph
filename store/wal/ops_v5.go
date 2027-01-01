package wal

import "encoding/binary"

// WAL v5 op streams (docs/storage-format-v1.md §14.4). A block's ops are
// applied to its page in order. Each op is encoded packed: its code byte, then
// its fields in the order of §14.4, little-endian, with no padding — ops are
// decoded from the WAL payload, never read in place by an optimistic section.

// OpCode is the code byte of a v5 op. It is a plain value, safe for concurrent
// use.
type OpCode uint8

// Op codes (storage format §14.4).
const (
	// OpInit zeroes the page, then writes pageType, owner and hdrBytes of
	// header bytes from offset 32.
	OpInit OpCode = 0x01
	// OpPut writes bytes at an offset ≥ 32.
	OpPut OpCode = 0x02
	// OpZero zeroes a byte range at an offset ≥ 32.
	OpZero OpCode = 0x03
	// OpHdr sets the common header's lower, upper and itemCount.
	OpHdr OpCode = 0x04
	// OpSlotInsert inserts a SLOTTED entry at a slot index (compacting first
	// when needed, storage format §11.3).
	OpSlotInsert OpCode = 0x10
	// OpSlotDelete deletes the SLOTTED entry at a slot index.
	OpSlotDelete OpCode = 0x11
	// OpSlotReplace replaces the SLOTTED entry at a slot index.
	OpSlotReplace OpCode = 0x12
	// OpSlotTruncate deletes every SLOTTED entry from an index on.
	OpSlotTruncate OpCode = 0x13
	// OpFixedInsert inserts one FIXED entry of the page's entry width.
	OpFixedInsert OpCode = 0x18
	// OpFixedDelete deletes the FIXED entry at an index.
	OpFixedDelete OpCode = 0x19
	// OpFixedPut overwrites bytes inside the FIXED entry at an index.
	OpFixedPut OpCode = 0x1A
	// OpFixedTruncate deletes every FIXED entry from an index on.
	OpFixedTruncate OpCode = 0x1B
	// OpFixedAppend appends count FIXED entries.
	OpFixedAppend OpCode = 0x1C
	// OpAppend appends bytes at lower (undo pages): lower += len,
	// itemCount += 1.
	OpAppend OpCode = 0x20
	// OpMapSet sets a page's 2-bit space-map code.
	OpMapSet OpCode = 0x28
	// OpUnitsSet sets a run of dynamic-page unit bits.
	OpUnitsSet OpCode = 0x29
	// OpDynRetire retires an empty dynamic page (storage format amendment,
	// sprint 382 DECISION 542, task 3436): the page must be DYNAMIC with
	// itemCount 0 and every unit bit 0–254 clear; bitmap bit 255 (RETIRED)
	// is set. It has no field. The same record sets the page's space-map
	// field to FREE.
	OpDynRetire OpCode = 0x2A
	// OpMetaSet sets one u64 meta-page slot.
	OpMetaSet OpCode = 0x30
)

// Page geometry bounds the op parser enforces (storage format §2, §4–§13).
const (
	// btreeHeaderBytes is the B+tree node header end (§11.1).
	btreeHeaderBytes = 64
	// btreeMaxEntryBytes is BTreeMaxEntryBytes (§2.2, SLOTTED entries).
	btreeMaxEntryBytes = ((PageSize-btreeHeaderBytes)/4 - 2) / 8 * 8
	// maxSlots bounds a SLOTTED slot index: u16 offsets from offset 64.
	maxSlots = (PageSize - btreeHeaderBytes) / 2
	// undoPageHeaderBytes is the undo page header (§13.1).
	undoPageHeaderBytes = 64
	// undoRecordMinBytes is the smallest undo record: header + trailer.
	undoRecordMinBytes = 16
	// spaceMapGroupPages is G of §6.
	spaceMapGroupPages = (PageSize - pageHeaderBytes) * 4
	// spaceMapMaxCode is the largest assignable space-map code: 3 RETIRED
	// (storage format amendment, sprint 382 DECISION 542, task 3436).
	spaceMapMaxCode = 3
	// dynUnits is the dynamic-page unit count U (§2.2, §10.1).
	dynUnits = 255
	// metaSlots is the number of meta-page slots (§5.2).
	metaSlots = 64
	// maxPageType is the largest page type (§4.2).
	maxPageType = 12
	// pageTypeBTreeLeaf and pageTypeBTreeInternal are the B+tree page types.
	pageTypeBTreeLeaf     = 11
	pageTypeBTreeInternal = 12
	// btreeLayoutFixed is the FIXED layout code (§11.1 byte 49).
	btreeLayoutFixed = 1
	// INIT header-byte offsets (page offset − 32) of the B+tree layout byte
	// and entryWidth (§11.1).
	initLayoutOff     = 49 - pageHeaderBytes
	initEntryWidthOff = 54 - pageHeaderBytes
)

// Op is one decoded op. Only the fields of its Code are meaningful; Data
// aliases the op stream.
//
// An Op is an immutable value: it is safe for concurrent reads.
type Op struct {
	// Data is the op's byte payload: INIT header bytes; PUT, APPEND,
	// FIXED_PUT bytes; SLOT_INSERT/SLOT_REPLACE entry; FIXED_INSERT entry;
	// FIXED_APPEND entries (Count × entry width).
	Data []byte
	// Owner is INIT's owner; Value is META_SET's value.
	Owner uint64
	Value uint64
	// PageInGroup is MAP_SET's page index within its space-map group.
	PageInGroup uint32
	// Offset is PUT/ZERO's page offset; Length ZERO's byte count.
	Offset uint16
	Length uint16
	// Lower, Upper and ItemCount are HDR's fields.
	Lower     uint16
	Upper     uint16
	ItemCount uint16
	// Index is the entry index of SLOT_* and FIXED_* ops (fromIndex for the
	// TRUNCATE ops).
	Index uint16
	// OffInEntry is FIXED_PUT's offset inside the entry.
	OffInEntry uint16
	// Count is FIXED_APPEND's entry count and UNITS_SET's unit count.
	Count uint16
	// FirstUnit is UNITS_SET's first unit.
	FirstUnit uint16
	Code      OpCode
	// PageType is INIT's page type; Slot META_SET's slot; MapCode MAP_SET's
	// code; UnitValue UNITS_SET's bit value.
	PageType  uint8
	Slot      uint8
	MapCode   uint8
	UnitValue uint8
}

// parseOp decodes the op at the start of b on a page whose FIXED entry width is
// w (0 when the page is not a FIXED B+tree page) and returns it with its
// encoded length. Every field is bounds-checked against the page geometry; a
// violation is an [ErrRecordCorrupt] error.
func parseOp(b []byte, w uint16) (Op, int, error) {
	if len(b) == 0 {
		return Op{}, 0, recordCorrupt("empty op")
	}
	op := Op{Code: OpCode(b[0])}
	body := b[1:]
	switch op.Code {
	case OpInit, OpPut, OpZero, OpHdr:
		return parsePageOp(op, body)
	case OpSlotInsert, OpSlotReplace, OpSlotDelete, OpSlotTruncate:
		return parseSlotOp(op, body)
	case OpFixedInsert, OpFixedDelete, OpFixedPut, OpFixedTruncate, OpFixedAppend:
		return parseFixedOp(op, body, w)
	case OpAppend, OpMapSet, OpUnitsSet, OpMetaSet:
		return parseUnitOp(op, body)
	case OpDynRetire:
		return op, 1, nil
	default:
		return Op{}, 0, recordCorrupt("unknown op code 0x%02x", uint8(op.Code))
	}
}

// parsePageOp decodes INIT, PUT, ZERO and HDR; body follows the code byte.
func parsePageOp(op Op, body []byte) (Op, int, error) {
	need := func(n int) bool { return n <= len(body) }
	u16 := func(off int) uint16 { return binary.LittleEndian.Uint16(body[off:]) }
	switch op.Code {
	case OpInit:
		if !need(11) {
			return Op{}, 0, recordCorrupt("short INIT op")
		}
		op.PageType = body[0]
		op.Owner = binary.LittleEndian.Uint64(body[1:9])
		n := int(u16(9))
		if op.PageType == 0 || op.PageType > maxPageType {
			return Op{}, 0, recordCorrupt("INIT page type %d out of range 1..%d", op.PageType, maxPageType)
		}
		if n > PageSize-pageHeaderBytes || !need(11+n) {
			return Op{}, 0, recordCorrupt("INIT header of %d bytes overruns the page or the op stream", n)
		}
		op.Data = body[11 : 11+n : 11+n]
		return op, 12 + n, nil
	case OpPut:
		if !need(4) {
			return Op{}, 0, recordCorrupt("short PUT op")
		}
		op.Offset = u16(0)
		n := int(u16(2))
		if op.Offset < pageHeaderBytes || n > PageSize-int(op.Offset) || !need(4+n) {
			return Op{}, 0, recordCorrupt("PUT [%d, +%d) outside the page body or the op stream", op.Offset, n)
		}
		op.Data = body[4 : 4+n : 4+n]
		return op, 5 + n, nil
	case OpZero:
		if !need(4) {
			return Op{}, 0, recordCorrupt("short ZERO op")
		}
		op.Offset, op.Length = u16(0), u16(2)
		if op.Offset < pageHeaderBytes || int(op.Length) > PageSize-int(op.Offset) {
			return Op{}, 0, recordCorrupt("ZERO [%d, +%d) outside the page body", op.Offset, op.Length)
		}
		return op, 5, nil
	default: // OpHdr
		if !need(6) {
			return Op{}, 0, recordCorrupt("short HDR op")
		}
		op.Lower, op.Upper, op.ItemCount = u16(0), u16(2), u16(4)
		if (op.Lower != 0 || op.Upper != 0) &&
			(op.Lower%8 != 0 || op.Upper%8 != 0 || op.Lower > op.Upper || int(op.Upper) > PageSize) {
			return Op{}, 0, recordCorrupt("HDR lower %d upper %d violate §4.4", op.Lower, op.Upper)
		}
		return op, 7, nil
	}
}

// parseSlotOp decodes the SLOT_* ops; body follows the code byte.
func parseSlotOp(op Op, body []byte) (Op, int, error) {
	need := func(n int) bool { return n <= len(body) }
	u16 := func(off int) uint16 { return binary.LittleEndian.Uint16(body[off:]) }
	switch op.Code {
	case OpSlotInsert, OpSlotReplace:
		if !need(4) {
			return Op{}, 0, recordCorrupt("short SLOT op")
		}
		op.Index = u16(0)
		n := int(u16(2))
		if int(op.Index) >= maxSlots || n < 8 || n%8 != 0 || n > btreeMaxEntryBytes || !need(4+n) {
			return Op{}, 0, recordCorrupt("SLOT op index %d entry %d bytes out of bounds", op.Index, n)
		}
		op.Data = body[4 : 4+n : 4+n]
		return op, 5 + n, nil
	default: // OpSlotDelete, OpSlotTruncate
		if !need(2) {
			return Op{}, 0, recordCorrupt("short SLOT op")
		}
		op.Index = u16(0)
		if int(op.Index) >= maxSlots {
			return Op{}, 0, recordCorrupt("SLOT op index %d out of bounds", op.Index)
		}
		return op, 3, nil
	}
}

// parseUnitOp decodes APPEND, MAP_SET, UNITS_SET and META_SET; body follows
// the code byte.
func parseUnitOp(op Op, body []byte) (Op, int, error) {
	need := func(n int) bool { return n <= len(body) }
	u16 := func(off int) uint16 { return binary.LittleEndian.Uint16(body[off:]) }
	switch op.Code {
	case OpAppend:
		if !need(2) {
			return Op{}, 0, recordCorrupt("short APPEND op")
		}
		n := int(u16(0))
		if n < undoRecordMinBytes || n%8 != 0 || n > PageSize-undoPageHeaderBytes || !need(2+n) {
			return Op{}, 0, recordCorrupt("APPEND of %d bytes out of bounds", n)
		}
		op.Data = body[2 : 2+n : 2+n]
		return op, 3 + n, nil
	case OpMapSet:
		if !need(5) {
			return Op{}, 0, recordCorrupt("short MAP_SET op")
		}
		op.PageInGroup = binary.LittleEndian.Uint32(body[0:4])
		op.MapCode = body[4]
		if op.PageInGroup >= spaceMapGroupPages || op.MapCode > spaceMapMaxCode {
			return Op{}, 0, recordCorrupt("MAP_SET page %d code %d out of bounds", op.PageInGroup, op.MapCode)
		}
		return op, 6, nil
	case OpUnitsSet:
		if !need(5) {
			return Op{}, 0, recordCorrupt("short UNITS_SET op")
		}
		op.FirstUnit, op.Count, op.UnitValue = u16(0), u16(2), body[4]
		if op.Count == 0 || int(op.FirstUnit) > dynUnits-int(op.Count) || op.UnitValue > 1 {
			return Op{}, 0, recordCorrupt("UNITS_SET [%d, +%d) value %d out of bounds", op.FirstUnit, op.Count, op.UnitValue)
		}
		return op, 6, nil
	default: // OpMetaSet
		if !need(9) {
			return Op{}, 0, recordCorrupt("short META_SET op")
		}
		op.Slot = body[0]
		op.Value = binary.LittleEndian.Uint64(body[1:9])
		if op.Slot >= metaSlots {
			return Op{}, 0, recordCorrupt("META_SET slot %d out of range", op.Slot)
		}
		return op, 10, nil
	}
}

// parseFixedOp decodes the FIXED_* op whose code is in op and whose fields
// start at body, on a page of FIXED entry width w.
func parseFixedOp(op Op, body []byte, w uint16) (Op, int, error) {
	if w == 0 {
		return Op{}, 0, recordCorrupt("FIXED op 0x%02x on a page with no FIXED entry width", uint8(op.Code))
	}
	perPage := (PageSize - btreeHeaderBytes) / int(w) // entries per page; w ≥ 1
	if len(body) < 2 {
		return Op{}, 0, recordCorrupt("short FIXED op")
	}
	first := binary.LittleEndian.Uint16(body[0:2])
	switch op.Code {
	case OpFixedInsert:
		op.Index = first
		if int(op.Index) >= perPage || int(w) > len(body)-2 {
			return Op{}, 0, recordCorrupt("FIXED_INSERT index %d of width %d out of bounds", op.Index, w)
		}
		op.Data = body[2 : 2+int(w) : 2+int(w)]
		return op, 3 + int(w), nil
	case OpFixedDelete, OpFixedTruncate:
		op.Index = first
		if int(op.Index) >= perPage {
			return Op{}, 0, recordCorrupt("FIXED op index %d out of bounds", op.Index)
		}
		return op, 3, nil
	case OpFixedPut:
		if len(body) < 6 {
			return Op{}, 0, recordCorrupt("short FIXED_PUT op")
		}
		op.Index = first
		op.OffInEntry = binary.LittleEndian.Uint16(body[2:4])
		n := int(binary.LittleEndian.Uint16(body[4:6]))
		if int(op.Index) >= perPage || int(op.OffInEntry) > int(w) || n > int(w)-int(op.OffInEntry) || n > len(body)-6 {
			return Op{}, 0, recordCorrupt("FIXED_PUT index %d [%d, +%d) out of bounds", op.Index, op.OffInEntry, n)
		}
		op.Data = body[6 : 6+n : 6+n]
		return op, 7 + n, nil
	default: // OpFixedAppend
		op.Count = first
		n := int(op.Count) * int(w)
		if op.Count == 0 || int(op.Count) > perPage || n > len(body)-2 {
			return Op{}, 0, recordCorrupt("FIXED_APPEND of %d entries of width %d out of bounds", op.Count, w)
		}
		op.Data = body[2 : 2+n : 2+n]
		return op, 3 + n, nil
	}
}

// entryWidthAfterInit returns the FIXED entry width a page has after the INIT
// op init: the header's entryWidth for a FIXED B+tree page, else 0.
func entryWidthAfterInit(init Op) (uint16, error) {
	if init.PageType != pageTypeBTreeLeaf && init.PageType != pageTypeBTreeInternal {
		return 0, nil
	}
	if len(init.Data) < initEntryWidthOff+2 || init.Data[initLayoutOff] != btreeLayoutFixed {
		return 0, nil
	}
	w := binary.LittleEndian.Uint16(init.Data[initEntryWidthOff:])
	if w == 0 || int(w) > PageSize-btreeHeaderBytes {
		return 0, recordCorrupt("INIT of a FIXED B+tree page with entry width %d", w)
	}
	return w, nil
}

// OpCursor walks an op stream in order without allocating, tracking the page's
// FIXED entry width across INIT ops.
//
// An OpCursor is a small mutable value owned by one goroutine; it is not safe
// for concurrent use.
type OpCursor struct {
	ops []byte
	off int
	w   uint16
}

// NewOpCursor returns a cursor over ops for a page whose FIXED entry width is
// entryWidth (the B+tree header's entryWidth, storage format §11.1; 0 for any
// other page, and for a WILL_INIT block whose INIT sets it).
func NewOpCursor(ops []byte, entryWidth uint16) OpCursor {
	return OpCursor{ops: ops, w: entryWidth}
}

// Next returns the next op and true, false at the end of the stream, or an
// [ErrRecordCorrupt] error for a malformed op, after which the cursor stays at
// the failing op.
func (c *OpCursor) Next() (Op, bool, error) {
	if c.off >= len(c.ops) {
		return Op{}, false, nil
	}
	op, n, err := parseOp(c.ops[c.off:], c.w)
	if err != nil {
		return Op{}, false, err
	}
	if op.Code == OpInit {
		w, werr := entryWidthAfterInit(op)
		if werr != nil {
			return Op{}, false, werr
		}
		c.w = w
	}
	c.off += n
	return op, true, nil
}

// ValidateOps parses the whole op stream of one block for a page of FIXED entry
// width entryWidth and returns the first violation as an [ErrRecordCorrupt]
// error. Redo calls it before applying the first op, so a malformed stream
// never half-applies to a page. The stream length is bounded by the record, so
// the loop is bounded by it (each op is at least 1 byte).
func ValidateOps(ops []byte, entryWidth uint16) error {
	c := NewOpCursor(ops, entryWidth)
	for {
		_, ok, err := c.Next()
		if err != nil || !ok {
			return err
		}
	}
}

// OpBuffer assembles one block's op stream. Each method appends one op; the
// first invalid argument records a sticky [ErrRecordInvalid] error that
// [OpBuffer.Bytes] returns and turns every later method into a no-op. The zero
// value is an empty buffer ready for use; [OpBuffer.Reset] reuses its memory.
//
// [OpBuffer.ResetFor] prepares it for a record that a given [Writer] will log. A
// writer that keeps no record ([Writer.KeepsRecords]) reads no op: the buffer
// then checks every op as before, so that an op it refuses stays refused, and
// encodes none (rmp #4219).
//
// An OpBuffer is owned by one goroutine; it is not safe for concurrent use.
type OpBuffer struct {
	b   []byte
	err error
	// unread is the length of the ops that were checked and not encoded; discard
	// says that the ops are not encoded.
	unread  int
	discard bool
}

// Reset empties the buffer and clears its error, keeping its capacity and the
// writer that the last [OpBuffer.ResetFor] named.
func (o *OpBuffer) Reset() { o.b, o.err, o.unread = o.b[:0], nil, 0 }

// ResetFor is [OpBuffer.Reset] for ops of a record that w will log: they are
// checked and not encoded when w keeps no record.
func (o *OpBuffer) ResetFor(w *Writer) {
	o.Reset()
	o.discard = !w.KeepsRecords()
}

// Bytes returns the encoded ops, or the first error. The slice aliases the
// buffer until the next Reset. It is empty for a writer that keeps no record
// ([OpBuffer.ResetFor]).
func (o *OpBuffer) Bytes() ([]byte, error) { return o.b, o.err }

// Len returns the encoded length so far, which is 0 only without an op; ops that
// were checked and not encoded ([OpBuffer.ResetFor]) count as if they were.
func (o *OpBuffer) Len() int { return len(o.b) + o.unread }

// keeps reports whether an op of n encoded bytes, whose arguments are valid, is
// to be encoded; otherwise it counts the op.
func (o *OpBuffer) keeps(n int) bool {
	if o.discard {
		o.unread += n
		return false
	}
	countOp()
	return true
}

// fail records err once.
func (o *OpBuffer) fail(format string, args ...any) {
	if o.err == nil {
		o.err = recordInvalid(format, args...)
	}
}

func (o *OpBuffer) u8(v uint8)   { o.b = append(o.b, v) }
func (o *OpBuffer) u16(v uint16) { o.b = binary.LittleEndian.AppendUint16(o.b, v) }
func (o *OpBuffer) u32(v uint32) { o.b = binary.LittleEndian.AppendUint32(o.b, v) }
func (o *OpBuffer) u64(v uint64) { o.b = binary.LittleEndian.AppendUint64(o.b, v) }

// Init appends INIT: the page is zeroed, then pageType, owner and hdr (the page
// bytes from offset 32) are written.
func (o *OpBuffer) Init(pageType uint8, owner uint64, hdr []byte) {
	if o.err != nil {
		return
	}
	if pageType == 0 || pageType > maxPageType || len(hdr) > PageSize-pageHeaderBytes {
		o.fail("INIT page type %d header %d bytes", pageType, len(hdr))
		return
	}
	if !o.keeps(12 + len(hdr)) {
		return
	}
	o.u8(uint8(OpInit))
	o.u8(pageType)
	o.u64(owner)
	o.u16(uint16(len(hdr))) //nolint:gosec // G115: len(hdr) <= PageSize-32 checked above
	o.b = append(o.b, hdr...)
}

// Put appends PUT: data is written at offset (≥ 32).
func (o *OpBuffer) Put(offset uint16, data []byte) {
	if o.err != nil {
		return
	}
	if offset < pageHeaderBytes || len(data) > PageSize-int(offset) {
		o.fail("PUT [%d, +%d) outside the page body", offset, len(data))
		return
	}
	if !o.keeps(5 + len(data)) {
		return
	}
	o.u8(uint8(OpPut))
	o.u16(offset)
	o.u16(uint16(len(data))) //nolint:gosec // G115: len(data) <= PageSize checked above
	o.b = append(o.b, data...)
}

// Zero appends ZERO: n bytes at offset (≥ 32) are zeroed.
func (o *OpBuffer) Zero(offset, n uint16) {
	if o.err != nil {
		return
	}
	if offset < pageHeaderBytes || int(n) > PageSize-int(offset) {
		o.fail("ZERO [%d, +%d) outside the page body", offset, n)
		return
	}
	if !o.keeps(5) {
		return
	}
	o.u8(uint8(OpZero))
	o.u16(offset)
	o.u16(n)
}

// Hdr appends HDR: the common header's lower, upper and itemCount are set.
func (o *OpBuffer) Hdr(lower, upper, itemCount uint16) {
	if o.err != nil {
		return
	}
	if (lower != 0 || upper != 0) && (lower%8 != 0 || upper%8 != 0 || lower > upper || int(upper) > PageSize) {
		o.fail("HDR lower %d upper %d", lower, upper)
		return
	}
	if !o.keeps(7) {
		return
	}
	o.u8(uint8(OpHdr))
	o.u16(lower)
	o.u16(upper)
	o.u16(itemCount)
}

// SlotInsert appends SLOT_INSERT of a SLOTTED entry (8-aligned, header
// included) at slot index.
func (o *OpBuffer) SlotInsert(index uint16, entry []byte) { o.slotEntry(OpSlotInsert, index, entry) }

// SlotReplace appends SLOT_REPLACE of the SLOTTED entry at slot index.
func (o *OpBuffer) SlotReplace(index uint16, entry []byte) { o.slotEntry(OpSlotReplace, index, entry) }

func (o *OpBuffer) slotEntry(code OpCode, index uint16, entry []byte) {
	if o.err != nil {
		return
	}
	n := len(entry)
	if int(index) >= maxSlots || n < 8 || n%8 != 0 || n > btreeMaxEntryBytes {
		o.fail("SLOT op 0x%02x index %d entry %d bytes", uint8(code), index, n)
		return
	}
	if !o.keeps(5 + n) {
		return
	}
	o.u8(uint8(code))
	o.u16(index)
	o.u16(uint16(n))
	o.b = append(o.b, entry...)
}

// SlotDelete appends SLOT_DELETE of the entry at slot index.
func (o *OpBuffer) SlotDelete(index uint16) { o.indexOnly(OpSlotDelete, index, maxSlots) }

// SlotTruncate appends SLOT_TRUNCATE from slot index on.
func (o *OpBuffer) SlotTruncate(fromIndex uint16) { o.indexOnly(OpSlotTruncate, fromIndex, maxSlots) }

// FixedDelete appends FIXED_DELETE of the entry at index.
func (o *OpBuffer) FixedDelete(index uint16) {
	o.indexOnly(OpFixedDelete, index, PageSize-btreeHeaderBytes)
}

// FixedTruncate appends FIXED_TRUNCATE from index on.
func (o *OpBuffer) FixedTruncate(fromIndex uint16) {
	o.indexOnly(OpFixedTruncate, fromIndex, PageSize-btreeHeaderBytes)
}

func (o *OpBuffer) indexOnly(code OpCode, index uint16, limit int) {
	if o.err != nil {
		return
	}
	if int(index) >= limit {
		o.fail("op 0x%02x index %d out of bounds", uint8(code), index)
		return
	}
	if !o.keeps(3) {
		return
	}
	o.u8(uint8(code))
	o.u16(index)
}

// FixedInsert appends FIXED_INSERT of one entry (exactly the page's entry
// width) at index.
func (o *OpBuffer) FixedInsert(index uint16, entry []byte) {
	if o.err != nil {
		return
	}
	w := len(entry)
	if w == 0 || w > PageSize-btreeHeaderBytes || int(index) >= (PageSize-btreeHeaderBytes)/w {
		o.fail("FIXED_INSERT index %d entry %d bytes", index, w)
		return
	}
	if !o.keeps(3 + w) {
		return
	}
	o.u8(uint8(OpFixedInsert))
	o.u16(index)
	o.b = append(o.b, entry...)
}

// FixedPut appends FIXED_PUT: data is written at offInEntry inside the entry at
// index. The page's entry width bounds it on decode.
func (o *OpBuffer) FixedPut(index, offInEntry uint16, data []byte) {
	if o.err != nil {
		return
	}
	if int(index) >= PageSize-btreeHeaderBytes || len(data) > PageSize-btreeHeaderBytes-int(offInEntry) {
		o.fail("FIXED_PUT index %d [%d, +%d)", index, offInEntry, len(data))
		return
	}
	if !o.keeps(7 + len(data)) {
		return
	}
	o.u8(uint8(OpFixedPut))
	o.u16(index)
	o.u16(offInEntry)
	o.u16(uint16(len(data))) //nolint:gosec // G115: bounded by PageSize above
	o.b = append(o.b, data...)
}

// FixedAppend appends FIXED_APPEND of count entries; entries holds exactly
// count × the page's entry width bytes.
func (o *OpBuffer) FixedAppend(count uint16, entries []byte) {
	if o.err != nil {
		return
	}
	if count == 0 || len(entries) == 0 || len(entries)%int(count) != 0 || len(entries) > PageSize-btreeHeaderBytes {
		o.fail("FIXED_APPEND of %d entries in %d bytes", count, len(entries))
		return
	}
	if !o.keeps(3 + len(entries)) {
		return
	}
	o.u8(uint8(OpFixedAppend))
	o.u16(count)
	o.b = append(o.b, entries...)
}

// Append appends APPEND of one undo record (8-aligned, header and trailer
// included) at the undo page's lower.
func (o *OpBuffer) Append(record []byte) {
	if o.err != nil {
		return
	}
	n := len(record)
	if n < undoRecordMinBytes || n%8 != 0 || n > PageSize-undoPageHeaderBytes {
		o.fail("APPEND of %d bytes", n)
		return
	}
	if !o.keeps(3 + n) {
		return
	}
	o.u8(uint8(OpAppend))
	o.u16(uint16(n))
	o.b = append(o.b, record...)
}

// MapSet appends MAP_SET: the space-map code of page pageInGroup of the map
// page's group becomes code (0 FREE, 1 ALLOCATED, 2 OPEN, 3 RETIRED).
func (o *OpBuffer) MapSet(pageInGroup uint32, code uint8) {
	if o.err != nil {
		return
	}
	if pageInGroup >= spaceMapGroupPages || code > spaceMapMaxCode {
		o.fail("MAP_SET page %d code %d", pageInGroup, code)
		return
	}
	if !o.keeps(6) {
		return
	}
	o.u8(uint8(OpMapSet))
	o.u32(pageInGroup)
	o.u8(code)
}

// UnitsSet appends UNITS_SET: count dynamic-page unit bits from firstUnit
// become value (0 or 1).
func (o *OpBuffer) UnitsSet(firstUnit, count uint16, value uint8) {
	if o.err != nil {
		return
	}
	if count == 0 || int(firstUnit) > dynUnits-int(count) || value > 1 {
		o.fail("UNITS_SET [%d, +%d) value %d", firstUnit, count, value)
		return
	}
	if !o.keeps(6) {
		return
	}
	o.u8(uint8(OpUnitsSet))
	o.u16(firstUnit)
	o.u16(count)
	o.u8(value)
}

// DynRetire appends DYN_RETIRE: the empty dynamic page is retired (bitmap
// bit 255 set). It has no field.
func (o *OpBuffer) DynRetire() {
	if o.err != nil {
		return
	}
	if !o.keeps(1) {
		return
	}
	o.u8(uint8(OpDynRetire))
}

// MetaSet appends META_SET: meta-page slot slot becomes value.
func (o *OpBuffer) MetaSet(slot uint8, value uint64) {
	if o.err != nil {
		return
	}
	if slot >= metaSlots {
		o.fail("META_SET slot %d", slot)
		return
	}
	if !o.keeps(10) {
		return
	}
	o.u8(uint8(OpMetaSet))
	o.u8(slot)
	o.u64(value)
}
