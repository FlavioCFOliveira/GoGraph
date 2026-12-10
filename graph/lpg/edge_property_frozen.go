package lpg

// edge_property_frozen.go — the frozen, pointer-free edge-property block
// (rmp #3361, DECISION 3880).
//
// # Why
//
// The write form of a source node's property block ([edgePropCols]) is one
// object per block, one 96 B header per column holding four pointer words, and
// one heap object per value backing, plus a string header per string cell. On
// the Portal BASE store that is 670,008 blocks and 2,920,877 columns: the
// headers alone are 280 MB, every one of them scanned by every GC cycle.
//
// [edgePropFrozen] holds the same content in two pointer-free buffers and an
// optional boxed tail:
//
//   - words: a column directory and every column's validity, index and value
//     cells, packed into one []uint64;
//   - sbytes: the bytes of every string cell, in one []byte;
//   - boxed: the PropertyValue cells of the kinds that have no flat encoding
//     (bytes, list, time, temporal, point, collision spill), nil when the block
//     has none.
//
// The collector never scans the contents of words or sbytes, so a block costs
// four pointer words of scan instead of four per column plus one per string.
//
// # Lifecycle
//
// [edgePropCols.Compact], the freeze pass the adjacency runs when it trims an
// entry, emits a frozen block. A frozen block is read-only: every mutation —
// [edgePropFrozen.GrowSlot], [edgePropFrozen.GrowSlotWithValue],
// [edgePropFrozen.CompactSlot], and every lpg property write through
// [asEdgePropCols] — first thaws it back into the write form
// ([edgePropFrozen.thaw]) and proceeds on that, so the O(1) fused append of the
// write form is unchanged. A thawed block stays in the write form until the
// next freeze pass. The encodings (dense/sparse, validity, frame-of-reference
// date packing, bit-packed bool) are the write form's, unchanged.
//
// # Layout of words
//
//	words[0]                 ncols | length<<32
//	words[1+3i .. 1+3i+2]    directory of column i:
//	    d0  key (32) | kind (8)<<32 | flags (8)<<40 | forWidth (8)<<48
//	    d1  uint32(forMin) | nv<<32            nv = value cells (vlen)
//	    d2  off | boxedBase<<32                off = word offset of the data
//	data of column i, from off:
//	    validity  words(length) words          when flags has frozenHasValid
//	    idx       (nv+1)/2 words, int32 x2     when flags has frozenSparse
//	    values    nums, bool bits, FOR residuals: nv words, verbatim
//	              date (int32 epoch-day): (nv+1)/2 words, int32 x2
//	              string: (nv+2)/2 words, nv+1 uint32 offsets into sbytes
//	              boxed kinds: none (cells at (*boxed)[boxedBase:+nv])
//
// Two 32-bit cells share a word, low half first, and are read with shifts, so
// no typed view of words exists and words never needs an unsafe conversion.
//
// # Safety of the zero-copy strings
//
// A string cell is returned as a string that aliases sbytes (unsafe.String).
// The Go specification requires the bytes behind such a string never to be
// modified while the string exists. sbytes is written only by
// [freezeEdgeProps], before the block is returned, and is never written again:
// no method writes it and no slice of it escapes except as those strings. A
// returned string keeps the whole sbytes allocation alive, exactly as a
// substring keeps its parent string alive.
//
// # Concurrency
//
// A frozen block is immutable once [freezeEdgeProps] returns it, and is read
// lock-free by any number of goroutines. hidx is the one mutable word: the
// handle-to-slot index, built lazily and installed by compare-and-swap, exactly
// as on [edgePropCols]. It is safe for concurrent use.

