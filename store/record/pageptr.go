package record

import (
	"encoding/binary"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// PagePtr is a reference to a byte position in a data file (§1.6):
// pageNo << 16 | byteOffset, with a 48-bit page number and a 16-bit offset
// below [pagefile.PageSize]. The zero PagePtr is null (page 0 is the file
// header and never a target). The file is implied by the field holding it.
//
// PagePtr is a plain value and safe for concurrent use.
type PagePtr uint64

// maxPageNo is the largest page number a PagePtr carries (§1.6).
const maxPageNo = uint64(1)<<48 - 1

// MakePagePtr returns the PagePtr of byte off of page. ok is false when page
// exceeds 48 bits or off is not below [pagefile.PageSize].
func MakePagePtr(page uint64, off uint16) (p PagePtr, ok bool) {
	if page > maxPageNo || int(off) >= pagefile.PageSize {
		return 0, false
	}
	return PagePtr(page<<16 | uint64(off)), true
}

// Page returns the page number of p.
func (p PagePtr) Page() uint64 { return uint64(p) >> 16 }

// Offset returns the byte offset of p within its page.
func (p PagePtr) Offset() uint16 { return uint16(p) } //nolint:gosec // G115: the low 16 bits by definition (§1.6)

// IsNull reports whether p is the null reference.
func (p PagePtr) IsNull() bool { return p == 0 }

// ChainRefBytes is the encoded size of a [ChainRef]: chainRef u64 and
// totalBytes u64 (§8.3, §8.4).
const ChainRefBytes = 16

// ChainRef references an overflow chain in props.bin (§10.3): the PagePtr of
// its first page (byte offset 0) and the number of bytes it holds. It is the
// 16-byte form stored for an out-of-line value (§8.4) and for a chained label
// list or property block (§8.3).
//
// A packed chain (§10.5, format 1.1) is referenced by the dynRef of its head
// run instead (a byte offset other than 0): the run holds the first
// Total mod [ChainPayloadBytes] bytes and the page that continues the chain;
// see [ChainRef.Packed].
//
// ChainRef is a plain value and safe for concurrent use.
type ChainRef struct {
	// Ptr is PagePtr(firstPage, 0), or the head run's dynRef of a packed
	// chain.
	Ptr PagePtr
	// Total is the number of bytes the chain holds.
	Total uint64
}

// Page returns the chain's first page, or the page of a packed chain's head
// run.
func (r ChainRef) Page() uint64 { return r.Ptr.Page() }

// Packed reports whether r names a packed chain: a head run in a dynamic page
// followed by whole chain pages (§10.5).
func (r ChainRef) Packed() bool { return r.Ptr.Offset() != 0 }

// AppendChainRef appends the 16-byte encoding of r (chainRef u64, totalBytes
// u64, little-endian) to dst.
func AppendChainRef(dst []byte, r ChainRef) []byte {
	dst = binary.LittleEndian.AppendUint64(dst, uint64(r.Ptr))
	return binary.LittleEndian.AppendUint64(dst, r.Total)
}

// DecodeChainRef decodes the 16-byte chain reference at the head of b and
// checks its form: a length in [1, [MaxValueBytes]] and either byte offset 0
// with a first page that is not a reserved position of props.bin (§5.3), or —
// a packed chain — a run start whose length leaves a head of 1 to
// [MaxChainHeadBytes] bytes (§10.5). Whether the page
// lies inside the file is checked when the chain is read. A failed check
// returns an error wrapping [ErrCorrupt].
func DecodeChainRef(b []byte) (ChainRef, error) {
	if len(b) < ChainRefBytes {
		return ChainRef{}, corrupt("short chain reference")
	}
	r := ChainRef{
		Ptr:   PagePtr(binary.LittleEndian.Uint64(b)),
		Total: binary.LittleEndian.Uint64(b[8:]),
	}
	if err := r.check(); err != nil {
		return ChainRef{}, err
	}
	return r, nil
}

// check validates the form of r (see [DecodeChainRef]).
func (r ChainRef) check() error {
	if r.Packed() {
		if _, unit, ok := runLocation(r.Ptr); !ok || unit >= DynUnitsPerPage {
			return corrupt("packed chain reference does not name a run")
		}
		if r.Total > MaxValueBytes {
			return corrupt("chain length out of range")
		}
		if _, ok := PackedHeadBytes(r.Total); !ok {
			return corrupt("packed chain length leaves no head run")
		}
		return nil
	}
	if r.Ptr.IsNull() || pagefile.IsReservedPage(pagefile.FileKindProps, r.Page()) {
		return corrupt("chain reference does not name a chain page")
	}
	if r.Total == 0 || r.Total > MaxValueBytes {
		return corrupt("chain length out of range")
	}
	return nil
}
