package lpg

import (
	"cmp"
	"encoding/binary"
	"math"
	"slices"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/internal/scalarseam"
)

// propbag.go — the per-node property bag's compact representation.
//
// # History
//
// Node properties were originally a nested map[graph.NodeID]map[PropertyKeyID]
// PropertyValue. Sprint 207 (#1587) replaced the INNER map with a small
// unsorted slice of (key, value) pairs, which removed a ~300 B Go map per node.
// Sprint 339 (#2408) replaced that slice with the byte stream below. Sprint 380
// (#3302) extended the stream to temporals and lists and removed its 8-record
// limit, adding a sorted offset index for wide bags: on the Portal BASE dataset
// 30 % of nodes carry 9–27 properties and most carry a Date, and every one of
// them used to fall back to a Go map of boxed values (~595 B per node).
//
// # Motivation for the byte stream
//
// The memory audit of 2026-08-11 measured GoGraph spending 146.66 B on one
// 9-character node property against Memgraph's 19.45 B — a 7.54x gap, the
// worst ratio in that audit — and 297.50 B against 36.18 B for a realistic
// three-property node. A heap profile attributed GoGraph's share to three
// things, none of which is the data: the pair slice, the interface box inside
// every [PropertyValue], and the string header. Of 375 B/node, 17 B was the
// string the caller asked to store.
//
// # Design, and where it comes from
//
// The encoding is adapted from Memgraph's PropertyStore, read at v3.9.0
// (src/storage/v2/property_store.cpp:99-205). The structural idea taken from it
// is a single self-describing byte per record:
//
//	metadata: 0bTTTT_IIPP  — 4-bit type, 2-bit id width, 2-bit payload width
//
// followed by the property id in the narrowest of 1/2/4/8 bytes that holds it,
// followed by a payload whose shape the type determines. A boolean's value
// rides in the payload-width field and occupies no payload bytes at all. Their
// source comment claims "approximately 10 times less memory" against a
// std::map; the figure that justified adopting it here is the one measured in
// this project, in BenchmarkPropBagRepresentation: 96.11 -> 40.00 B for one
// string property and 224.0 -> 56.00 B for three properties.
//
// The record types, by type nibble:
//
//	PropString   payload width = length width; length; the bytes
//	PropInt64    payload width = value width; the zig-zag value
//	PropFloat64  the IEEE-754 bits, 8 bytes
//	PropBool     the value rides in the payload width; no payload
//	PropTemporal payload width = length width; length; [Temporal.AppendBinary]
//	PropList     payload width = length width; byte length; the elements, each
//	             encoded as a record under key 0
//	bagTypeDate  (0xA) a [TemporalDate]: payload width = value width; zig-zag days.
//	             A Date is the commonest temporal and needs 2–3 bytes this way
//	             against the 9 of its general encoding.
//
// A record's end is computable from its header alone (the length field of the
// variable-shaped types), which is what lets [bagKeyAt] skip a record without
// decoding it.
//
// What was NOT taken: Memgraph sorts its records by property id and relies on
// that for a merge-style rewrite. Here the records are unsorted, because
// iteration order is not observable — the public accessors return a
// map[string]PropertyValue and the snapshot serializer sorts each node's
// records by key before writing them — and an unsorted stream makes an append
// a copy plus one record.
//
// # The offset index of a wide bag
//
// A bag of at most bagLinearMax records is the bare record stream, searched
// linearly: at that width a scan is as fast as a binary search (measured in rmp
// #3302: 18.0 ns against 19.0 ns per hit at 8 records). A wider bag prefixes
// the records with an index of their offsets sorted by key, searched by
// binary search, which keeps a 27-record lookup at ~25 ns where the linear
// scan costs ~47 ns (hit) and ~71 ns (miss):
//
//	header byte: 0bTTTT_CCOO — bagTypeIndex, 2-bit count width, 2-bit offset width
//	count        the record count, in the count width
//	offsets      count offsets in the offset width, sorted by the record's key,
//	             each relative to the first record
//	records      the record stream
//
// The header's type nibble (0xE) is one no record uses, so a reader tells the two
// layouts apart from the first byte.
//
// # Tiers
//
//	stream — the byte encoding above, for every value [bagEncodable] accepts:
//	         the four scalar kinds, every valid [Temporal], and lists of such
//	         values. This is the overwhelmingly common case.
//	map    — a promoted map[PropertyKeyID]PropertyValue. Reached when a set
//	         would store a value the stream does not model (PropTime, PropBytes,
//	         PropPoint, an invalid Temporal, or a list holding one of them), or
//	         would grow the bag past bagStreamMax records. Promotion is ONE-WAY,
//	         mirroring [index.NodeSet] and the tiers that preceded this one.
//
// # The immutability invariant, and why it lets reads avoid a copy
//
// Every mutation allocates a NEW buffer sized EXACTLY to its contents; a buffer
// that has been published is never written again, and no buffer ever carries
// spare capacity. That is the whole safety argument for [unsafe.String] in
// [propBag.get]: a string handed to a caller aliases bytes that nothing will
// ever modify, so it is immutable in fact as well as in contract, and reading a
// string property allocates nothing — which the pair-slice tier also managed
// and a copying decoder would have lost.
//
// The invariant also disposes of a hazard that spare capacity would create.
// propBag is stored BY VALUE and therefore copied freely (a caller reads a bag
// out of a shard map, mutates it, writes it back; the MVCC path clones one for
// a pre-image). Two copies sharing a backing array with room to grow could each
// append into the same bytes and disagree about what is there. With exact-size
// buffers there is no room to grow into, so every append necessarily allocates
// and the two copies necessarily diverge into separate arrays.
//
// # Concurrency
//
// [propBag] is NOT safe for concurrent use on its own. The per-shard RWMutex of
// [nodePropShard] guards every read and write, exactly as it guarded the nested
// maps before. A propBag value is mutated only under the shard write lock and
// read only under the matching read lock, and — because it is held by value —
// every mutation must be written back into the shard map under that same lock.

// bagLinearMax is the largest number of records a bag holds as the bare
// stream, searched linearly. A wider bag carries the sorted offset index. At 8
// records the measured linear hit (18.0 ns) and index hit (19.0 ns) are level;
// from 12 records on the index wins and the gap widens with the width.
const bagLinearMax = 8

// bagStreamMax is the largest number of records the stream tier holds before a
// bag promotes to a map. Every stream mutation rewrites the whole buffer, so
// building a bag property by property costs O(n²) bytes copied; the cap bounds
// that for a node with an unusually large property set, where a map's O(1)
// write is worth its memory. Real nodes stay far below it (Portal BASE: at most
// 27 properties).
const bagStreamMax = 128

