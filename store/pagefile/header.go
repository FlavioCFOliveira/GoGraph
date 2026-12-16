package pagefile

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// PageHeader is the decoded 32-byte common header present at offset 0 of
// every page (docs/storage-format-v1.md §4.1). Field order in memory is not
// the on-disk order; the codec fixes the byte layout.
//
// A PageHeader is a plain value: it is safe for concurrent use once built, and
// decoding or encoding one never touches shared state.
type PageHeader struct {
	// LSN is the pageLSN: the end position of the last WAL record applied to
	// the page; 0 when no record ever modified it (§4.1, §14.1).
	LSN uint64
	// Owner is the type-specific owner id (§4.2); 0 when unused.
	Owner uint64
	// CRC is the stored crc32c field (§4.3).
	CRC uint32
	// Flags is the pageFlags field; 0 in format v1.
	Flags uint16
	// Lower is the start of the free hole; 0 when the type has no hole.
	Lower uint16
	// Upper is the exclusive end of the free hole; 0 when there is no hole.
	Upper uint16
	// ItemCount is the number of entries or records; 0 when unused.
	ItemCount uint16
	// Reserved is the trailing u16 at offset 30; 0 in format v1.
	Reserved uint16
	// Type is the pageType byte (§4.2).
	Type PageType
	// FormatVersion is the formatVersion byte; [PageFormatVersion] in v1.
	FormatVersion uint8
}

// errShortHeader is returned when a buffer is too short to hold a header.
var errShortHeader = fmt.Errorf("%w: buffer shorter than the page header", ErrCorrupt)

// DecodeHeader decodes the common header from the first [PageHeaderBytes]
// bytes of b. It performs no validation beyond the length check and has no
// side effect, so it is safe on a goroutine-local copy taken by an optimistic
// section; structural checks are [PageHeader.Validate]'s job.
func DecodeHeader(b []byte) (PageHeader, error) {
	if len(b) < PageHeaderBytes {
		return PageHeader{}, errShortHeader
	}
	b = b[:PageHeaderBytes:PageHeaderBytes]
	return PageHeader{
		LSN:           binary.LittleEndian.Uint64(b[offLSN:]),
		CRC:           binary.LittleEndian.Uint32(b[offCRC:]),
		Type:          PageType(b[offType]),
		FormatVersion: b[offVersion],
		Flags:         binary.LittleEndian.Uint16(b[offFlags:]),
		Owner:         binary.LittleEndian.Uint64(b[offOwner:]),
		Lower:         binary.LittleEndian.Uint16(b[offLower:]),
		Upper:         binary.LittleEndian.Uint16(b[offUpper:]),
		ItemCount:     binary.LittleEndian.Uint16(b[offItemCount:]),
		Reserved:      binary.LittleEndian.Uint16(b[offReserved:]),
	}, nil
}

// EncodeHeader writes h into the first [PageHeaderBytes] bytes of b,
// including h.CRC as given. Callers that build a page for write-back set the
// LSN first and then call [SetCRC] on the stable image (§4.3).
func EncodeHeader(h PageHeader, b []byte) error {
	if len(b) < PageHeaderBytes {
		return errShortHeader
	}
	b = b[:PageHeaderBytes:PageHeaderBytes]
	binary.LittleEndian.PutUint64(b[offLSN:], h.LSN)
	binary.LittleEndian.PutUint32(b[offCRC:], h.CRC)
	b[offType] = byte(h.Type)
	b[offVersion] = h.FormatVersion
	binary.LittleEndian.PutUint16(b[offFlags:], h.Flags)
	binary.LittleEndian.PutUint64(b[offOwner:], h.Owner)
	binary.LittleEndian.PutUint16(b[offLower:], h.Lower)
	binary.LittleEndian.PutUint16(b[offUpper:], h.Upper)
	binary.LittleEndian.PutUint16(b[offItemCount:], h.ItemCount)
	binary.LittleEndian.PutUint16(b[offReserved:], h.Reserved)
	return nil
}

// HeaderFromWords decodes the header from its four little-endian 8-byte words
// (§1.2), as an optimistic section loads them with sync/atomic 64-bit loads
// (§1.3). Narrow fields are extracted by shift. Like [DecodeHeader] it does
// not validate.
//
//nolint:gosec // G115: each narrowing conversion extracts one header field from its word by design (§1.2); truncation is the intended semantics.
func HeaderFromWords(w [4]uint64) PageHeader {
	return PageHeader{
		LSN:           w[0],
		CRC:           uint32(w[1]),
		Type:          PageType(w[1] >> 32),
		FormatVersion: uint8(w[1] >> 40),
		Flags:         uint16(w[1] >> 48),
		Owner:         w[2],
		Lower:         uint16(w[3]),
		Upper:         uint16(w[3] >> 16),
		ItemCount:     uint16(w[3] >> 32),
		Reserved:      uint16(w[3] >> 48),
	}
}

