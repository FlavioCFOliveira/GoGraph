// Package csrfile defines the on-disk binary format used by
// GoGraph's Tier 2 (out-of-core, mmap-backed) CSR storage.
//
// The format is stable and versioned; the full specification lives
// at docs/csrfile-v1.md alongside this repository. Tier 2 readers
// mmap the file and reinterpret the aligned sections as typed
// []uint64 slices without parsing.
package csrfile

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
)

// Magic is the 4-byte file identifier: ASCII "GGCS".
var Magic = [4]byte{'G', 'G', 'C', 'S'}

// CurrentVersion is the format version emitted by this build.
const CurrentVersion uint16 = 1

// HeaderSize is the fixed byte length of the file header.
const HeaderSize = 64

// Alignment is the section alignment in bytes; every typed section
// starts at an offset that is a multiple of this value.
const Alignment = 64

// WeightKind tags the on-disk type of the weights section. It is an immutable
// scalar and its only method, [WeightKind.Size], reads nothing but the
// receiver, so it is safe for concurrent use.
type WeightKind uint8

// Supported weight kinds.
//
// The wire values are stable and additive: 0-4 are the original set and 5-6
// were added by rmp #2529 to reconcile csrfile with the snapshot writer, which
// already persisted the narrower widths. A file written by an older build
// therefore reads unchanged, and a file carrying a new kind is refused by an
// older reader with [ErrUnknownWeightKind] rather than misread.
const (
	WeightAbsent  WeightKind = 0
	WeightUint32  WeightKind = 1
	WeightUint64  WeightKind = 2
	WeightFloat32 WeightKind = 3
	WeightFloat64 WeightKind = 4
	// WeightUint8 is the 1-byte kind, carrying int8, uint8 and bool.
	WeightUint8 WeightKind = 5
	// WeightUint16 is the 2-byte kind, carrying int16 and uint16.
	WeightUint16 WeightKind = 6
)

// weightKindMax is the highest defined [WeightKind]. Every bound check reads it
// rather than naming a member, so adding a kind cannot leave a validation site
// behind — which is how the set came to be stated in two places that disagreed
// (rmp #2529).
const weightKindMax = WeightUint16

// Size returns the byte size of one weight value for k.
func (k WeightKind) Size() int {
	switch k {
	case WeightUint8:
		return 1
	case WeightUint16:
		return 2
	case WeightUint32, WeightFloat32:
		return 4
	case WeightUint64, WeightFloat64:
		return 8
	}
	return 0
}

// Errors surfaced by the format helpers.
var (
	// ErrBadMagic indicates the first four bytes are not Magic.
	ErrBadMagic = errors.New("csrfile: bad magic")
	// ErrUnsupportedVersion indicates a newer-than-build version.
	ErrUnsupportedVersion = errors.New("csrfile: unsupported version")
	// ErrUnsupportedByteOrder indicates a non-little-endian file.
	ErrUnsupportedByteOrder = errors.New("csrfile: unsupported byte order")
	// ErrUnknownWeightKind indicates an out-of-range WeightKind.
	ErrUnknownWeightKind = errors.New("csrfile: unknown weight kind")
	// ErrFileCorrupted indicates the tail CRC32C check failed.
	ErrFileCorrupted = errors.New("csrfile: file corrupted")
	// ErrHeaderTooShort indicates a short read while parsing the header.
	ErrHeaderTooShort = errors.New("csrfile: header too short")
	// ErrReaderClosed indicates an operation was attempted on a Reader
	// whose mmap has already been released by [Reader.Close].
	ErrReaderClosed = errors.New("csrfile: reader closed")
	// ErrHeaderInconsistent indicates the decoded header's counts and
	// offsets do not match the single canonical on-disk layout for
	// those counts (a malformed, hostile, or overflowing header). It
	// wraps [ErrFileCorrupted]: errors.Is(err, ErrFileCorrupted) is
	// true for any structural rejection, so callers that already test
	// for ErrFileCorrupted keep working.
	ErrHeaderInconsistent = fmt.Errorf("%w: header layout inconsistent", ErrFileCorrupted)
	// ErrNotRepresentable indicates an in-memory CSR whose section counts
	// have no representation in the on-disk format, so [WriteToFile] refuses
	// it rather than emitting a file it could never read back.
	//
	// It is the WRITE-side answer to the condition [Header.validate] answers
	// with [ErrHeaderInconsistent] on the read side: [Layout] returning a zero
	// totalBytes. The two are deliberately distinct errors because the two
	// inputs are — a file that may be corrupt or hostile on one side, the
	// caller's own oversized CSR on the other, which is not corruption and
	// must not be reported as it. What the two sides agree on is the VERDICT
	// (rmp #2744).
	ErrNotRepresentable = errors.New("csrfile: layout not representable on disk")
)