import (
	"math"
	"math/bits"
	"sync/atomic"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// Directory flags of a frozen column.
const (
	frozenSparse   = 1 << 0 // COO: idx + compacted values
	frozenPacked   = 1 << 1 // FOR bit-packed dense date column
	frozenHasValid = 1 << 2 // dense column with a validity bitmap
)

// frozenDirWords is the number of directory words per column.
const frozenDirWords = 3

// edgePropFrozen is the immutable, pointer-free form of an [edgePropCols]
// block. It implements [adjlist.AuxColumn]. A nil *edgePropFrozen is an empty
// block; a non-nil one carries at least one column. See the file comment for
// the layout. It is safe for concurrent use.
type edgePropFrozen struct {
	// hidx is the handle-to-slot index of the entry; see [edgePropCols.hidx].
	hidx atomic.Pointer[handleSlotIndex]
	// boxed holds the cells of the kinds stored as PropertyValue; nil when the
	// block has none.
	boxed *[]PropertyValue
	// words is the column directory and the column data; never written after
	// the freeze.
	words []uint64
	// sbytes is the bytes of every string cell; never written after the freeze.
	sbytes []byte
}

// frozenCol is one column of a frozen block, decoded from its directory.
type frozenCol struct {
	key      PropertyKeyID
	kind     PropertyKind
	flags    uint8
	forWidth uint8
	forMin   int32
	nv       int // value cells: present count when sparse, backing length when dense
	length   int
	validOff int // word offset of the validity bitmap
	idxOff   int // word offset of the packed idx
	valOff   int // word offset of the values
	base     int // first boxed cell
}

// ncols returns the number of columns.
func (f *edgePropFrozen) ncols() int { return int(uint32(f.words[0])) }

// lenOrZero returns the slot count, 0 for a nil block.
func (f *edgePropFrozen) lenOrZero() int {
	if f == nil {
		return 0
	}
	return int(f.words[0] >> 32)
}

// colKey returns the key of column i without decoding the rest.
func (f *edgePropFrozen) colKey(i int) PropertyKeyID {
	return PropertyKeyID(uint32(f.words[1+frozenDirWords*i]))
}

// col decodes column i.
func (f *edgePropFrozen) col(i int) frozenCol {
	d := f.words[1+frozenDirWords*i : 1+frozenDirWords*i+frozenDirWords]
	c := frozenCol{
		key:      PropertyKeyID(uint32(d[0])),
		kind:     PropertyKind(d[0] >> 32),
		flags:    uint8(d[0] >> 40),
		forWidth: uint8(d[0] >> 48),
		forMin:   int32(uint32(d[1])),
		nv:       int(d[1] >> 32),
		length:   int(f.words[0] >> 32),
		base:     int(d[2] >> 32),
	}
	off := int(uint32(d[2]))
	c.validOff = off
	if c.flags&frozenHasValid != 0 {
		off += words(c.length)
	}
	c.idxOff = off
	if c.flags&frozenSparse != 0 {
		off += (c.nv + 1) / 2
	}
	c.valOff = off
	return c
}

// half returns the k-th 32-bit cell of the run starting at word off.
func half(w []uint64, off, k int) uint32 {
	return uint32(w[off+k>>1] >> (32 * uint(k&1)))
}

// frozenCell is one located value cell: its column's directory words, the
// cell index and the word offset of the column's values.
type frozenCell struct {
	d0, d1, d2   uint64
	cell, valOff int
}

// locate returns the value cell of slot in column i, or ok=false when the slot
// is absent. slot must be in [0, length). It decodes only what a read needs,
// straight from the directory words: the read path's form of
// [edgePropFrozen.col].
func (f *edgePropFrozen) locate(i, slot, length int) (c frozenCell, ok bool) {
	w := f.words
	j := 1 + frozenDirWords*i
	d := w[j : j+frozenDirWords : j+frozenDirWords]
	c.d0, c.d1, c.d2 = d[0], d[1], d[2]
	off := int(uint32(c.d2))
	flags := uint8(c.d0 >> 40)
	if flags&frozenHasValid != 0 {
		if w[off+slot>>6]&(1<<(uint(slot)&63)) == 0 {
			return c, false
		}
		off += words(length)
	}
	if flags&frozenSparse == 0 {
		c.cell, c.valOff = slot, off
		return c, true
	}
	nv := int(c.d1 >> 32)
	lo, hi := 0, nv
	target := int32(slot)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		switch v := int32(half(w, off, mid)); {
		case v < target:
			lo = mid + 1
		case v > target:
			hi = mid
		default:
			c.cell, c.valOff = mid, off+(nv+1)/2
			return c, true
		}
	}
	return c, false
}

// str returns string cell i of the column whose offsets start at word off,
// aliasing sbytes; see the file comment for why that is safe.
func (f *edgePropFrozen) str(off, i int) string {
	s := f.sbytes[half(f.words, off, i):half(f.words, off, i+1)]
	if len(s) == 0 {
		return ""
	}
	//nolint:gosec // G103: audited — sbytes is never written after the freeze (file comment).
	return unsafe.String(unsafe.SliceData(s), len(s))
}