// Metadata-byte layout, mirroring the scheme described above.
const (
	bagMaskType    = 0xf0 // 4 bits: the record type
	bagMaskIDSize  = 0x0c // 2 bits: 1/2/4/8-byte property id
	bagMaskPaySize = 0x03 // 2 bits: payload width, or the value itself for a bool
	bagShiftType   = 4
	bagShiftIDSize = 2

	// bagBoolTrue is the payload-width value a true boolean carries. False is
	// 0. No payload bytes follow either.
	bagBoolTrue = 0x03

	// bagTypeDate is the type nibble of a compact [TemporalDate] record. It is
	// PropInt64 with the high bit set, so the record scanners switch on the low
	// three bits (bagShapeMask) and find a Date in the integer arm: the switch
	// keeps the four arms it had before dates were streamed, which measured
	// ~3 % faster per narrow lookup than a fifth arm (rmp #3302).
	bagTypeDate = 0x8 | byte(PropInt64)
	// bagTypeIndex is the type nibble of a wide bag's index header. No record
	// scanner ever reads it.
	bagTypeIndex = 0xe

	// bagShapeMask selects the low three bits of a type nibble: the record's
	// shape. String (1), Temporal (8 -> 0) and List (7) share the
	// length-prefixed shape; Int64 and Date share the width-selected one.
	bagShapeMask = 0x7
)

// The streamed kinds' type nibbles must keep the shapes bagShapeMask assumes,
// and stay clear of bagTypeDate and bagTypeIndex. Each line fails to compile
// when that stops being true.
var (
	_ [0]struct{} = [byte(PropString)&bagShapeMask ^ byte(PropString)]struct{}{}
	_ [0]struct{} = [byte(PropInt64)&bagShapeMask ^ 2]struct{}{}
	_ [0]struct{} = [byte(PropFloat64)&bagShapeMask ^ 3]struct{}{}
	_ [0]struct{} = [byte(PropBool)&bagShapeMask ^ 4]struct{}{}
	_ [0]struct{} = [byte(PropList)&bagShapeMask ^ 7]struct{}{}
	_ [0]struct{} = [byte(PropTemporal) & bagShapeMask]struct{}{}
	_ [0]struct{} = [bagTypeDate&bagShapeMask ^ 2]struct{}{}
)

// bagWidth returns the narrowest of 1/2/4/8 bytes that holds v, with its 2-bit
// selector.
func bagWidth(v uint64) (n int, sel byte) {
	switch {
	case v <= math.MaxUint8:
		return 1, 0
	case v <= math.MaxUint16:
		return 2, 1
	case v <= math.MaxUint32:
		return 4, 2
	default:
		return 8, 3
	}
}

// bagSizeOf returns the byte width a 2-bit selector denotes.
func bagSizeOf(sel byte) int { return 1 << sel }

// bagPutUint appends the low n bytes of v, little-endian.
func bagPutUint(dst []byte, v uint64, n int) []byte {
	var tmp [8]byte
	binary.LittleEndian.PutUint64(tmp[:], v)
	return append(dst, tmp[:n]...)
}

// bagPutUintAt writes the low n bytes of v, little-endian, at dst[off:].
func bagPutUintAt(dst []byte, off int, v uint64, n int) {
	switch n {
	case 1:
		dst[off] = byte(v)
	case 2:
		binary.LittleEndian.PutUint16(dst[off:], uint16(v))
	case 4:
		binary.LittleEndian.PutUint32(dst[off:], uint32(v))
	default:
		binary.LittleEndian.PutUint64(dst[off:], v)
	}
}

// bagUint reads an n-byte little-endian unsigned integer at off.
//
// n is always a power of two in [1,8] — it comes from [bagSizeOf], which is
// 1<<sel over a two-bit selector — so every width is handled by a case below
// and the default is unreachable in practice, kept only so a future selector
// cannot silently read garbage.
//
// The switch is the point. This used to be `copy(tmp[:], buf[off:off+n])` into
// a zeroed [8]byte, and a copy whose length is a VARIABLE compiles to a
// runtime.memmove CALL rather than to inline loads. bagUint runs several times
// per record — the key id, the payload width, a string's length — and every
// property lookup walks records, so that call dominated: a live profile of a
// scan-and-filter workload attributed 10.20% of ALL engine CPU to memmove, and
// 100% of that memmove to this function.
func bagUint(buf []byte, off, n int) uint64 {
	switch n {
	case 1:
		return uint64(buf[off])
	case 2:
		return uint64(binary.LittleEndian.Uint16(buf[off:]))
	case 4:
		return uint64(binary.LittleEndian.Uint32(buf[off:]))
	case 8:
		return binary.LittleEndian.Uint64(buf[off:])
	}
	var tmp [8]byte
	copy(tmp[:], buf[off:off+n])
	return binary.LittleEndian.Uint64(tmp[:])
}

// bagEncodable reports whether the stream models val: the four scalar kinds, a
// [Temporal] that is [Temporal.Valid], and a list whose every element is itself
// encodable. Every other value forces promotion to the map tier.
func bagEncodable(val PropertyValue) bool {
	switch val.kind {
	case PropString, PropInt64, PropFloat64, PropBool:
		return true
	case PropTemporal:
		t, ok := val.v.(Temporal)
		return ok && t.Valid()
	case PropList:
		elems, ok := val.v.([]PropertyValue)
		if !ok {
			return false
		}
		for i := range elems {
			if !bagEncodable(elems[i]) {
				return false
			}
		}
		return true
	}
	return false
}

// bagTemporalLen returns the length of t's [Temporal.AppendBinary] encoding.
// t must be valid.
func bagTemporalLen(t Temporal) int {
	n := temporalFixedLen(t.Kind)
	if t.Kind == TemporalDateTime {
		n += len(t.Zone)
	}
	return n
}

// bagListLen returns the byte length of the element records of a list.
func bagListLen(elems []PropertyValue) int {
	n := 0
	for i := range elems {
		n += bagEncodedLen(0, elems[i])
	}
	return n
}

// bagEncodedLen returns the exact number of bytes the record for (key, val)
// occupies. The caller must have checked bagEncodable(val).
func bagEncodedLen(key PropertyKeyID, val PropertyValue) int {
	idN, _ := bagWidth(uint64(key))
	switch val.Kind() {
	case PropBool:
		return 1 + idN
	case PropInt64:
		iv, _ := val.Int64()
		vN, _ := bagWidth(bagZigZag(iv))
		return 1 + idN + vN
	case PropFloat64:
		return 1 + idN + 8
	case PropString:
		sv, _ := val.String()
		lN, _ := bagWidth(uint64(len(sv)))
		return 1 + idN + lN + len(sv)
	case PropTemporal:
		t, _ := val.v.(Temporal)
		if t.Kind == TemporalDate {
			vN, _ := bagWidth(bagZigZag(t.Days))
			return 1 + idN + vN
		}
		n := bagTemporalLen(t)
		lN, _ := bagWidth(uint64(n))
		return 1 + idN + lN + n
	default: // PropList
		elems, _ := val.v.([]PropertyValue)
		n := bagListLen(elems)
		lN, _ := bagWidth(uint64(n))
		return 1 + idN + lN + n
	}
}