// Header is the in-memory representation of the 64-byte file
// preamble.
//
// A Header is a plain value, copied by value and immutable once returned by
// [Reader.Header] or [WriteToFile], so it is safe for concurrent reads by any
// number of goroutines. It holds no pointers or slices, so there is nothing a
// reader can alias or mutate.
type Header struct {
	Version   uint16
	Alignment uint8
	// NVertices is the number of uint64 entries in the vertices section — the
	// CSR offsets array — which under that convention is MaxNodeID+1.
	//
	// It is NOT a count of distinct vertices, and the difference is large rather
	// than off-by-one: measured on a graph with 4 distinct vertices and 4 edges,
	// NVertices is 257, because [graph.Mapper] spreads keys across 256 shards and
	// the offsets array spans the whole NodeID space including the gaps.
	//
	// A consumer that wants the NodeID space — the length of any per-vertex array
	// indexed by NodeID, such as the slice [search/extern.PageRank] returns — must
	// use NVertices-1. Trusting the field name instead is what made
	// TestPageRank_LDBCSf10_Soak permanently red from Sprint 65 until rmp #2256.
	// The name is kept because it is published API; the contract is stated here.
	NVertices      uint64
	NEdges         uint64
	Weight         WeightKind
	VerticesOffset uint64
	EdgesOffset    uint64
	WeightsOffset  uint64
	TailCRCOffset  uint64
}

// AlignUp rounds n up to the next multiple of alignment.
func AlignUp(n, alignment uint64) uint64 {
	mask := alignment - 1
	return (n + mask) &^ mask
}

// mulOverflow returns a*b and whether the multiplication overflowed
// uint64. It is the overflow-safe primitive used by [Layout] when
// the operands originate from untrusted on-disk header fields.
func mulOverflow(a, b uint64) (product uint64, overflowed bool) {
	hi, lo := bits.Mul64(a, b)
	return lo, hi != 0
}

// addOverflow returns a+b and whether the addition overflowed uint64.
func addOverflow(a, b uint64) (sum uint64, overflowed bool) {
	s, carry := bits.Add64(a, b, 0)
	return s, carry != 0
}

// alignUpOverflow rounds n up to the next multiple of alignment,
// reporting overflow. alignment is a power of two (the package-wide
// [Alignment] constant), so the rounding adds at most alignment-1.
func alignUpOverflow(n, alignment uint64) (aligned uint64, overflowed bool) {
	mask := alignment - 1
	s, of := addOverflow(n, mask)
	if of {
		return 0, true
	}
	return s &^ mask, false
}