// cellValue returns the value of a located cell.
func (f *edgePropFrozen) cellValue(c *frozenCell) PropertyValue {
	d0, d1, d2, valOff, i := c.d0, c.d1, c.d2, c.valOff, c.cell
	switch PropertyKind(d0 >> 32) {
	case PropInt64:
		return Int64Value(int64(f.words[valOff+i]))
	case PropFloat64:
		return Float64Value(math.Float64frombits(f.words[valOff+i]))
	case PropBool:
		return BoolValue(f.words[valOff+i>>6]&(1<<(uint(i)&63)) != 0)
	case dateKind:
		if uint8(d0>>40)&frozenPacked != 0 {
			ed := int32(uint32(d1))
			if width := uint8(d0 >> 48); width != 0 {
				ed += int32(unpackResidualLSB(f.words[valOff:], i, width))
			}
			return epochDayValue(ed)
		}
		return epochDayValue(int32(half(f.words, valOff, i)))
	case PropString:
		return StringValue(f.str(valOff, i))
	default:
		return (*f.boxed)[int(d2>>32)+i]
	}
}

// get is [edgePropCols.get] on the frozen block.
func (f *edgePropFrozen) get(keyID PropertyKeyID, slot int) (PropertyValue, bool) {
	if f == nil {
		return PropertyValue{}, false
	}
	h := f.words[0]
	length := int(h >> 32)
	if slot < 0 || slot >= length {
		return PropertyValue{}, false
	}
	for i := range int(uint32(h)) {
		if PropertyKeyID(uint32(f.words[1+frozenDirWords*i])) != keyID {
			continue
		}
		if c, ok := f.locate(i, slot, length); ok {
			return f.cellValue(&c), true
		}
	}
	return PropertyValue{}, false
}

// forEachAt is [edgePropCols.forEachAt] on the frozen block.
func (f *edgePropFrozen) forEachAt(slot int, fn func(key PropertyKeyID, v PropertyValue)) {
	if f == nil {
		return
	}
	h := f.words[0]
	length := int(h >> 32)
	if slot < 0 || slot >= length {
		return
	}
	for i := range int(uint32(h)) {
		if c, ok := f.locate(i, slot, length); ok {
			fn(PropertyKeyID(uint32(c.d0)), f.cellValue(&c))
		}
	}
}

// keyPresentAt is [edgePropCols.keyPresentAt] on the frozen block.
func (f *edgePropFrozen) keyPresentAt(keyID PropertyKeyID, slot int) bool {
	_, ok := f.slotKind(keyID, slot)
	return ok
}

// slotKind is [edgePropCols.slotKind] on the frozen block.
func (f *edgePropFrozen) slotKind(keyID PropertyKeyID, slot int) (PropertyKind, bool) {
	if f == nil {
		return 0, false
	}
	h := f.words[0]
	length := int(h >> 32)
	if slot < 0 || slot >= length {
		return 0, false
	}
	for i := range int(uint32(h)) {
		if PropertyKeyID(uint32(f.words[1+frozenDirWords*i])) != keyID {
			continue
		}
		if c, ok := f.locate(i, slot, length); ok {
			return PropertyKind(c.d0 >> 32), true
		}
	}
	return 0, false
}

// slotHasAny reports whether any column carries a value on slot.
func (f *edgePropFrozen) slotHasAny(slot int) bool {
	if f == nil {
		return false
	}
	h := f.words[0]
	length := int(h >> 32)
	if slot < 0 || slot >= length {
		return false
	}
	for i := range int(uint32(h)) {
		if _, ok := f.locate(i, slot, length); ok {
			return true
		}
	}
	return false
}