// bagZigZag maps a signed integer onto an unsigned one that keeps small
// magnitudes narrow in both directions, so that -1 costs one byte rather than
// eight. Memgraph reaches the same end by storing a signed type at each width.
func bagZigZag(v int64) uint64 { return uint64(v<<1) ^ uint64(v>>63) }

// bagUnZigZag inverts [bagZigZag].
func bagUnZigZag(v uint64) int64 { return int64(v>>1) ^ -int64(v&1) }

// bagAppend writes the record for (key, val) at the end of dst. The caller
// must have checked bagEncodable(val).
func bagAppend(dst []byte, key PropertyKeyID, val PropertyValue) []byte {
	idN, idSel := bagWidth(uint64(key))
	switch val.Kind() {
	case PropBool:
		bv, _ := val.Bool()
		pay := byte(0)
		if bv {
			pay = bagBoolTrue
		}
		dst = append(dst, byte(PropBool)<<bagShiftType|idSel<<bagShiftIDSize|pay)
		return bagPutUint(dst, uint64(key), idN)
	case PropInt64:
		iv, _ := val.Int64()
		zz := bagZigZag(iv)
		vN, vSel := bagWidth(zz)
		dst = append(dst, byte(PropInt64)<<bagShiftType|idSel<<bagShiftIDSize|vSel)
		dst = bagPutUint(dst, uint64(key), idN)
		return bagPutUint(dst, zz, vN)
	case PropFloat64:
		fv, _ := val.Float64()
		dst = append(dst, byte(PropFloat64)<<bagShiftType|idSel<<bagShiftIDSize)
		dst = bagPutUint(dst, uint64(key), idN)
		return bagPutUint(dst, math.Float64bits(fv), 8)
	case PropTemporal:
		t, _ := val.v.(Temporal)
		if t.Kind == TemporalDate {
			zz := bagZigZag(t.Days)
			vN, vSel := bagWidth(zz)
			dst = append(dst, bagTypeDate<<bagShiftType|idSel<<bagShiftIDSize|vSel)
			dst = bagPutUint(dst, uint64(key), idN)
			return bagPutUint(dst, zz, vN)
		}
		lN, lSel := bagWidth(uint64(bagTemporalLen(t)))
		dst = append(dst, byte(PropTemporal)<<bagShiftType|idSel<<bagShiftIDSize|lSel)
		dst = bagPutUint(dst, uint64(key), idN)
		dst = bagPutUint(dst, uint64(bagTemporalLen(t)), lN)
		// The error is impossible: the caller checked bagEncodable, so t is
		// valid, and AppendBinary refuses only an invalid value.
		out, _ := t.AppendBinary(dst)
		return out
	case PropList:
		elems, _ := val.v.([]PropertyValue)
		n := bagListLen(elems)
		lN, lSel := bagWidth(uint64(n))
		dst = append(dst, byte(PropList)<<bagShiftType|idSel<<bagShiftIDSize|lSel)
		dst = bagPutUint(dst, uint64(key), idN)
		dst = bagPutUint(dst, uint64(n), lN)
		for i := range elems {
			dst = bagAppend(dst, 0, elems[i])
		}
		return dst
	default: // PropString
		sv, _ := val.String()
		lN, lSel := bagWidth(uint64(len(sv)))
		dst = append(dst, byte(PropString)<<bagShiftType|idSel<<bagShiftIDSize|lSel)
		dst = bagPutUint(dst, uint64(key), idN)
		dst = bagPutUint(dst, uint64(len(sv)), lN)
		return append(dst, sv...)
	}
}

// bagRecord describes one decoded record: its key, its value, and where the
// next record starts.
type bagRecord struct {
	key  PropertyKeyID
	val  PropertyValue
	next int
}

// bagAlias returns buf[p:p+n] as a string without copying it.
//
// SAFETY: buf is a published bag buffer, which the immutability invariant in
// this file's header guarantees is never written again, so the string is
// immutable for its whole lifetime. Avoiding the copy is the point: the tier
// this replaced returned the stored header without allocating, and a copying
// decoder would have made every string property read allocate.
func bagAlias(buf []byte, p, n int) string {
	if n == 0 {
		return ""
	}
	//nolint:gosec // G103: audited; buf is produced only by bagAppend, which wrote this
	// record's own length field, so p+n is the record end <= len(buf), and the bytes are
	// immutable (see the file header).
	return unsafe.String(&buf[p], n)
}

// bagTemporalAt decodes the [Temporal.AppendBinary] encoding in data, which
// bagAppend wrote from a valid value, so it is trusted and not re-validated.
// A DateTime's zone aliases data exactly as a string record does.
func bagTemporalAt(data []byte) Temporal {
	u64 := func(off int) int64 { return int64(binary.LittleEndian.Uint64(data[off:])) }
	u32 := func(off int) uint32 { return binary.LittleEndian.Uint32(data[off:]) }
	v := Temporal{Kind: TemporalKind(data[0])}
	switch v.Kind {
	case TemporalDate:
		v.Days = u64(1)
	case TemporalLocalTime:
		v.Nanos = u64(1)
	case TemporalTime:
		v.Nanos, v.Offset = u64(1), int32(u32(9))
	case TemporalLocalDateTime:
		v.Seconds, v.Nanos = u64(1), int64(u32(9))
	case TemporalDateTime:
		v.Seconds, v.Nanos, v.Offset = u64(1), int64(u32(9)), int32(u32(13))
		n := temporalFixedLen(TemporalDateTime)
		v.Zone = bagAlias(data, n, len(data)-n)
	case TemporalDuration:
		v.Months, v.Days, v.Seconds, v.Nanos = u64(1), u64(9), u64(17), int64(u32(25))
	}
	return v
}

// bagListAt decodes the element records in data into a list. An empty list
// decodes to a non-nil empty slice.
func bagListAt(data []byte) []PropertyValue {
	n := 0
	for off := 0; off < len(data); n++ {
		_, off = bagKeyAt(data, off)
	}
	elems := make([]PropertyValue, n)
	for i, off := 0, 0; off < len(data); i++ {
		r := bagDecodeAt(data, off)
		elems[i] = r.val
		off = r.next
	}
	return elems
}