// Layout computes the on-disk byte offsets and total size for a
// header populated with NVertices, NEdges, and Weight. It returns
// the header with offsets filled and the total file size including
// the trailing CRC32C uint32.
//
// All arithmetic is overflow-safe: when NVertices, NEdges, or the
// derived section sizes would overflow a uint64 (as a hostile or
// corrupted header can request), Layout returns the zero Header and
// a zero totalBytes. Callers — both the writer and [Header.validate]
// — must treat a zero totalBytes as "this header is not representable
// on disk" and reject it rather than proceeding with bogus offsets.
func Layout(nVertices, nEdges uint64, weight WeightKind) (header Header, totalBytes uint64) {
	if weight > weightKindMax {
		return Header{}, 0
	}
	header = Header{
		Version:   CurrentVersion,
		Alignment: Alignment,
		NVertices: nVertices,
		NEdges:    nEdges,
		Weight:    weight,
	}

	// VerticesOffset: AlignUp(HeaderSize) — both constants, cannot overflow.
	off := AlignUp(HeaderSize, Alignment)
	header.VerticesOffset = off

	// EdgesOffset = AlignUp(VerticesOffset + 8*NVertices).
	vBytes, of := mulOverflow(8, nVertices)
	if of {
		return Header{}, 0
	}
	off, of = addOverflow(off, vBytes)
	if of {
		return Header{}, 0
	}
	off, of = alignUpOverflow(off, Alignment)
	if of {
		return Header{}, 0
	}
	header.EdgesOffset = off

	// Next offset = AlignUp(EdgesOffset + 8*NEdges).
	eBytes, of := mulOverflow(8, nEdges)
	if of {
		return Header{}, 0
	}
	off, of = addOverflow(off, eBytes)
	if of {
		return Header{}, 0
	}
	off, of = alignUpOverflow(off, Alignment)
	if of {
		return Header{}, 0
	}

	if weight != WeightAbsent {
		header.WeightsOffset = off
		// AlignUp(WeightsOffset + Weight.Size()*NEdges).
		//nolint:gosec // G115: WeightKind.Size (format.go:61) is a total switch returning only 0,1,2,4,8; Layout rejects kind>weightKindMax at format.go:177, so the int is never negative
		wBytes, wof := mulOverflow(uint64(weight.Size()), nEdges)
		if wof {
			return Header{}, 0
		}
		off, wof = addOverflow(off, wBytes)
		if wof {
			return Header{}, 0
		}
		off, wof = alignUpOverflow(off, Alignment)
		if wof {
			return Header{}, 0
		}
	}
	header.TailCRCOffset = off

	// totalBytes = TailCRCOffset + 4 (the trailing CRC32C uint32).
	totalBytes, of = addOverflow(off, 4)
	if of {
		return Header{}, 0
	}
	return header, totalBytes
}

// layoutForWrite is [Layout] with its zero-totalBytes contract enforced, and is
// the writer's sole entry to Layout.
//
// Layout signals "these counts have no on-disk representation" by returning a
// ZERO Header alongside a zero totalBytes, and its godoc names TWO callers that
// must reject that rather than proceed: "the writer and [Header.validate]".
// Header.validate did; the csrfile access matrix of the former deterministic
// simulator (removed in rmp #3723) did; the writer read the zero totalBytes into
// a variable and carried on (rmp #2744).
//
// Proceeding was never merely untidy. The zero Header's VerticesOffset is 0, so
// the first thing writeSections computes is a padding run of
// VerticesOffset - HeaderSize, which underflows uint64 to 18446744073709551552
// and panics in make([]byte, n) with "makeslice: len out of range" — after the
// temp file has been created, and with no deferred cleanup to remove it. That
// panic is pinned by TestWriteSections_ZeroHeaderPanics, so this guard cannot
// be mistaken for decoration.
//
// The guard is unreachable through [WriteToFile] today: totalBytes only reaches
// zero on an arithmetic overflow needing on the order of 2^61 in-memory
// elements, or on a WeightKind out of range, which weightKindOf cannot produce.
// It is enforced rather than assumed because both of those are properties of
// OTHER code, and Layout's contract does not offer callers the choice.
func layoutForWrite(nVertices, nEdges uint64, weight WeightKind) (Header, uint64, error) {
	header, total := Layout(nVertices, nEdges, weight)
	if total == 0 {
		return Header{}, 0, fmt.Errorf("%w: NVertices=%d NEdges=%d weight=%d",
			ErrNotRepresentable, nVertices, nEdges, weight)
	}
	return header, total, nil
}

// EncodeHeader writes h into a fresh HeaderSize-byte slice.
func EncodeHeader(h Header) []byte {
	buf := make([]byte, HeaderSize)
	copy(buf[0:4], Magic[:])
	binary.LittleEndian.PutUint16(buf[4:6], h.Version)
	buf[6] = 0 // little-endian
	buf[7] = h.Alignment
	binary.LittleEndian.PutUint64(buf[8:16], h.NVertices)
	binary.LittleEndian.PutUint64(buf[16:24], h.NEdges)
	buf[24] = uint8(h.Weight)
	// 25..31 reserved (zero)
	binary.LittleEndian.PutUint64(buf[32:40], h.VerticesOffset)
	binary.LittleEndian.PutUint64(buf[40:48], h.EdgesOffset)
	binary.LittleEndian.PutUint64(buf[48:56], h.WeightsOffset)
	binary.LittleEndian.PutUint64(buf[56:64], h.TailCRCOffset)
	return buf
}

