package stats

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Statistics bundle v1 (docs/storage-format-v1.md §12.8; sprint 382 task 3443,
// 3394 DECISION 4299): the persisted form of one [Stats], the value of a STATS
// tree entry keyed by (labelID, propKeyID).
//
//	off  width  field
//	0    1      bundleVersion = 1
//	1    1      hllMode: 0 none, 1 sparse, 2 dense
//	2    1      domainCount
//	3    1      bundleFlags: bit 0 SAMPLED (built from a page sample, so
//	            MCV counts and histogram depths are scaled estimates); rest 0
//	4    4      mcvCount u32
//	8    8      g0 u64
//	16   8      n0 i64
//	24   4      b u32 (histogram bucket target)
//	28   4      sparseCount u32
//	32   8      dirty i64 (at refresh)
//	40   8      deletes i64 (at refresh)
//	48   —      HLL: sparse = sparseCount × (index u16, rank u8) ascending by
//	            index, pad8; dense = the 3 072-byte 6-bit packed register array
//	—    —      MCV: mcvCount × (hash u64, count i64, VE1 value)
//	—    —      per domain, ascending: domain u8, total varint, b uvarint,
//	            bucketCount uvarint, buckets (count varint, cum varint,
//	            singleton u8, VE1 upper)
//
// Integers are little-endian (§1.1); VE1 values carry their kind byte and are
// always inline (§10.4, kind | 0x80 refused). A bundle has one encoding: varints
// are minimal and values are as record.AppendValue writes them.

// BundleVersion is the bundleVersion of the statistics bundle this package
// writes and reads (§12.8).
const BundleVersion = 1

// Bundle layout constants (§12.8).
const (
	bundleHeaderBytes = 48

	hllModeNone   = 0
	hllModeSparse = 1
	hllModeDense  = 2

	// bundleFlagSampled is bundleFlags bit 0: the bundle was built from a
	// page sample (task 3443 FINDING 4781).
	bundleFlagSampled = 1 << 0

	// sparseEntryBytes is one sparse HLL register: index u16, rank u8.
	sparseEntryBytes = 3
	// mcvFixedBytes is an MCV entry without its value: hash u64, count i64.
	mcvFixedBytes = 16
	// minValueBytes is the shortest VE1 value: a kind byte and one value byte.
	minValueBytes = 2
	// minBucketBytes is the shortest bucket: count, cum (one byte each),
	// singleton and the shortest VE1 upper.
	minBucketBytes = 3 + minValueBytes
	// minDomainBytes is the shortest domain section: domain, total, b and
	// bucketCount, one byte each.
	minDomainBytes = 4
	// hllMaxRank is the largest register value an [HLL] holds (hllQ + 1).
	hllMaxRank = hllQ + 1
)

// ErrBundleCorrupt reports bundle bytes that fail a decoder check (§1.4).
// It wraps [pagefile.ErrCorrupt], the corruption class of the store (§17).
var ErrBundleCorrupt = fmt.Errorf("stats: statistics bundle: %w", pagefile.ErrCorrupt)

// ErrBundleValue reports a [Stats] that cannot be written as a bundle v1:
// a value its [ValueConverter] cannot represent as a property value, a value
// VE1 refuses, more than 255 histogram domains, or a field outside its width.
// Nothing is written.
var ErrBundleValue = errors.New("stats: statistic not representable as a bundle")

// bundleCorrupt returns an error wrapping [ErrBundleCorrupt] with a constant
// reason.
func bundleCorrupt(reason string) error {
	return fmt.Errorf("%w: %s", ErrBundleCorrupt, reason)
}

// ValueConverter maps the statistic value type T to and from the stored
// property value, whose VE1 encoding (§10.4) the bundle holds. The Cypher layer
// converts expr.Value; ToProperty reports false for a value with no property
// form.
//
// Implementations must be safe for concurrent use; they are called only on
// values a decoder has already validated.
type ValueConverter[T any] interface {
	ToProperty(v T) (lpg.PropertyValue, bool)
	FromProperty(pv lpg.PropertyValue) T
}

// AppendBundle appends the bundle v1 encoding of s to dst and returns the
// extended slice. dirty and deletes are the counters' values now. It fails with
// an error wrapping [ErrBundleValue], dst unchanged in length, when s is not
// representable (see ErrBundleValue).
//
// AppendBundle reads s's immutable estimators and atomic counters, so it is
// safe to call concurrently with readers and with Record* writers of s.
func AppendBundle[T any](dst []byte, s *Stats[T], conv ValueConverter[T]) ([]byte, error) {
	mark := len(dst)
	out, err := appendBundle(dst, s, conv)
	if err != nil {
		return dst[:mark], err
	}
	return out, nil
}

func appendBundle[T any](dst []byte, s *Stats[T], conv ValueConverter[T]) ([]byte, error) {
	if s == nil {
		return dst, fmt.Errorf("%w: nil statistic", ErrBundleValue)
	}
	if len(s.hists) > math.MaxUint8 {
		return dst, fmt.Errorf("%w: %d histogram domains", ErrBundleValue, len(s.hists))
	}
	if s.b < 0 || int64(s.b) > math.MaxUint32 {
		return dst, fmt.Errorf("%w: bucket target %d", ErrBundleValue, s.b)
	}
	var mcv []MCVEntry[T]
	if s.MCV != nil {
		mcv = s.MCV.entries
	}
	if int64(len(mcv)) > math.MaxUint32 {
		return dst, fmt.Errorf("%w: %d MCV entries", ErrBundleValue, len(mcv))
	}
	mode, sparseN := byte(hllModeNone), 0
	switch {
	case s.NDV == nil:
	case s.NDV.dense != nil:
		mode = hllModeDense
	default:
		mode, sparseN = hllModeSparse, len(s.NDV.sparse)
	}

	var h [bundleHeaderBytes]byte
	h[0] = BundleVersion
	h[1] = mode
	h[2] = byte(len(s.hists))
	if s.sampled {
		h[3] = bundleFlagSampled
	}
	binary.LittleEndian.PutUint32(h[4:], uint32(len(mcv)))
	binary.LittleEndian.PutUint64(h[8:], s.g0)
	binary.LittleEndian.PutUint64(h[16:], uint64(s.n0)) // an i64 field is stored as its two's-complement bits (§12.8)
	binary.LittleEndian.PutUint32(h[24:], uint32(s.b))
	binary.LittleEndian.PutUint32(h[28:], uint32(sparseN)) // below hllSparseMax
	binary.LittleEndian.PutUint64(h[32:], uint64(s.Delta()))
	binary.LittleEndian.PutUint64(h[40:], uint64(s.Deletes()))
	dst = append(dst, h[:]...)

	switch mode {
	case hllModeSparse:
		idx := make([]uint16, 0, sparseN)
		for i := range s.NDV.sparse {
			idx = append(idx, i)
		}
		slices.Sort(idx)
		for _, i := range idx {
			dst = binary.LittleEndian.AppendUint16(dst, i)
			dst = append(dst, s.NDV.sparse[i])
		}
		// pad8 of the HLL section (§1.1); the header is 48 bytes, so the
		// section ends 8-aligned within the bundle.
		sec := sparseN * sparseEntryBytes
		for range ((sec + 7) &^ 7) - sec {
			dst = append(dst, 0)
		}
	case hllModeDense:
		if len(s.NDV.dense) != hllDenseLen {
			return dst, fmt.Errorf("%w: dense HLL of %d bytes", ErrBundleValue, len(s.NDV.dense))
		}
		dst = append(dst, s.NDV.dense...)
	}

	var err error
	for i := range mcv {
		dst = binary.LittleEndian.AppendUint64(dst, mcv[i].Hash)
		dst = binary.LittleEndian.AppendUint64(dst, uint64(mcv[i].Count))
		if dst, err = appendBundleValue(dst, mcv[i].Value, conv); err != nil {
			return dst, err
		}
	}

	doms := make([]Domain, 0, len(s.hists))
	for d := range s.hists {
		doms = append(doms, d)
	}
	slices.Sort(doms)
	for _, d := range doms {
		hg := s.hists[d]
		if hg == nil {
			return dst, fmt.Errorf("%w: nil histogram for domain %d", ErrBundleValue, d)
		}
		if hg.b < 0 {
			return dst, fmt.Errorf("%w: histogram bucket target %d", ErrBundleValue, hg.b)
		}
		dst = append(dst, byte(d))
		dst = binary.AppendVarint(dst, hg.total)
		dst = binary.AppendUvarint(dst, uint64(hg.b))
		dst = binary.AppendUvarint(dst, uint64(len(hg.buckets)))
		for j := range hg.buckets {
			bk := &hg.buckets[j]
			dst = binary.AppendVarint(dst, bk.Count)
			dst = binary.AppendVarint(dst, bk.Cum)
			var single byte
			if bk.Singleton {
				single = 1
			}
			dst = append(dst, single)
			if dst, err = appendBundleValue(dst, bk.Upper, conv); err != nil {
				return dst, err
			}
		}
	}
	return dst, nil
}

// appendBundleValue appends the VE1 encoding of v (kind byte included).
func appendBundleValue[T any](dst []byte, v T, conv ValueConverter[T]) ([]byte, error) {
	pv, ok := conv.ToProperty(v)
	if !ok {
		return dst, fmt.Errorf("%w: value has no property form", ErrBundleValue)
	}
	out, err := record.AppendValue(dst, pv)
	if err != nil {
		return dst, fmt.Errorf("%w: %w", ErrBundleValue, err)
	}
	return out, nil
}

// DecodeBundle decodes a bundle v1 (§12.8) into a [Stats] whose estimators are
// immutable and whose dirty and delete counters start at the persisted values.
// Every field is checked before use (§1.4): no count read from src sizes an
// allocation beyond what the remaining bytes can hold, register ranks and
// indexes are range-checked, MCV order and histogram cumulative counts are
// verified, and the bundle must be consumed exactly. A varint or a value in a
// form [AppendBundle] does not write is refused. A failed check returns an
// error wrapping [ErrBundleCorrupt].
//
// DecodeBundle does not retain src; it is safe for concurrent use with a
// ValueConverter that is.
//
//nolint:gocyclo // one check per field, in the order of the format (§12.8); each stands beside the read it guards
func DecodeBundle[T any](src []byte, conv ValueConverter[T]) (*Stats[T], error) {
	if len(src) < bundleHeaderBytes {
		return nil, bundleCorrupt("short header")
	}
	version, mode, domN, flags := src[0], src[1], int(src[2]), src[3]
	mcvN := binary.LittleEndian.Uint32(src[4:])
	g0 := binary.LittleEndian.Uint64(src[8:])
	n0 := int64(binary.LittleEndian.Uint64(src[16:]))
	b := binary.LittleEndian.Uint32(src[24:])
	sparseN := binary.LittleEndian.Uint32(src[28:])
	dirty := int64(binary.LittleEndian.Uint64(src[32:]))
	deletes := int64(binary.LittleEndian.Uint64(src[40:]))
	switch {
	case version != BundleVersion:
		return nil, bundleCorrupt("unknown bundle version")
	case flags&^bundleFlagSampled != 0:
		return nil, bundleCorrupt("unknown bundle flag")
	case mode > hllModeDense:
		return nil, bundleCorrupt("unknown HLL mode")
	case mode != hllModeSparse && sparseN != 0:
		return nil, bundleCorrupt("sparse count outside sparse mode")
	case n0 < 0, dirty < 0, deletes < 0:
		return nil, bundleCorrupt("negative stamp or counter")
	case uint64(b) > math.MaxInt32:
		return nil, bundleCorrupt("bucket target out of range")
	}
	off := bundleHeaderBytes

	var ndv *HLL
	switch mode {
	case hllModeSparse:
		if sparseN >= hllSparseMax {
			return nil, bundleCorrupt("sparse HLL above the promotion threshold")
		}
		n := int(sparseN)
		sec := n * sparseEntryBytes
		padded := (sec + 7) &^ 7
		if padded > len(src)-off {
			return nil, bundleCorrupt("short sparse HLL")
		}
		ndv = &HLL{sparse: make(map[uint16]uint8, n)}
		prev := -1
		for i := range n {
			p := off + i*sparseEntryBytes
			idx := binary.LittleEndian.Uint16(src[p:])
			rank := src[p+2]
			if int(idx) <= prev || int(idx) >= hllM {
				return nil, bundleCorrupt("sparse HLL index not ascending or out of range")
			}
			if rank == 0 || rank > hllMaxRank {
				return nil, bundleCorrupt("sparse HLL rank out of range")
			}
			ndv.sparse[idx] = rank
			prev = int(idx)
		}
		for _, z := range src[off+sec : off+padded] {
			if z != 0 {
				return nil, bundleCorrupt("sparse HLL padding not zero")
			}
		}
		off += padded
	case hllModeDense:
		if hllDenseLen > len(src)-off {
			return nil, bundleCorrupt("short dense HLL")
		}
		ndv = &HLL{dense: slices.Clone(src[off : off+hllDenseLen])}
		for i := range hllM {
			if ndv.denseGet(uint16(i)) > hllMaxRank {
				return nil, bundleCorrupt("dense HLL rank out of range")
			}
		}
		off += hllDenseLen
	}

	if uint64(mcvN) > uint64(len(src)-off)/(mcvFixedBytes+minValueBytes) {
		return nil, bundleCorrupt("MCV count exceeds the bundle")
	}
	entries := make([]MCVEntry[T], 0, mcvN)
	for range mcvN {
		if mcvFixedBytes > len(src)-off {
			return nil, bundleCorrupt("short MCV entry")
		}
		hash := binary.LittleEndian.Uint64(src[off:])
		count := int64(binary.LittleEndian.Uint64(src[off+8:]))
		off += mcvFixedBytes
		if count < 0 {
			return nil, bundleCorrupt("negative MCV count")
		}
		if k := len(entries); k > 0 {
			last := &entries[k-1]
			if count > last.Count || (count == last.Count && hash < last.Hash) {
				return nil, bundleCorrupt("MCV entries out of order")
			}
		}
		v, n, err := decodeBundleValue(src[off:], conv)
		if err != nil {
			return nil, err
		}
		off += n
		entries = append(entries, MCVEntry[T]{Value: v, Hash: hash, Count: count})
	}

	if domN > (len(src)-off)/minDomainBytes {
		return nil, bundleCorrupt("domain count exceeds the bundle")
	}
	hists := make(map[Domain]*Histogram[T], domN)
	prevDom := -1
	for range domN {
		if off >= len(src) {
			return nil, bundleCorrupt("short domain")
		}
		dom := int(src[off])
		off++
		if dom <= prevDom {
			return nil, bundleCorrupt("domains not ascending")
		}
		prevDom = dom
		total, n := bundleVarint(src[off:])
		if n <= 0 || total < 0 {
			return nil, bundleCorrupt("malformed histogram total")
		}
		off += n
		hb, n := bundleUvarint(src[off:])
		if n <= 0 || hb < 1 || hb > math.MaxInt32 {
			return nil, bundleCorrupt("malformed histogram bucket target")
		}
		off += n
		bn, n := bundleUvarint(src[off:])
		if n <= 0 {
			return nil, bundleCorrupt("malformed bucket count")
		}
		off += n
		if bn > uint64(len(src)-off)/minBucketBytes {
			return nil, bundleCorrupt("bucket count exceeds the bundle")
		}
		hg := &Histogram[T]{total: total, b: int(hb), buckets: make([]bucket[T], 0, bn)}
		var cum int64
		for range bn {
			count, n := bundleVarint(src[off:])
			if n <= 0 || count < 0 {
				return nil, bundleCorrupt("malformed bucket count")
			}
			off += n
			c, n := bundleVarint(src[off:])
			if n <= 0 || count > math.MaxInt64-cum || c != cum+count {
				return nil, bundleCorrupt("bucket cumulative count inconsistent")
			}
			off += n
			cum = c
			if off >= len(src) || src[off] > 1 {
				return nil, bundleCorrupt("malformed singleton flag")
			}
			single := src[off] == 1
			off++
			upper, n, err := decodeBundleValue(src[off:], conv)
			if err != nil {
				return nil, err
			}
			off += n
			hg.buckets = append(hg.buckets, bucket[T]{Upper: upper, Count: count, Cum: c, Singleton: single})
		}
		if cum != total {
			return nil, bundleCorrupt("histogram total differs from its buckets")
		}
		hists[Domain(dom)] = hg
	}
	if off != len(src) {
		return nil, bundleCorrupt("trailing bytes after the bundle")
	}

	s := &Stats[T]{
		NDV:     ndv,
		MCV:     &MCVList[T]{entries: entries},
		hists:   hists,
		g0:      g0,
		n0:      n0,
		b:       int(b),
		sampled: flags&bundleFlagSampled != 0,
	}
	s.dirty.Store(dirty)
	s.deletes.Store(deletes)
	return s, nil
}

// bundleUvarint is binary.Uvarint that also gives n <= 0 for an encoding longer
// than the one binary.AppendUvarint writes, which ends in a zero byte.
func bundleUvarint(b []byte) (uint64, int) {
	v, n := binary.Uvarint(b)
	if n > 1 && b[n-1] == 0 {
		return 0, 0
	}
	return v, n
}

// bundleVarint is binary.Varint under the rule of bundleUvarint.
func bundleVarint(b []byte) (int64, int) {
	v, n := binary.Varint(b)
	if n > 1 && b[n-1] == 0 {
		return 0, 0
	}
	return v, n
}

// decodeBundleValue decodes the VE1 value at the head of src.
func decodeBundleValue[T any](src []byte, conv ValueConverter[T]) (T, int, error) {
	var zero T
	pv, n, err := record.DecodeValuePrefix(src)
	if err != nil {
		return zero, 0, fmt.Errorf("%w: %w", ErrBundleCorrupt, err)
	}
	var buf [64]byte // holds a short value without an allocation
	if again, err := record.AppendValue(buf[:0], pv); err != nil || !bytes.Equal(again, src[:n]) {
		return zero, 0, bundleCorrupt("value not in the encoding the writer uses")
	}
	return conv.FromProperty(pv), n, nil
}