// bagDecodeAt decodes the record beginning at off.
//
// The returned string, when the record holds one, ALIASES buf rather than
// copying it. That is sound because a published buffer is never written again;
// see the immutability invariant in this file's header.
func bagDecodeAt(buf []byte, off int) bagRecord {
	meta := buf[off]
	typ := meta & bagMaskType >> bagShiftType
	idN := bagSizeOf(meta & bagMaskIDSize >> bagShiftIDSize)
	paySel := meta & bagMaskPaySize
	p := off + 1
	key := PropertyKeyID(bagUint(buf, p, idN))
	p += idN

	switch typ {
	case byte(PropBool):
		return bagRecord{key: key, val: BoolValue(paySel == bagBoolTrue), next: p}
	case byte(PropInt64):
		vN := bagSizeOf(paySel)
		v := bagUnZigZag(bagUint(buf, p, vN))
		return bagRecord{key: key, val: Int64Value(v), next: p + vN}
	case byte(PropFloat64):
		v := math.Float64frombits(bagUint(buf, p, 8))
		return bagRecord{key: key, val: Float64Value(v), next: p + 8}
	case byte(PropString):
		lN := bagSizeOf(paySel)
		n := int(bagUint(buf, p, lN))
		p += lN
		return bagRecord{key: key, val: StringValue(bagAlias(buf, p, n)), next: p + n}
	default:
		return bagDecodeRareAt(buf, typ, paySel, key, p)
	}
}

// bagValueAt is bagDecodeAt for a caller that has already matched the record's
// key: it skips the key and decodes only the value, so a lookup hit does not
// decode the key a second time (rmp #3307). It must stay in lockstep with
// bagDecodeAt's value arms; the two are pinned against each other by
// TestBagValueAtAgreesWithDecodeAt.
func bagValueAt(buf []byte, off int) PropertyValue {
	meta := buf[off]
	typ := meta & bagMaskType >> bagShiftType
	paySel := meta & bagMaskPaySize
	p := off + 1 + bagSizeOf(meta&bagMaskIDSize>>bagShiftIDSize)

	switch typ {
	case byte(PropBool):
		return BoolValue(paySel == bagBoolTrue)
	case byte(PropInt64):
		return Int64Value(bagUnZigZag(bagUint(buf, p, bagSizeOf(paySel))))
	case byte(PropFloat64):
		return Float64Value(math.Float64frombits(bagUint(buf, p, 8)))
	case byte(PropString):
		lN := bagSizeOf(paySel)
		n := int(bagUint(buf, p, lN))
		return StringValue(bagAlias(buf, p+lN, n))
	default:
		return bagDecodeRareAt(buf, typ, paySel, 0, p).val
	}
}

// bagDecodeRareAt is bagDecodeAt for the Date, temporal and list records,
// whose value starts at p. It is a function of its own so that bagDecodeAt
// keeps the size, and the speed, it had for the four scalar kinds.
func bagDecodeRareAt(buf []byte, typ, paySel byte, key PropertyKeyID, p int) bagRecord {
	if typ == bagTypeDate {
		vN := bagSizeOf(paySel)
		days := bagUnZigZag(bagUint(buf, p, vN))
		return bagRecord{key: key, val: TemporalValue(Temporal{Kind: TemporalDate, Days: days}), next: p + vN}
	}
	lN := bagSizeOf(paySel)
	n := int(bagUint(buf, p, lN))
	p += lN
	if typ == byte(PropTemporal) {
		return bagRecord{key: key, val: TemporalValue(bagTemporalAt(buf[p : p+n])), next: p + n}
	}
	return bagRecord{key: key, val: ListValue(bagListAt(buf[p : p+n])), next: p + n}
}

// bagKeyAt decodes ONLY the key of the record at off, and the offset of the
// record after it. It never materialises the value.
//
// Every scan that is looking for a particular key — get, set, del — used
// [bagDecodeAt], which builds a [PropertyValue] for each record it walks past
// and then discards all but the match. That is pure waste, and it is not small:
// a record's `next` is computable from its metadata byte alone, whereas
// building the value zig-zag decodes an integer, reassembles a float, or forms
// a string header. On a scan-and-filter workload reading one property of three,
// bagDecodeAt was 28.18% of all engine CPU
// (docs/cpu-vs-neo4j-memgraph-2026-08-11.md §5).
//
// It must stay in exact lockstep with bagDecodeAt's advance: the two are
// pinned against each other by TestBagKeyAtAgreesWithDecodeAt.
func bagKeyAt(buf []byte, off int) (key PropertyKeyID, next int) {
	meta := buf[off]
	typ := meta & bagMaskType >> bagShiftType
	idN := bagSizeOf(meta & bagMaskIDSize >> bagShiftIDSize)
	paySel := meta & bagMaskPaySize
	p := off + 1
	key = PropertyKeyID(bagUint(buf, p, idN))
	p += idN

	switch typ & bagShapeMask {
	case byte(PropBool):
		return key, p
	case byte(PropInt64): // and bagTypeDate
		return key, p + bagSizeOf(paySel)
	case byte(PropFloat64):
		return key, p + 8
	default: // length-prefixed: PropString, PropTemporal, PropList
		lN := bagSizeOf(paySel)
		return key, p + lN + int(bagUint(buf, p, lN))
	}
}

// bagIndexed reports whether buf carries a wide bag's offset index.
func bagIndexed(buf []byte) bool {
	return len(buf) != 0 && buf[0]>>bagShiftType == bagTypeIndex
}

// bagIndexHeader decodes a wide bag's header: the record count, the offset
// width, where the offsets start, and where the records start.
func bagIndexHeader(buf []byte) (n, offW, idx, recs int) {
	meta := buf[0]
	cntW := bagSizeOf(meta & bagMaskIDSize >> bagShiftIDSize)
	offW = bagSizeOf(meta & bagMaskPaySize)
	n = int(bagUint(buf, 1, cntW))
	idx = 1 + cntW
	return n, offW, idx, idx + n*offW
}

// bagRecords returns the record stream of buf, without a wide bag's header.
func bagRecords(buf []byte) []byte {
	if !bagIndexed(buf) {
		return buf
	}
	_, _, _, recs := bagIndexHeader(buf)
	return buf[recs:]
}

// bagFind locates the record for key in buf. It returns the record stream and
// the record's offset within it, or -1 when key is absent. A narrow bag is
// scanned; a wide one is binary-searched through its offset index.
func bagFind(buf []byte, key PropertyKeyID) (recs []byte, off int) {
	if bagIndexed(buf) {
		return bagIndexFind(buf, key)
	}
	for off := 0; off < len(buf); {
		k, next := bagKeyAt(buf, off)
		if k == key {
			return buf, off
		}
		off = next
	}
	return buf, -1
}

// bagIndexSearch binary-searches a wide bag's offsets, which the index keeps
// sorted by the key of the record each one locates. It returns the index
// position of key, or the position key would be inserted at, and whether key
// is present.
func bagIndexSearch(buf []byte, key PropertyKeyID) (pos int, found bool) {
	n, offW, idx, rs := bagIndexHeader(buf)
	recs := buf[rs:]
	lo, hi := 0, n
	for lo < hi {
		m := int(uint(lo+hi) >> 1)
		if k, _ := bagKeyAt(recs, int(bagUint(buf, idx+m*offW, offW))); k < key {
			lo = m + 1
		} else {
			hi = m
		}
	}
	if lo < n {
		k, _ := bagKeyAt(recs, int(bagUint(buf, idx+lo*offW, offW)))
		return lo, k == key
	}
	return lo, false
}