// Words returns h as the four little-endian 8-byte words of §1.2, the form a
// writer holding the exclusive latch publishes with sync/atomic 64-bit stores
// (§1.3). Words and [HeaderFromWords] are exact inverses, and word i equals
// binary.LittleEndian.Uint64 of bytes [8i, 8i+8) written by [EncodeHeader].
func (h PageHeader) Words() [4]uint64 {
	return [4]uint64{
		h.LSN,
		uint64(h.CRC) | uint64(h.Type)<<32 | uint64(h.FormatVersion)<<40 | uint64(h.Flags)<<48,
		h.Owner,
		uint64(h.Lower) | uint64(h.Upper)<<16 | uint64(h.ItemCount)<<32 | uint64(h.Reserved)<<48,
	}
}

// errInvalidFileKind is returned by Validate for a caller-supplied kind
// outside §3.1; it is a programming error, not page corruption.
var errInvalidFileKind = errors.New("pagefile: invalid file kind")

// Validate runs the generic structural checks of §4.4 on a header decoded
// from page pageNo of a file of kind k. Callers run it once, under the
// exclusive latch that fills the frame, after [VerifyCRC] has accepted a
// non-zero page; never inside an optimistic section (3392 R8).
//
// It checks: the type is allowed in the file (§4.2) and matches the position
// (§5.3, in both directions); formatVersion is [PageFormatVersion]; pageFlags
// and the reserved field are 0; owners fixed by position or type are correct;
// a type without a hole has lower = upper = 0; a type with a hole has both 0,
// or a hole starting at or after its type header with
// lower ≤ upper ≤ [PageSize], both multiples of 8; itemCount is within the
// type's structural maximum. Type-specific invariants (§6–§13) belong to the
// type codecs. A failed check returns a *[CorruptError].
func (h PageHeader) Validate(k FileKind, pageNo uint64) error {
	if !k.Valid() {
		return errInvalidFileKind
	}
	if h.FormatVersion != PageFormatVersion {
		return corrupt(k, pageNo, "unsupported page format version")
	}
	if h.Flags != 0 || h.Reserved != 0 {
		return corrupt(k, pageNo, "reserved header field is not zero")
	}
	if !h.Type.allowedIn(k) {
		return corrupt(k, pageNo, "page type not allowed in this file")
	}
	if want, fixed := fixedPageType(k, pageNo); fixed {
		if h.Type != want {
			return corrupt(k, pageNo, "page type does not match its reserved position")
		}
	} else if h.Type.positional() {
		return corrupt(k, pageNo, "positional page type outside its reserved position")
	}
	switch h.Type {
	case PageTypeSpaceMap:
		group := uint64(0)
		if pageNo != spaceMapGroup0Page {
			group = pageNo / spaceMapGroupPages
		}
		if h.Owner != group {
			return corrupt(k, pageNo, "space-map owner is not its group number")
		}
	case PageTypeRootDirectory:
		// Directory page index; the position check above bounds pageNo.
		if h.Owner != pageNo-rootDirFirstPage {
			return corrupt(k, pageNo, "directory owner is not its page index")
		}
	case PageTypeUndoDirectory:
		if h.Owner != pageNo-undoDirFirstPage {
			return corrupt(k, pageNo, "directory owner is not its page index")
		}
	}
	lay := layoutOf(h.Type)
	if lay.ownerZero && h.Owner != 0 {
		return corrupt(k, pageNo, "owner must be zero for this page type")
	}
	lower, upper := h.Lower, h.Upper
	switch {
	case lower == 0 && upper == 0:
	case !lay.hasHole:
		return corrupt(k, pageNo, "free-hole bounds set on a page type without a hole")
	case lower < lay.minLower || lower > upper || upper > PageSize:
		return corrupt(k, pageNo, "free-hole bounds out of range")
	case lower%8 != 0 || upper%8 != 0:
		return corrupt(k, pageNo, "free-hole bounds not 8-byte aligned")
	}
	if h.ItemCount > lay.maxItems {
		return corrupt(k, pageNo, "item count exceeds the page type capacity")
	}
	return nil
}