// anyPresentSlot is [edgePropColumn.anyPresentSlot] on column i.
func (f *edgePropFrozen) anyPresentSlot(i, n int, keep func(slot int) bool) bool {
	c := f.col(i)
	n = min(n, c.length)
	if n <= 0 {
		return false
	}
	switch {
	case c.flags&frozenSparse != 0:
		for k := range c.nv {
			s := int(int32(half(f.words, c.idxOff, k)))
			if s >= n {
				return false
			}
			if keep(s) {
				return true
			}
		}
		return false
	case c.flags&frozenHasValid == 0:
		for s := range n {
			if keep(s) {
				return true
			}
		}
		return false
	}
	for w, word := range f.words[c.validOff : c.validOff+words(c.length)] {
		base := w << 6
		if base >= n {
			return false
		}
		for word != 0 {
			s := base + bits.TrailingZeros64(word)
			if s >= n {
				return false
			}
			if keep(s) {
				return true
			}
			word &= word - 1
		}
	}
	return false
}

// --- freeze -----------------------------------------------------------------

// frozenValueWords returns the number of value words col needs in a frozen
// block.
func frozenValueWords(col *edgePropColumn) int {
	nv := int(col.vlen)
	switch col.backing() {
	case backingNums:
		return nv
	case backingDays:
		return (nv + 1) / 2
	case backingStrs:
		return (nv + 2) / 2
	default:
		return 0
	}
}

// freezeEdgeProps encodes cols, the columns of a block spanning length slots,
// into a frozen block carrying hidx. Each column must be ordinary (not a shared
// append-buffer header). It returns nil, and the caller keeps the write form,
// when the block cannot be encoded: a column whose length differs from the
// block's, a sparse column whose index and value counts differ, or a count or
// offset beyond 32 bits.
func freezeEdgeProps(cols []edgePropColumn, length int, hidx *handleSlotIndex) *edgePropFrozen {
	if len(cols) == 0 || length < 0 || length > math.MaxUint32 {
		return nil
	}
	total := 1 + frozenDirWords*len(cols)
	nbytes, nboxed := 0, 0
	for i := range cols {
		col := &cols[i]
		if col.length != length || col.tail != nil {
			return nil
		}
		if col.sparse {
			if len(col.idx) != int(col.vlen) {
				return nil
			}
			total += (len(col.idx) + 1) / 2
		} else if col.valid != nil {
			total += words(length)
		}
		total += frozenValueWords(col)
		switch col.backing() {
		case backingStrs:
			for _, s := range col.strs() {
				nbytes += len(s)
			}
		case backingBoxed:
			nboxed += int(col.vlen)
		}
	}
	if total > math.MaxUint32 || nbytes > math.MaxUint32 || nboxed > math.MaxUint32 {
		return nil
	}
	f := &edgePropFrozen{words: make([]uint64, total)}
	w := f.words
	w[0] = uint64(len(cols)) | uint64(length)<<32
	if nbytes > 0 {
		f.sbytes = make([]byte, 0, nbytes)
	}
	var boxed []PropertyValue
	if nboxed > 0 {
		boxed = make([]PropertyValue, 0, nboxed)
	}
	off := 1 + frozenDirWords*len(cols)
	for i := range cols {
		col := &cols[i]
		var flags uint8
		if col.sparse {
			flags |= frozenSparse
		}
		if col.packedDate {
			flags |= frozenPacked
		}
		if !col.sparse && col.valid != nil {
			flags |= frozenHasValid
		}
		nv := int(col.vlen)
		d := w[1+frozenDirWords*i:]
		d[0] = uint64(col.key) | uint64(col.kind)<<32 | uint64(flags)<<40 | uint64(col.forWidth)<<48
		d[1] = uint64(uint32(col.forMin)) | uint64(nv)<<32
		d[2] = uint64(off) | uint64(len(boxed))<<32
		if flags&frozenHasValid != 0 {
			copy(w[off:off+words(length)], col.valid)
			off += words(length)
		}
		if col.sparse {
			for k, s := range col.idx {
				w[off+k>>1] |= uint64(uint32(s)) << (32 * uint(k&1))
			}
			off += (nv + 1) / 2
		}
		switch col.backing() {
		case backingNums:
			copy(w[off:off+nv], col.nums())
		case backingDays:
			for k, v := range col.days() {
				w[off+k>>1] |= uint64(uint32(v)) << (32 * uint(k&1))
			}
		case backingStrs:
			for k, s := range col.strs() {
				w[off+k>>1] |= uint64(uint32(len(f.sbytes))) << (32 * uint(k&1))
				f.sbytes = append(f.sbytes, s...)
			}
			w[off+nv>>1] |= uint64(uint32(len(f.sbytes))) << (32 * uint(nv&1))
		default:
			boxed = append(boxed, col.boxed()...)
		}
		off += frozenValueWords(col)
	}
	if boxed != nil {
		f.boxed = &boxed
	}
	f.hidx.Store(hidx)
	return f
}