// bagIndexFind is bagFind for a wide bag.
func bagIndexFind(buf []byte, key PropertyKeyID) (recs []byte, off int) {
	_, offW, idx, rs := bagIndexHeader(buf)
	pos, found := bagIndexSearch(buf, key)
	if !found {
		return buf[rs:], -1
	}
	return buf[rs:], int(bagUint(buf, idx+pos*offW, offW))
}

// bagIndexGet is [propBag.get] for a wide bag. It is a function of its own so
// that the narrow scan in get stays as small as it was before wide bags.
func bagIndexGet(buf []byte, key PropertyKeyID) (PropertyValue, bool) {
	recs, off := bagIndexFind(buf, key)
	if off < 0 {
		return PropertyValue{}, false
	}
	return bagValueAt(recs, off), true
}

// bagIndexRewrite returns a new exact-size buffer for a change to the wide bag
// buf: the record at index position pos is dropped when found is set, and the
// record for (key, val) is appended when add is set (pos is then key's
// position in the sorted index: its own when found, its insertion point
// otherwise). The new index is derived from the old one in a single pass —
// the offsets past a dropped record shift down by its length — so a write to
// a wide bag neither re-walks its records nor re-sorts its index. A result of
// at most bagLinearMax records (a delete) is the bare stream. It allocates
// exactly once.
func bagIndexRewrite(buf []byte, pos int, found, add bool, key PropertyKeyID, val PropertyValue) []byte {
	n, offW, idx, rs := bagIndexHeader(buf)
	recs := buf[rs:]
	head, tail := recs, []byte(nil)
	offF, removed := 0, 0
	newN := n
	if found {
		offF = int(bagUint(buf, idx+pos*offW, offW))
		_, end := bagKeyAt(recs, offF)
		removed = end - offF
		head, tail = recs[:offF], recs[end:]
		newN--
	}
	recLen := len(recs) - removed
	size := recLen
	if add {
		size += bagEncodedLen(key, val)
		newN++
	}
	if newN <= bagLinearMax {
		out := make([]byte, 0, size)
		out = append(out, head...)
		out = append(out, tail...)
		if add {
			out = bagAppend(out, key, val)
		}
		return out
	}

	cntW, cntSel := bagWidth(uint64(newN))
	nOffW, offSel := bagWidth(uint64(size))
	base := 1 + cntW
	hdr := base + newN*nOffW
	out := make([]byte, hdr, hdr+size)
	out[0] = bagTypeIndex<<bagShiftType | cntSel<<bagShiftIDSize | offSel
	bagPutUintAt(out, 1, uint64(newN), cntW)
	w := 0
	for i := range n {
		if i == pos {
			if add {
				bagPutUintAt(out, base+w*nOffW, uint64(recLen), nOffW)
				w++
			}
			if found {
				continue
			}
		}
		o := int(bagUint(buf, idx+i*offW, offW))
		if found && o > offF {
			o -= removed
		}
		bagPutUintAt(out, base+w*nOffW, uint64(o), nOffW)
		w++
	}
	if add && pos == n {
		bagPutUintAt(out, base+w*nOffW, uint64(recLen), nOffW)
	}
	out = append(out, head...)
	out = append(out, tail...)
	if add {
		out = bagAppend(out, key, val)
	}
	return out
}

// bagKeyOff is one entry of the scratch an index build sorts.
type bagKeyOff struct {
	key PropertyKeyID
	off uint32
}

// bagIndexBuild returns a new exact-size wide-bag buffer holding the narrow
// record stream recs followed by the record for (key, val), n records in all
// (n > bagLinearMax): the one write that turns a narrow bag into a wide one.
// It walks the records once and sorts their offsets by key. It allocates
// exactly once.
func bagIndexBuild(recs []byte, n int, key PropertyKeyID, val PropertyValue) []byte {
	size := len(recs) + bagEncodedLen(key, val)
	cntW, cntSel := bagWidth(uint64(n))
	offW, offSel := bagWidth(uint64(size))
	hdr := 1 + cntW + n*offW
	out := make([]byte, hdr, hdr+size)
	out[0] = bagTypeIndex<<bagShiftType | cntSel<<bagShiftIDSize | offSel
	bagPutUintAt(out, 1, uint64(n), cntW)
	out = append(out, recs...)
	out = bagAppend(out, key, val)

	// n is bagLinearMax+1 here, so the scratch lives on the stack.
	var scratch [bagLinearMax + 1]bagKeyOff
	kos := scratch[:0]
	all := out[hdr:]
	for off := 0; off < len(all); {
		k, next := bagKeyAt(all, off)
		kos = append(kos, bagKeyOff{key: k, off: uint32(off)})
		off = next
	}
	slices.SortFunc(kos, func(a, b bagKeyOff) int { return cmp.Compare(a.key, b.key) })
	for i, ko := range kos {
		bagPutUintAt(out, 1+cntW+i*offW, uint64(ko.off), offW)
	}
	return out
}

// propBag is the per-node property bag. The zero value is a valid empty bag.
//
// It is 16 bytes, stored by value in the shard map, because the map entry is
// paid by every node with a property: the 32-byte bag it replaced (a byte-slice
// header and a map pointer held inline) cost 59 B per node on Portal BASE
// (rmp #3307). The two words are:
//
//	p    stream tiers: the buffer's first byte (nil when empty);
//	     map tier: the *propBagMap holding the promoted map
//	hdr  bits 0–47: the buffer length; bits 48–61: the record count;
//	     bits 62–63: the tier
//
// The tier and the count live in the header word rather than in the buffer, so
// a narrow lookup knows it needs no offset index without reading a byte of the
// buffer, and [propBag.len] is O(1) in every tier. A 48-bit length bounds a
// bag's encoded size at 256 TiB, and the count field holds far more than
// bagStreamMax.
//
// The tiers:
//   - bagTierNarrow: the bare record stream, at most bagLinearMax records.
//   - bagTierWide: the stream behind its sorted offset index.
//   - bagTierMap: promoted; never demotes.
type propBag struct {
	p   unsafe.Pointer
	hdr uint64
}

// propBagMap is the out-of-line map tier of a [propBag].
type propBagMap struct {
	m map[PropertyKeyID]PropertyValue
}

// The fields of [propBag.hdr].
const (
	bagTierShift  = 62
	bagCountShift = 48
	bagLenMask    = 1<<bagCountShift - 1
	bagCountMask  = 1<<(bagTierShift-bagCountShift) - 1
	bagTierNarrow = 0
	bagTierWide   = 1
	bagTierMap    = 2
)

