package record

import (
	"encoding/binary"
	"math/bits"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Dynamic page layout (docs/storage-format-v1.md §10.1, §10.2):
//
//	bytes 0–31    common header, pageType DYNAMIC, itemCount = runs in page
//	bytes 32–63   unit bitmap: bit u set when unit u is used; bit 255 = 0
//	bytes 64–…    255 units of 64 bytes; unit u at 64 + 64·u
//
// A run occupies contiguous units of one page; its 16-byte header (ownerID
// u64, unitCount u16, payloadBytes u16, ownerKind u8, 3 reserved bytes) is
// followed by the payload, zero-padded. dynRef = PagePtr(page, 64 + 64·first).
const (
	// DynUnitBytes is the size of a unit.
	DynUnitBytes = pagefile.DynUnitBytes
	// DynUnitsPerPage is the number of units of a dynamic page (§2.2).
	DynUnitsPerPage = 255
	// DynRunHeaderBytes is the size of a run header.
	DynRunHeaderBytes = 16
	// MaxRunPayloadBytes is the largest run payload (§2.2): the largest
	// record image.
	MaxRunPayloadBytes = pagefile.MaxRecordImageBytes
	// DynOpenMinFreeUnits is the free-unit count at or above which a
	// dynamic page is OPEN in the space map, else ALLOCATED (§10.2:
	// DynOpenFraction 1/4).
	DynOpenMinFreeUnits = 64

	dynBitmapWord  = pagefile.PageHeaderBytes / 8 // word 4
	dynBitmapWords = 4
	dynUnitsOff    = 64
	dynUnitWords   = DynUnitBytes / 8
	// dynHeadWords is the common header plus the bitmap: the words every
	// dynamic-page section copies.
	dynHeadWords = dynBitmapWord + dynBitmapWords
	// maxRunWords is the largest run in words: header and largest payload.
	maxRunWords = (DynRunHeaderBytes + MaxRunPayloadBytes) / 8
)

// Units 0–254 fill the page exactly after its 64-byte head.
var _ = [1]struct{}{}[dynUnitsOff+DynUnitsPerPage*DynUnitBytes-pagefile.PageSize]

// OwnerKind is the ownerKind byte of a run header (§10.1).
//
// OwnerKind is a plain value and safe for concurrent use.
type OwnerKind uint8

// Run owner kinds.
const (
	// OwnerNode is a node body.
	OwnerNode OwnerKind = 1
	// OwnerRel is a relationship body.
	OwnerRel OwnerKind = 2
	// OwnerChain is the head run of a packed chain (§10.5, format 1.1): the
	// ownerID is the chain's owner.
	OwnerChain OwnerKind = 3
)

// RunUnits returns the number of units a run with payload bytes occupies.
func RunUnits(payload int) int {
	return (DynRunHeaderBytes + payload + DynUnitBytes - 1) / DynUnitBytes
}

// makeRunRef returns the dynRef of the run starting at unit of page.
func makeRunRef(page uint64, unit int) PagePtr {
	return PagePtr(page<<16 | uint64(dynUnitsOff+unit*DynUnitBytes)) //nolint:gosec // G115: unit < 255
}

// runLocation returns the page and first unit of dynRef ref, and false when
// its form is not a run start of a props.bin page that may hold runs (§1.6,
// §5.3, §10.1). Whether the page lies inside the file is checked by the
// reader before it touches the page.
func runLocation(ref PagePtr) (page uint64, unit int, ok bool) {
	off := int(ref.Offset())
	page = ref.Page()
	if off < dynUnitsOff || (off-dynUnitsOff)%DynUnitBytes != 0 || page == 0 ||
		pagefile.IsReservedPage(pagefile.FileKindProps, page) {
		return 0, 0, false
	}
	return page, (off - dynUnitsOff) / DynUnitBytes, true
}

// runWord returns the index of the first word of unit u.
func runWord(u int) int { return dynUnitsOff/8 + u*dynUnitWords }

// runHeader is a decoded run header.
type runHeader struct {
	owner   uint64
	units   int
	payload int
	kind    OwnerKind
}

// words encodes h.
func (h runHeader) words() [2]uint64 {
	return [2]uint64{h.owner, uint64(h.units) | uint64(h.payload)<<16 | uint64(h.kind)<<32} //nolint:gosec // G115: units <= 255, payload <= MaxRunPayloadBytes
}

// decodeRunHeader decodes and checks a run header at first unit unit:
// reserved bytes zero, a known owner kind, a payload within
// [MaxRunPayloadBytes], and a unit count that holds the payload and stays
// inside the page.
func decodeRunHeader(w0, w1 uint64, unit int) (runHeader, error) {
	h := runHeader{
		owner:   w0,
		units:   int(w1 & 0xFFFF),
		payload: int((w1 >> 16) & 0xFFFF),
		kind:    OwnerKind(w1 >> 32), //nolint:gosec // G115: byte 12 by definition (§10.1)
	}
	switch {
	case w1>>40 != 0:
		return runHeader{}, corrupt("run header reserved bytes set")
	case h.kind != OwnerNode && h.kind != OwnerRel && h.kind != OwnerChain:
		return runHeader{}, corrupt("run owner kind unknown")
	case h.payload > MaxRunPayloadBytes:
		return runHeader{}, corrupt("run payload above the record image cap")
	case h.units < RunUnits(h.payload) || h.units > DynUnitsPerPage-unit:
		return runHeader{}, corrupt("run unit count does not hold its payload or leaves the page")
	}
	return h, nil
}

// dynBitmap is the unit bitmap of a dynamic page, as four words.
type dynBitmap [dynBitmapWords]uint64

// valid reports whether bit 255, which names no unit, is clear: the page is
// not retired (RETIRED, DYN_RETIRE; storage format amendment, sprint 382
// DECISION 542).
func (b *dynBitmap) valid() bool { return b[3]>>63 == 0 }

// dynRetiredBit is bit 255 of the bitmap (bit 63 of its word 3): the page was
// retired empty and returned to FREE in the space map.
const dynRetiredBit = uint64(1) << 63

// retired reports whether the bitmap marks a retired page: bit 255 set and
// every unit bit clear.
func (b *dynBitmap) retired() bool {
	return b[0] == 0 && b[1] == 0 && b[2] == 0 && b[3] == dynRetiredBit
}

// freeUnits returns the number of free units.
func (b *dynBitmap) freeUnits() int {
	used := 0
	for _, w := range b {
		used += bits.OnesCount64(w)
	}
	return DynUnitsPerPage - used
}

// used reports whether unit u is used.
func (b *dynBitmap) used(u int) bool { return b[u/64]>>(u%64)&1 != 0 }

// spanIs reports whether every unit of [first, first+n) is used (want true)
// or free (want false). The span must lie inside the page. It tests one mask
// per bitmap word the span covers, not one bit per unit: every run read
// checks its span (task 3604).
func (b *dynBitmap) spanIs(first, n int, want bool) bool {
	for n > 0 {
		w, off := first/64, first%64
		k := min(n, 64-off)
		mask := ^uint64(0) >> (64 - k) << off
		got := b[w] & mask
		if want && got != mask || !want && got != 0 {
			return false
		}
		first += k
		n -= k
	}
	return true
}

// set marks [first, first+n) used or free.
func (b *dynBitmap) set(first, n int, used bool) {
	for u := first; u < first+n; u++ {
		if used {
			b[u/64] |= 1 << (u % 64)
		} else {
			b[u/64] &^= 1 << (u % 64)
		}
	}
}

// findSpan returns the first unit of the lowest run of n free units (first
// fit), bounded by the 255 units of the page.
func (b *dynBitmap) findSpan(n int) (int, bool) {
	run := 0
	for u := range DynUnitsPerPage {
		if b.used(u) {
			run = 0
			continue
		}
		run++
		if run == n {
			return u - n + 1, true
		}
	}
	return 0, false
}

// dynHead is the decoded head of a dynamic page: common header and bitmap.
type dynHead struct {
	hdr pagefile.PageHeader
	bm  dynBitmap
}

// decodeDynHead decodes the eight head words of page. zeroOK accepts an
// all-zero head (a page never written, about to be initialised).
func decodeDynHead(w *[dynHeadWords]uint64, page uint64, zeroOK bool) (dynHead, error) {
	h := dynHead{hdr: pagefile.HeaderFromWords([4]uint64(w[:4]))}
	copy(h.bm[:], w[dynBitmapWord:])
	if zeroOK && h.hdr.Type == pagefile.PageTypeNone {
		for _, v := range w[1:] {
			if v != 0 {
				return dynHead{}, dynCorrupt(page, "uninitialised dynamic page is not zero")
			}
		}
		return h, nil
	}
	if err := checkDynHead(w, page); err != nil {
		return dynHead{}, err
	}
	return h, nil
}

// checkDynHead validates the eight head words of an initialised dynamic page
// in place: the checks [decodeDynHead] makes when the page must be
// initialised, without building the decoded head.
func checkDynHead(w *[dynHeadWords]uint64, page uint64) error {
	hdr := pagefile.HeaderFromWords([4]uint64(w[:4]))
	bm := (*dynBitmap)(w[dynBitmapWord:])
	switch {
	case hdr.Type != pagefile.PageTypeDynamic || hdr.FormatVersion != pagefile.PageFormatVersion:
		return dynCorrupt(page, "run reference to a page that is not a dynamic page")
	case hdr.Lower != 0 || hdr.Upper != 0 || hdr.Owner != 0 || hdr.ItemCount > DynUnitsPerPage:
		return dynCorrupt(page, "dynamic page header fields out of range")
	case bm.retired() && hdr.ItemCount == 0:
		return dynCorrupt(page, "dynamic page is retired")
	case !bm.valid():
		return dynCorrupt(page, "dynamic page bitmap bit 255 set")
	}
	return nil
}

// dynHeaderWords returns the common header of an empty dynamic page.
func dynHeaderWords() [4]uint64 {
	return pagefile.PageHeader{Type: pagefile.PageTypeDynamic, FormatVersion: pagefile.PageFormatVersion}.Words()
}

// withItemCount returns header word 3 with itemCount n (lower and upper stay
// 0 for a dynamic page, §4.2).
func withItemCount(w3 uint64, n int) uint64 {
	return w3&^(0xFFFF<<32) | uint64(n)<<32 //nolint:gosec // G115: n <= 255
}

// appendRunBytes appends the run header h and payload, zero-padded to 8
// bytes, to dst: the bytes a PUT op writes at the run's offset.
func appendRunBytes(dst []byte, h runHeader, payload []byte) []byte {
	w := h.words()
	dst = binary.LittleEndian.AppendUint64(dst, w[0])
	dst = binary.LittleEndian.AppendUint64(dst, w[1])
	return appendPad(append(dst, payload...))
}

// dynCorrupt returns the *pagefile.CorruptError of props.bin page page.
func dynCorrupt(page uint64, reason string) error {
	return &pagefile.CorruptError{File: pagefile.FileKindProps, Page: page, Reason: reason}
}