// frozenForm returns col in the physical representation the freeze pass gives
// it: the representation its fill dictates ([edgePropColumn.reshaped]), then
// frame-of-reference packed when it is a narrow dense date column
// ([edgePropColumn.maybePackDate]). An already-packed column is kept, so a
// repeated freeze is idempotent. These are the rules of
// [edgePropCols.compactHot]; the result may alias col's backings and is only
// read.
func (col *edgePropColumn) frozenForm() edgePropColumn {
	out := *col
	if !out.packedDate {
		out = out.reshaped()
	}
	if p, ok := out.maybePackDate(); ok {
		out = p
	}
	return out
}

// freeze returns the frozen form of the block, or nil when it has no column
// or cannot be encoded (see [freezeEdgeProps]).
func (c *edgePropCols) freeze() *edgePropFrozen {
	if c == nil || len(c.cols) == 0 {
		return nil
	}
	var buf [16]edgePropColumn
	cols := buf[:0]
	if len(c.cols) > len(buf) {
		cols = make([]edgePropColumn, 0, len(c.cols))
	}
	var tmp edgePropColumn
	for i := range c.cols {
		cols = append(cols, c.colAt(i, &tmp).frozenForm())
	}
	return freezeEdgeProps(cols, c.length, c.hidx.Load())
}

// --- thaw -------------------------------------------------------------------

// thaw returns the write form of the block. Read-only regions are aliased,
// capacity-clipped so that an append reallocates: the uint64 value backings,
// the validity bitmaps and the boxed cells. Every write-form mutation copies a
// column before writing it ([edgePropColumn.cloneCol]), so no write reaches
// them. The int32 index and day backings and the []string backings are
// rebuilt; each string still aliases sbytes. The handle-to-slot index is
// carried: the slots do not move.
func (f *edgePropFrozen) thaw() *edgePropCols {
	if f == nil {
		return nil
	}
	n := f.ncols()
	out := &edgePropCols{length: f.lenOrZero(), cols: make([]edgePropColumn, n)}
	out.hidx.Store(f.hidx.Load())
	for i := range n {
		c := f.col(i)
		out.cols[i] = f.thawCol(&c)
	}
	return out
}

// thawCol returns the write-form column of c.
func (f *edgePropFrozen) thawCol(c *frozenCol) edgePropColumn {
	col := edgePropColumn{
		key:        c.key,
		kind:       c.kind,
		length:     c.length,
		sparse:     c.flags&frozenSparse != 0,
		packedDate: c.flags&frozenPacked != 0,
		forMin:     c.forMin,
		forWidth:   c.forWidth,
	}
	if c.flags&frozenHasValid != 0 {
		e := c.validOff + words(c.length)
		col.valid = f.words[c.validOff:e:e]
	}
	if col.sparse {
		col.idx = make([]int32, c.nv)
		for k := range col.idx {
			col.idx[k] = int32(half(f.words, c.idxOff, k))
		}
	}
	switch col.backing() {
	case backingNums:
		if c.nv > 0 || !col.packedDate {
			e := c.valOff + c.nv
			col.setNums(f.words[c.valOff:e:e])
		}
	case backingDays:
		ds := make([]int32, c.nv)
		for k := range ds {
			ds[k] = int32(half(f.words, c.valOff, k))
		}
		col.setDays(ds)
	case backingStrs:
		ss := make([]string, c.nv)
		for k := range ss {
			ss[k] = f.str(c.valOff, k)
		}
		col.setStrs(ss)
	default:
		if c.nv > 0 { // a block whose boxed columns hold no cell has no boxed tail
			e := c.base + c.nv
			col.setBoxed((*f.boxed)[c.base:e:e])
		}
	}
	return col
}

// --- adjlist.AuxColumn implementation -------------------------------------

// GrowSlot thaws the block and grows the write form; see
// [edgePropCols.GrowSlot].
func (f *edgePropFrozen) GrowSlot(oldLen int) adjlist.AuxColumn {
	if f == nil {
		return nil
	}
	return f.thaw().GrowSlot(oldLen)
}