// bagCountMask must hold bagStreamMax, the most records a stream carries.
var _ [bagCountMask - bagStreamMax]struct{}

// bytes returns the stream buffer: exact-size (cap == len), nil when the bag is
// empty or in the map tier.
func (b *propBag) bytes() []byte {
	if b.hdr>>bagTierShift == bagTierMap {
		return nil
	}
	//nolint:gosec // G103: audited; p and the length were taken together from one exact-size buffer by setStream, which they keep alive.
	return unsafe.Slice((*byte)(b.p), int(b.hdr&bagLenMask))
}

// mapped returns the promoted map, or nil when the bag is in a stream tier.
func (b *propBag) mapped() map[PropertyKeyID]PropertyValue {
	if b.hdr>>bagTierShift != bagTierMap {
		return nil
	}
	return (*propBagMap)(b.p).m
}

// setStream installs buf, a new exact-size buffer holding n records, as the
// stream. The tier follows from n: a bag of more than bagLinearMax records
// carries the offset index ([bagIndexRewrite] and [bagIndexBuild] return the
// bare stream exactly when they produce at most bagLinearMax records).
func (b *propBag) setStream(buf []byte, n int) {
	if n == 0 {
		b.p, b.hdr = nil, 0
		return
	}
	tier := uint64(bagTierNarrow)
	if n > bagLinearMax {
		tier = bagTierWide
	}
	b.p = unsafe.Pointer(unsafe.SliceData(buf)) //nolint:gosec // G103: audited; the base of an exact-size buffer, kept alive by p; see [propBag.bytes].
	b.hdr = uint64(len(buf)) | uint64(n)<<bagCountShift | tier<<bagTierShift
}

// setNarrow is [propBag.setStream] for a non-empty buffer of n <= bagLinearMax
// records, whose tier the caller already knows to be narrow.
func (b *propBag) setNarrow(buf []byte, n int) {
	b.p = unsafe.Pointer(unsafe.SliceData(buf)) //nolint:gosec // G103: audited; as in [propBag.setStream].
	b.hdr = uint64(len(buf)) | uint64(n)<<bagCountShift
}

// setMap installs m as the promoted map tier.
func (b *propBag) setMap(m map[PropertyKeyID]PropertyValue) {
	b.p = unsafe.Pointer(&propBagMap{m: m}) //nolint:gosec // G103: audited; p is read back as *propBagMap only when the header says map tier.
	b.hdr = bagTierMap << bagTierShift
}

// get returns the value stored under key and whether it is present.
func (b *propBag) get(key PropertyKeyID) (PropertyValue, bool) {
	// The header is read ONCE: the key-only scan and the value decode on the
	// match then work on one buffer. Published buffers are immutable, so it is a
	// consistent view for the whole scan.
	h := b.hdr
	if h == 0 {
		return PropertyValue{}, false
	}
	if h>>bagTierShift != bagTierNarrow {
		return b.getOther(key)
	}
	//nolint:gosec // G103: audited; see [propBag.bytes].
	buf := unsafe.Slice((*byte)(b.p), int(h&bagLenMask))
	for off := 0; ; {
		k, next := bagKeyAt(buf, off)
		if k == key {
			return bagValueAt(buf, off), true
		}
		if off = next; off >= len(buf) {
			return PropertyValue{}, false
		}
	}
}

// getOther is [propBag.get] for the wide and map tiers. It is a function of its
// own so that the narrow scan in get stays small.
func (b *propBag) getOther(key PropertyKeyID) (PropertyValue, bool) {
	if m := b.mapped(); m != nil {
		v, ok := m[key]
		return v, ok
	}
	return bagIndexGet(b.bytes(), key)
}

// getString is [propBag.get] for a caller that only wants a string value. It
// returns the string itself rather than a [PropertyValue], so a string read
// does not box the string header and allocates nothing. isString is false when
// key holds a value of another kind; ok is false when key is absent.
func (b *propBag) getString(key PropertyKeyID) (s string, isString, ok bool) {
	if m := b.mapped(); m != nil {
		v, found := m[key]
		if !found {
			return "", false, false
		}
		if v.kind != PropString {
			return "", false, true
		}
		str, _ := v.v.(string)
		return str, true, true
	}
	// One snapshot of the buffer for the whole lookup; see [propBag.get].
	recs, off := bagFind(b.bytes(), key)
	if off < 0 {
		return "", false, false
	}
	str, isStr := bagStringAt(recs, off)
	return str, isStr, true
}

// bagStringAt decodes the string payload of the record at off without building
// a [PropertyValue]. It reports false, and decodes nothing, when the record is
// not a string. The returned string aliases buf exactly as [bagDecodeAt]'s does.
// It must stay in lockstep with bagDecodeAt's string arm; the two are pinned
// against each other by TestBagStringAtAgreesWithDecodeAt.
func bagStringAt(buf []byte, off int) (string, bool) {
	meta := buf[off]
	if meta&bagMaskType>>bagShiftType != byte(PropString) {
		return "", false
	}
	idN := bagSizeOf(meta & bagMaskIDSize >> bagShiftIDSize)
	lN := bagSizeOf(meta & bagMaskPaySize)
	p := off + 1 + idN
	n := int(bagUint(buf, p, lN))
	return bagAlias(buf, p+lN, n), true
}

// getScalar is [propBag.get] without boxing: it returns the value as a
// [PropertyScalar], so an int64 or float64 read allocates nothing where
// [bagDecodeAt]'s Int64Value/Float64Value would heap-allocate the interface
// payload (rmp #3149). ok is false when key is absent.
func (b *propBag) getScalar(key PropertyKeyID) (PropertyScalar, bool) {
	if m := b.mapped(); m != nil {
		v, found := m[key]
		if !found {
			return PropertyScalar{}, false
		}
		return scalarOf(v), true
	}
	// One snapshot of the buffer for the whole lookup; see [propBag.get].
	recs, off := bagFind(b.bytes(), key)
	if off < 0 {
		return PropertyScalar{}, false
	}
	return bagScalarAt(recs, off), true
}

// getScalars is [propBag.getScalar] for several keys of one bag (rmp #3336):
// out[i] and present[i] answer pids[i], and a key whose known[i] is false is
// absent. A wide bag's header is decoded once for all the keys instead of once
// per key; every key is then found by the same binary search over the offset
// index that [bagIndexSearch] runs, and decoded by the same [bagScalarAt].
func (b *propBag) getScalars(pids []PropertyKeyID, known []bool, out []PropertyScalar, present []bool) {
	buf := b.bytes()
	if b.mapped() != nil || !bagIndexed(buf) {
		for i, pid := range pids {
			if known[i] {
				out[i], present[i] = b.getScalar(pid)
			} else {
				out[i], present[i] = PropertyScalar{}, false
			}
		}
		return
	}
	n, offW, idx, rs := bagIndexHeader(buf)
	recs := buf[rs:]
	for i, pid := range pids {
		out[i], present[i] = PropertyScalar{}, false
		if !known[i] {
			continue
		}
		lo, hi := 0, n
		for lo < hi {
			m := int(uint(lo+hi) >> 1)
			if k, _ := bagKeyAt(recs, int(bagUint(buf, idx+m*offW, offW))); k < pid {
				lo = m + 1
			} else {
				hi = m
			}
		}
		if lo < n {
			off := int(bagUint(buf, idx+lo*offW, offW))
			if k, _ := bagKeyAt(recs, off); k == pid {
				out[i], present[i] = bagScalarAt(recs, off), true
			}
		}
	}
}

