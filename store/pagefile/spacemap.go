package pagefile

import (
	"math/bits"
	"strconv"
)

// Space map (free-page map) helpers, docs/storage-format-v1.md §6.
//
// Group g of a file with a space map covers pages [g·G, (g+1)·G), G =
// [SpaceMapGroupPages]. Its SPACE_MAP page is page 2 when g = 0 and page g·G
// otherwise. Page g·G + i of the group is described by 2 bits at bit
// 2·(i mod 4) of byte 32 + i/4 — equivalently, by bits [2·(i mod 32),
// 2·(i mod 32) + 2) of the little-endian 8-byte word 4 + i/32. An all-zero map
// page is valid: every page of its group is FREE.
//
// The helpers are word-level so a writer holding the map page's exclusive
// latch loads the one word it changes, computes the new value, and publishes
// it with a sync/atomic store (§1.3).

// SpaceMapGroupPages is G, the number of pages one SPACE_MAP page describes.
const SpaceMapGroupPages = spaceMapGroupPages

// spaceMapFirstWord is the index of the first bitmap word (byte 32).
const spaceMapFirstWord = PageHeaderBytes / 8

// spaceMapWords is the number of bitmap words of a SPACE_MAP page.
const spaceMapWords = PageSize/8 - spaceMapFirstWord

// SpaceCode is the 2-bit state of one page in its space map (§6).
//
// SpaceCode is a plain value and safe for concurrent use.
type SpaceCode uint8

// The space-map codes of §6.
const (
	// SpaceFree: the page holds nothing and may be allocated.
	SpaceFree SpaceCode = 0
	// SpaceAllocated: the page is in use.
	SpaceAllocated SpaceCode = 1
	// SpaceOpen: a DYNAMIC page with at least 1/4 of its units free.
	SpaceOpen SpaceCode = 2
	// SpaceRetired: a B+tree page (dense.bin, index.bin) unlinked from its
	// tree, or a chain page (props.bin) of a statistics generation or a large
	// record version that is being dropped, and not yet free (§6). The allocator takes FREE
	// pages only, so it never hands out a RETIRED page.
	SpaceRetired SpaceCode = 3
)

// Valid reports whether c is a code of format v1 (0–3).
func (c SpaceCode) Valid() bool { return c <= SpaceRetired }

// String returns the §6 name of c.
func (c SpaceCode) String() string {
	switch c {
	case SpaceFree:
		return "FREE"
	case SpaceAllocated:
		return "ALLOCATED"
	case SpaceOpen:
		return "OPEN"
	case SpaceRetired:
		return "RETIRED"
	}
	return "SpaceCode(" + strconv.Itoa(int(c)) + ")"
}

// HasSpaceMap reports whether files of kind k carry SPACE_MAP pages: props,
// dense, index and undo (§6). Node and relationship pages are addressed by id
// and are not allocated through a space map.
func (k FileKind) HasSpaceMap() bool { return k.hasSpaceMap() }

// SpaceMapPageOf returns the SPACE_MAP page number of group g.
func SpaceMapPageOf(g uint64) uint64 {
	if g == 0 {
		return spaceMapGroup0Page
	}
	return g * spaceMapGroupPages
}

// SpaceMapLocate returns the group of page pageNo in a file of kind k, the
// SPACE_MAP page of that group, and the page's index within the group (the
// MAP_SET pageInGroup operand, §14.4). ok is false when k has no space map or
// pageNo exceeds the 48-bit page range.
func SpaceMapLocate(k FileKind, pageNo uint64) (group, mapPage uint64, pageInGroup uint32, ok bool) {
	if !k.hasSpaceMap() || pageNo > maxPageNo {
		return 0, 0, 0, false
	}
	group = pageNo / spaceMapGroupPages
	return group, SpaceMapPageOf(group), uint32(pageNo % spaceMapGroupPages), true
}

// SpaceMapField returns the word index within the SPACE_MAP page and the bit
// shift of the 2-bit field of page index pageInGroup. ok is false for an
// index at or above G.
func SpaceMapField(pageInGroup uint32) (word int, shift uint, ok bool) {
	if pageInGroup >= spaceMapGroupPages {
		return 0, 0, false
	}
	return spaceMapFirstWord + int(pageInGroup/32), uint(2 * (pageInGroup % 32)), true
}

// SpaceCodeAt returns the code stored at shift in the bitmap word w.
func SpaceCodeAt(w uint64, shift uint) SpaceCode {
	return SpaceCode((w >> shift) & 3)
}

// WithSpaceCode returns w with the field at shift set to c.
func WithSpaceCode(w uint64, shift uint, c SpaceCode) uint64 {
	return w&^(3<<shift) | uint64(c&3)<<shift
}

// SpaceMapHeader returns the common header of the SPACE_MAP page of group g
// (pageType SPACE_MAP, owner g, no hole, page LSN 0, CRC 0). A writer that
// sets the first code of an all-zero map page stores these header words in the
// same exclusive section, so the page validates once written (§4.4); the
// caller then sets the page LSN, and the write-back sets the checksum.
func SpaceMapHeader(g uint64) PageHeader {
	return PageHeader{Type: PageTypeSpaceMap, FormatVersion: PageFormatVersion, Owner: g}
}

// IsReservedPage reports whether pageNo of a file of kind k is a fixed
// position of §5.3 (file header, meta page, SPACE_MAP pages, root or undo
// directory pages), which the allocator never returns.
func IsReservedPage(k FileKind, pageNo uint64) bool {
	_, fixed := fixedPageType(k, pageNo)
	return fixed
}

// firstFreeField returns the index (0–31) of the first FREE field of word w
// at or above field index from, and false when there is none.
func firstFreeField(w uint64, from uint) (uint, bool) {
	const lowBits = 0x5555555555555555
	free := ^(w | w>>1) & lowBits // bit 2i set iff field i is 00
	if from > 0 {
		free &^= uint64(1)<<(2*from) - 1
	}
	if free == 0 {
		return 0, false
	}
	return uint(bits.TrailingZeros64(free)) / 2, true
}