// GrowSlotWithValue thaws the block and appends to the write form; see
// [edgePropCols.GrowSlotWithValue]. The thawed block then serves later
// appends in O(1) amortised until the next freeze.
func (f *edgePropFrozen) GrowSlotWithValue(oldLen int, payload any) adjlist.AuxColumn {
	if f == nil {
		return (*edgePropCols)(nil).GrowSlotWithValue(oldLen, payload)
	}
	return f.thaw().GrowSlotWithValue(oldLen, payload)
}

// CompactSlot thaws the block and excises the slot from the write form; see
// [edgePropCols.CompactSlot].
func (f *edgePropFrozen) CompactSlot(idx int) adjlist.AuxColumn {
	if f == nil {
		return nil
	}
	return f.thaw().CompactSlot(idx)
}

// Compact returns the receiver: a frozen block is already exactly sized and
// packed.
func (f *edgePropFrozen) Compact() adjlist.AuxColumn {
	if f == nil {
		return nil
	}
	return f
}

// --- read view ----------------------------------------------------------------

// edgePropsView is the read handle of an entry's property block, in either
// form: h is set for the write form, f for the frozen form, neither for no
// block. It is a value of two pointers, so a read dispatches on a nil test
// rather than through an interface. It is safe for concurrent use: both forms
// are immutable once published.
type edgePropsView struct {
	h *edgePropCols
	f *edgePropFrozen
}

// propsOf returns the read view of an entry's aux column.
func propsOf(aux adjlist.AuxColumn) edgePropsView {
	switch b := aux.(type) {
	case *edgePropCols:
		return edgePropsView{h: b}
	case *edgePropFrozen:
		return edgePropsView{f: b}
	}
	return edgePropsView{}
}

// none reports whether the entry has no block.
func (v edgePropsView) none() bool { return v.h == nil && v.f == nil }

// lenOrZero returns the block's slot count, 0 without a block.
func (v edgePropsView) lenOrZero() int {
	if v.f != nil {
		return v.f.lenOrZero()
	}
	return v.h.lenOrZero()
}

// get is [edgePropCols.get] on either form.
func (v edgePropsView) get(keyID PropertyKeyID, slot int) (PropertyValue, bool) {
	if v.f != nil {
		return v.f.get(keyID, slot)
	}
	return v.h.get(keyID, slot)
}

// forEachAt is [edgePropCols.forEachAt] on either form.
func (v edgePropsView) forEachAt(slot int, fn func(key PropertyKeyID, v PropertyValue)) {
	if v.f != nil {
		v.f.forEachAt(slot, fn)
		return
	}
	v.h.forEachAt(slot, fn)
}

// keyPresentAt is [edgePropCols.keyPresentAt] on either form.
func (v edgePropsView) keyPresentAt(keyID PropertyKeyID, slot int) bool {
	if v.f != nil {
		return v.f.keyPresentAt(keyID, slot)
	}
	return v.h.keyPresentAt(keyID, slot)
}

// slotKind is [edgePropCols.slotKind] on either form.
func (v edgePropsView) slotKind(keyID PropertyKeyID, slot int) (PropertyKind, bool) {
	if v.f != nil {
		return v.f.slotKind(keyID, slot)
	}
	return v.h.slotKind(keyID, slot)
}

// slotHasAny reports whether any property is present on slot.
func (v edgePropsView) slotHasAny(slot int) bool {
	if v.f != nil {
		return v.f.slotHasAny(slot)
	}
	if v.h == nil {
		return false
	}
	var tmp edgePropColumn
	for i := range v.h.cols {
		if v.h.colAt(i, &tmp).slotValid(slot) {
			return true
		}
	}
	return false
}

// hidxRef returns the block's handle-to-slot index cell, nil without a block.
func (v edgePropsView) hidxRef() *atomic.Pointer[handleSlotIndex] {
	if v.f != nil {
		return &v.f.hidx
	}
	return v.h.hidxRef()
}

// hidxRef returns the block's handle-to-slot index cell, nil for a nil block.
func (c *edgePropCols) hidxRef() *atomic.Pointer[handleSlotIndex] {
	if c == nil {
		return nil
	}
	return &c.hidx
}