// getScalarsHinted is [propBag.getScalars] through the position memo of
// [scalarseam.Hint] (rmp #3342): out[i] and present[i] answer slots[i]'s key,
// absent when the slot is not Known. Each key of a wide bag is found by
// [bagIndexFindHinted]; narrow and map-tier bags are read as
// [propBag.getScalar] reads them, and their Pos is left untouched.
func (b *propBag) getScalarsHinted(slots []scalarseam.HintSlot, searches *int, out []PropertyScalar, present []bool) {
	if b.hdr>>bagTierShift != bagTierWide {
		for i := range slots {
			if slots[i].Known {
				out[i], present[i] = b.getScalar(PropertyKeyID(slots[i].PID))
			} else {
				out[i], present[i] = PropertyScalar{}, false
			}
		}
		return
	}
	buf := b.bytes()
	n, offW, idx, rs := bagIndexHeader(buf)
	recs := buf[rs:]
	for i := range slots {
		out[i], present[i] = PropertyScalar{}, false
		if !slots[i].Known {
			continue
		}
		if off := bagIndexFindHinted(buf, recs, n, offW, idx, &slots[i], searches); off >= 0 {
			out[i], present[i] = bagScalarAt(recs, off), true
		}
	}
}

// getScalarHinted is [propBag.getScalar] for the Known key of sl through the
// position memo of [scalarseam.Hint] (rmp #3346): the single-key form of
// [propBag.getScalarsHinted], with the same verdicts and the same memo.
func (b *propBag) getScalarHinted(sl *scalarseam.HintSlot, searches *int) (PropertyScalar, bool) {
	if b.hdr>>bagTierShift != bagTierWide {
		return b.getScalar(PropertyKeyID(sl.PID))
	}
	buf := b.bytes()
	n, offW, idx, rs := bagIndexHeader(buf)
	recs := buf[rs:]
	if off := bagIndexFindHinted(buf, recs, n, offW, idx, sl, searches); off >= 0 {
		return bagScalarAt(recs, off), true
	}
	return PropertyScalar{}, false
}

// bagIndexFindHinted returns the offset in recs of the record of sl's key in
// the wide bag buf, whose header [bagIndexHeader] decoded as n, offW and idx,
// or -1 when the key is absent. sl must be Known.
//
// A wide bag's offset index is sorted by key id, so every wide bag with the
// same key set lists a given key at the same index position, whatever its
// values. The slot's memoised Pos is therefore read first and re-verified: the
// key found there is the slot's key (one comparison: a hit), or the slot's key
// lies strictly between the keys at Pos-1 and Pos (two comparisons: absent).
// Keys are unique within a bag, so either verdict is exact. Only when neither
// holds — the bag's key set differs from the last one seen — is the index
// binary-searched, *searches incremented and Pos re-memoised. The memo is never
// trusted unverified, so a stale or foreign one costs a search, never a wrong
// answer.
func bagIndexFindHinted(buf, recs []byte, n, offW, idx int, sl *scalarseam.HintSlot, searches *int) int {
	pid := PropertyKeyID(sl.PID)
	if p := int(sl.Pos); p >= 0 && p <= n {
		if p < n {
			off := int(bagUint(buf, idx+p*offW, offW))
			k := bagKeyOnlyAt(recs, off)
			if k == pid {
				return off
			}
			if k > pid && (p == 0 || bagIndexKeyAt(buf, recs, idx, offW, p-1) < pid) {
				return -1 // absent: pid sorts strictly between Pos-1 and Pos
			}
		} else if bagIndexKeyAt(buf, recs, idx, offW, n-1) < pid {
			return -1 // absent: pid sorts after every key
		}
	}
	*searches++
	lo, hi := 0, n
	for lo < hi {
		m := int(uint(lo+hi) >> 1)
		if bagIndexKeyAt(buf, recs, idx, offW, m) < pid {
			lo = m + 1
		} else {
			hi = m
		}
	}
	sl.Pos = int32(lo)
	if lo < n {
		off := int(bagUint(buf, idx+lo*offW, offW))
		if bagKeyOnlyAt(recs, off) == pid {
			return off
		}
	}
	return -1
}

// bagIndexKeyAt returns the key of the record at index position pos of the wide
// bag buf, whose offsets start at idx in offW-byte entries and whose records are
// recs.
func bagIndexKeyAt(buf, recs []byte, idx, offW, pos int) PropertyKeyID {
	return bagKeyOnlyAt(recs, int(bagUint(buf, idx+pos*offW, offW)))
}

// bagKeyOnlyAt decodes only the key of the record at off: [bagKeyAt] without
// the record's end, for a reader that compares keys and never advances. It must
// agree with bagKeyAt's key, which TestBagKeyOnlyAtAgreesWithKeyAt pins.
func bagKeyOnlyAt(buf []byte, off int) PropertyKeyID {
	return PropertyKeyID(bagUint(buf, off+1, bagSizeOf(buf[off]&bagMaskIDSize>>bagShiftIDSize)))
}

// bagScalarAt decodes the record at off into a [PropertyScalar] without
// building a [PropertyValue]. A string aliases buf exactly as [bagDecodeAt]'s
// does; a temporal or a list is reported by kind only, as [scalarOf] reports
// it. It must stay in lockstep with bagDecodeAt's value arms; the two are
// pinned against each other by TestBagScalarAtAgreesWithDecodeAt.
func bagScalarAt(buf []byte, off int) PropertyScalar {
	meta := buf[off]
	typ := meta & bagMaskType >> bagShiftType
	idN := bagSizeOf(meta & bagMaskIDSize >> bagShiftIDSize)
	paySel := meta & bagMaskPaySize
	p := off + 1 + idN

	switch typ & bagShapeMask {
	case byte(PropBool):
		var n uint64
		if paySel == bagBoolTrue {
			n = 1
		}
		return PropertyScalar{kind: PropBool, num: n}
	case byte(PropInt64): // and bagTypeDate
		if typ == bagTypeDate {
			days := bagUnZigZag(bagUint(buf, p, bagSizeOf(paySel)))
			return PropertyScalar{kind: PropTemporal, num: uint64(days), temporal: TemporalDate}
		}
		v := bagUnZigZag(bagUint(buf, p, bagSizeOf(paySel)))
		return PropertyScalar{kind: PropInt64, num: uint64(v)}
	case byte(PropFloat64):
		return PropertyScalar{kind: PropFloat64, num: bagUint(buf, p, 8)}
	default: // length-prefixed: PropString, PropTemporal, PropList
		switch typ {
		case byte(PropString):
			s, _ := bagStringAt(buf, off)
			return PropertyScalar{kind: PropString, str: s}
		case byte(PropTemporal):
			return PropertyScalar{kind: PropTemporal}
		default: // PropList
			return PropertyScalar{kind: PropList}
		}
	}
}