// DecodeHeader parses the first HeaderSize bytes into a Header.
func DecodeHeader(buf []byte) (Header, error) {
	if len(buf) < HeaderSize {
		return Header{}, ErrHeaderTooShort
	}
	if buf[0] != Magic[0] || buf[1] != Magic[1] || buf[2] != Magic[2] || buf[3] != Magic[3] {
		return Header{}, ErrBadMagic
	}
	version := binary.LittleEndian.Uint16(buf[4:6])
	if version > CurrentVersion {
		return Header{}, ErrUnsupportedVersion
	}
	if buf[6] != 0 {
		return Header{}, ErrUnsupportedByteOrder
	}
	kind := WeightKind(buf[24])
	if kind > weightKindMax {
		return Header{}, ErrUnknownWeightKind
	}
	return Header{
		Version:        version,
		Alignment:      buf[7],
		NVertices:      binary.LittleEndian.Uint64(buf[8:16]),
		NEdges:         binary.LittleEndian.Uint64(buf[16:24]),
		Weight:         kind,
		VerticesOffset: binary.LittleEndian.Uint64(buf[32:40]),
		EdgesOffset:    binary.LittleEndian.Uint64(buf[40:48]),
		WeightsOffset:  binary.LittleEndian.Uint64(buf[48:56]),
		TailCRCOffset:  binary.LittleEndian.Uint64(buf[56:64]),
	}, nil
}

// validate checks that h describes the one canonical on-disk layout
// for its (NVertices, NEdges, Weight) triple and that it exactly fits
// a file of fileLen bytes. It is the single structural-safety gate
// that makes the subsequent zero-copy slice reinterpretation in
// [Reader.bindSlices] provably in-bounds.
//
// The check is deliberately exact rather than a set of inequalities:
// [Layout] is the sole authority on where each section lives, so a
// header is sound only if every decoded offset equals the offset the
// writer would have produced for those counts. Because Layout is
// overflow-safe (it returns a zero totalBytes when the counts cannot
// be represented on disk), a hostile header — including the integer
// overflow case where 8*NEdges wraps to a small value — is rejected
// here with [ErrHeaderInconsistent] before any byte is sliced, rather
// than panicking on an out-of-range slice bound or building an
// unsafe.Slice view that reads past the mapped region.
//
// validate never panics: it performs only equality comparisons on
// already-decoded uint64 fields.
func (h Header) validate(fileLen int) error {
	want, total := Layout(h.NVertices, h.NEdges, h.Weight)
	if total == 0 {
		// Layout signalled an unrepresentable / overflowing header.
		return fmt.Errorf("%w: counts not representable (NVertices=%d NEdges=%d weight=%d)",
			ErrHeaderInconsistent, h.NVertices, h.NEdges, h.Weight)
	}
	if h.VerticesOffset != want.VerticesOffset ||
		h.EdgesOffset != want.EdgesOffset ||
		h.WeightsOffset != want.WeightsOffset ||
		h.TailCRCOffset != want.TailCRCOffset {
		return fmt.Errorf("%w: offsets %d/%d/%d/%d, canonical %d/%d/%d/%d",
			ErrHeaderInconsistent,
			h.VerticesOffset, h.EdgesOffset, h.WeightsOffset, h.TailCRCOffset,
			want.VerticesOffset, want.EdgesOffset, want.WeightsOffset, want.TailCRCOffset)
	}
	//nolint:gosec // G115: fileLen is a len() result from reader.go:103 (len(mm)) and reader.go:170 (len(buf)); the builtin len is non-negative by the Go spec
	if uint64(total) != uint64(fileLen) {
		return fmt.Errorf("%w: file size %d, header layout requires %d",
			ErrHeaderInconsistent, fileLen, total)
	}
	return nil
}