// promote moves the stream's records into a map and switches tier. extra is a
// capacity hint for the records the caller is about to add.
func (b *propBag) promote(extra int) {
	m := make(map[PropertyKeyID]PropertyValue, b.count()+extra)
	recs := bagRecords(b.bytes())
	for off := 0; off < len(recs); {
		r := bagDecodeAt(recs, off)
		// The value may alias the buffer; the buffer is immutable, so carrying
		// the alias into the map is safe and avoids copying every string on
		// promotion.
		m[r.key] = r.val
		off = r.next
	}
	b.setMap(m)
}

// count returns how many records the stream holds, from the header word. The
// bag must be in a stream tier.
func (b *propBag) count() int {
	return int(b.hdr >> bagCountShift & bagCountMask)
}

// set inserts or overwrites the value stored under key, promoting to the map
// tier when the stream does not model the value ([bagEncodable]) or when an
// insert would grow the bag past bagStreamMax records.
//
// Every mutation of the stream allocates a new exact-size buffer; see the
// immutability invariant in this file's header.
func (b *propBag) set(key PropertyKeyID, val PropertyValue) {
	h := b.hdr
	tier := h >> bagTierShift
	if tier == bagTierMap {
		(*propBagMap)(b.p).m[key] = val
		return
	}
	// The four scalar kinds (PropString..PropBool) always stream; only the
	// rarer kinds pay the bagEncodable call, which recursion keeps out of line.
	if val.kind-PropString > PropBool-PropString && !bagEncodable(val) {
		b.promote(1)
		b.mapped()[key] = val
		return
	}

	//nolint:gosec // G103: audited; see [propBag.bytes]. A stream tier here.
	buf := unsafe.Slice((*byte)(b.p), int(h&bagLenMask))
	if tier == bagTierWide {
		pos, found := bagIndexSearch(buf, key)
		n := b.count()
		if !found && n >= bagStreamMax {
			b.promote(1)
			b.mapped()[key] = val
			return
		}
		if !found {
			n++
		}
		b.setStream(bagIndexRewrite(buf, pos, found, true, key, val), n)
		return
	}

	// A narrow bag: locate an existing record for key. The record count is in
	// the header, so the scan stops at the match.
	n := int(h >> bagCountShift & bagCountMask)
	found, foundEnd := -1, 0
	for off := 0; off < len(buf); {
		k, next := bagKeyAt(buf, off)
		if k == key {
			found, foundEnd = off, next
			break
		}
		off = next
	}

	if found < 0 {
		if n >= bagLinearMax {
			b.setStream(bagIndexBuild(buf, n+1, key, val), n+1)
			return
		}
		next := make([]byte, 0, len(buf)+bagEncodedLen(key, val))
		next = append(next, buf...)
		b.setNarrow(bagAppend(next, key, val), n+1)
		return
	}

	// Overwrite: rebuild without the old record, then append the new one. The
	// old buffer is left untouched for anything that aliases it.
	next := make([]byte, 0, len(buf)-(foundEnd-found)+bagEncodedLen(key, val))
	next = append(next, buf[:found]...)
	next = append(next, buf[foundEnd:]...)
	b.setNarrow(bagAppend(next, key, val), n)
}

// del removes the value stored under key. It reports whether the bag became
// empty as a result, so the caller can drop the node's bag entry. A bag in the
// map tier never demotes (promote-and-never-demote, mirroring [index.NodeSet]).
func (b *propBag) del(key PropertyKeyID) (nowEmpty bool) {
	if m := b.mapped(); m != nil {
		delete(m, key)
		return len(m) == 0
	}
	buf := b.bytes()
	if b.hdr>>bagTierShift == bagTierWide {
		// A wide bag holds more than bagLinearMax records, so it never
		// empties here.
		if pos, found := bagIndexSearch(buf, key); found {
			b.setStream(bagIndexRewrite(buf, pos, true, false, 0, PropertyValue{}), b.count()-1)
		}
		return false
	}
	for off := 0; off < len(buf); {
		k, recEnd := bagKeyAt(buf, off)
		if k != key {
			off = recEnd
			continue
		}
		n := b.count() - 1
		if n == 0 {
			b.setStream(nil, 0)
			return true
		}
		next := make([]byte, 0, len(buf)-(recEnd-off))
		next = append(next, buf[:off]...)
		next = append(next, buf[recEnd:]...)
		b.setStream(next, n)
		return false
	}
	return len(buf) == 0
}

// empty reports whether the bag carries no properties.
//
// It is O(1) in BOTH tiers, which is why it exists next to [propBag.len]: len
// walks a narrow encoded buffer through count to total the records, and the
// shared-lock pre-pass in [Graph.delNodePropertyInfo] asks this question on
// every absent-key delete. Emptiness needs no count — a bag is empty exactly
// when its tier's backing store is.
func (b *propBag) empty() bool {
	if m := b.mapped(); m != nil {
		return len(m) == 0
	}
	return b.hdr == 0
}

// len returns the number of properties in the bag.
func (b *propBag) len() int {
	if b.hdr>>bagTierShift == bagTierMap {
		return len((*propBagMap)(b.p).m)
	}
	return b.count()
}

// forEachKey invokes fn once per key in the bag, in the order forEach visits
// them, decoding no value: it reads only each record's header ([bagKeyAt]), so it
// allocates nothing for a string or a boxed value.
func (b *propBag) forEachKey(fn func(key PropertyKeyID)) {
	if m := b.mapped(); m != nil {
		for k := range m {
			fn(k)
		}
		return
	}
	recs := bagRecords(b.bytes())
	for off := 0; off < len(recs); {
		k, next := bagKeyAt(recs, off)
		fn(k)
		off = next
	}
}

// forEach invokes fn once per (keyID, value) pair in the bag. The iteration
// order is unspecified, matching the prior map-backed behaviour. fn must not
// mutate the bag.
func (b *propBag) forEach(fn func(key PropertyKeyID, val PropertyValue)) {
	if m := b.mapped(); m != nil {
		for k, v := range m {
			fn(k, v)
		}
		return
	}
	recs := bagRecords(b.bytes())
	for off := 0; off < len(recs); {
		r := bagDecodeAt(recs, off)
		fn(r.key, r.val)
		off = r.next
	}
}
