package index

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Key layouts of the token index and of the property indexes
// (docs/storage-format-v1.md §12.5, §12.6).
//
// A property-index entry key is `enc(value) ‖ entityID u64 BE` with an empty
// value. enc is order-preserving under memcmp and prefix-free: no encoding is
// a proper prefix of another (strings and byte arrays end with an escaped
// terminator, lists with 0x00, every other class is fixed-width after its
// class byte), so the entries of one value are exactly the keys that start
// with its encoding.

// Encoding constants (§2.1, §12.6).
const (
	// TokenRangeIDs is the number of ids one token-index bitset covers.
	TokenRangeIDs = 64
	// PrefixBytes is the length of the encoding prefix an oversize key keeps
	// (IndexPrefixBytes, D21).
	PrefixBytes = 256
	// HashBytes is the length of the truncated SHA-256 an oversize key keeps
	// (IndexHashBytes, D21).
	HashBytes = 16
	// MaxInlineValueBytes is the longest encoding stored whole in a key: the
	// longest whose key (encoding and 8-byte entity id) fits btree.MaxKeyBytes.
	// A longer encoding takes the oversize form (sprint 382 task 3438 FINDING
	// 4668: §12.6 states 4 056, which the tree's key limit does not admit).
	MaxInlineValueBytes = btree.MaxKeyBytes - 8
	// oversizeValueBytes is the value part of an oversize key.
	oversizeValueBytes = PrefixBytes + HashBytes
	// tokenKeyBytes is the FIXED WORDS key of the token index: w0, w1.
	tokenKeyBytes = 16
	// tokenValueBytes is the bitset value of the token index.
	tokenValueBytes = 8
	// idBytes is the entity id at the end of every property-index key.
	idBytes = 8
)

// Class bytes of the order-preserving encoding (§12.6).
const (
	classBool     byte = 0x10
	classInt      byte = 0x20
	classFloat    byte = 0x21
	classString   byte = 0x30
	classBytes    byte = 0x31
	classTime     byte = 0x40
	classTemporal byte = 0x50 // + value.TemporalKind (1–6)
	classPoint    byte = 0x60
	classList     byte = 0x70
)

const (
	signBit64 = uint64(1) << 63
	signBit32 = uint32(1) << 31
	// canonicalNaN is the bit pattern every NaN is encoded as (§12.6).
	canonicalNaN = uint64(0x7FF8_0000_0000_0000)
	// temporal binary lengths (value.Temporal.AppendBinary), kind byte included.
	temporalDateBytes     = 1 + 8
	temporalTimeBytes     = 1 + 8 + 4
	temporalDateTimeFixed = 1 + 8 + 4 + 4 + 1
	temporalDurationBytes = 1 + 8 + 8 + 8 + 4
	// point binary lengths (value.Point.AppendBinary).
	point2DBytes = 24
	point3DBytes = 32
	// nanosPerSecond converts a Time offset to nanoseconds.
	nanosPerSecond = 1_000_000_000
)

// AppendKey appends the order-preserving encoding enc(v) of §12.6 to dst.
// Every property kind is accepted. It fails with an error wrapping
// record.ErrInvalidValue for a value the property store refuses (an unknown
// kind, a nested list, an invalid temporal or point); dst is then returned
// unchanged in length.
func AppendKey(dst []byte, v value.PropertyValue) ([]byte, error) {
	return appendKeyVia(dst, nil, v)
}

// appendKeyVia is [AppendKey] with the stored form of v built in *scratch, which
// the caller owns and reuses, so an encoding allocates nothing once scratch has
// grown (rmp #3534); a nil scratch builds it on the heap.
func appendKeyVia(dst []byte, scratch *[]byte, v value.PropertyValue) ([]byte, error) {
	var ve []byte
	if scratch != nil {
		ve = (*scratch)[:0]
	} else {
		ve = make([]byte, 0, 64)
	}
	ve, err := record.AppendValue(ve, v)
	if scratch != nil {
		*scratch = ve
	}
	if err != nil {
		return dst, err
	}
	mark := len(dst)
	out, err := appendEnc(dst, record.Kind(ve[0]), ve[1:], true)
	if err != nil {
		return dst[:mark], fmt.Errorf("%w: %w", record.ErrInvalidValue, err)
	}
	return out, nil
}

// AppendEntryKey appends the B+tree key of the entry (v, id) of a property
// index to dst and returns it with the entry's flags: `enc(v) ‖ id` for an
// encoding of at most MaxInlineValueBytes, else the oversize form
// `enc[0:256] ‖ SHA-256(enc)[0:16] ‖ id` with btree.FlagOversize (D21). The
// value part of the key — the key without its last 8 bytes — is the unique
// prefix of v. Errors are those of [AppendKey]; dst is then returned
// unchanged in length. The key is built in place: nothing is allocated beyond
// the growth of dst.
func AppendEntryKey(dst []byte, v value.PropertyValue, id uint64) ([]byte, btree.EntryFlags, error) {
	mark := len(dst)
	out, err := AppendKey(dst, v)
	if err != nil {
		return dst, 0, err
	}
	out, flags := keyFormInPlace(out, mark)
	return binary.BigEndian.AppendUint64(out, id), flags, nil
}

// keyFormInPlace turns b[mark:], a full encoding, into the value part of its
// entry key: unchanged when short, else its oversize prefix and hash (D21).
func keyFormInPlace(b []byte, mark int) ([]byte, btree.EntryFlags) {
	enc := b[mark:]
	if len(enc) <= MaxInlineValueBytes {
		return b, 0
	}
	sum := sha256.Sum256(enc)
	b = b[:mark+PrefixBytes]
	return append(b, sum[:HashBytes]...), btree.FlagOversize
}

// appendKeyForm appends the value part of the entry key of the full encoding
// enc: enc itself, or the oversize prefix and hash (D21).
func appendKeyForm(dst, enc []byte) ([]byte, btree.EntryFlags) {
	if len(enc) <= MaxInlineValueBytes {
		return append(dst, enc...), 0
	}
	sum := sha256.Sum256(enc)
	dst = append(dst, enc[:PrefixBytes]...)
	return append(dst, sum[:HashBytes]...), btree.FlagOversize
}

// formMatches reports whether part, the value part of an entry key with flags
// f, is the key form of the full encoding enc.
func formMatches(part []byte, f btree.EntryFlags, enc []byte) bool {
	if len(enc) <= MaxInlineValueBytes {
		return f&btree.FlagOversize == 0 && bytes.Equal(part, enc)
	}
	if f&btree.FlagOversize == 0 || len(part) != oversizeValueBytes || !bytes.Equal(part[:PrefixBytes], enc[:PrefixBytes]) {
		return false
	}
	sum := sha256.Sum256(enc)
	return bytes.Equal(part[PrefixBytes:], sum[:HashBytes])
}

// splitEntryKey returns the value part and the entity id of a property-index
// entry key, or false when the key is shorter than an id or its form does not
// match its flags.
func splitEntryKey(key []byte, f btree.EntryFlags) ([]byte, uint64, bool) {
	n := len(key) - idBytes
	if n < 1 {
		return nil, 0, false
	}
	if f&btree.FlagOversize != 0 && n != oversizeValueBytes {
		return nil, 0, false
	}
	return key[:n], binary.BigEndian.Uint64(key[n:]), true
}

// TokenKey writes the token-index key of (token, id) into dst and returns it:
// w0 = token<<32 | stripe 0, w1 = id>>6, as little-endian words (§12.5). The
// bit of id in the entry's bitset is id & 63.
func TokenKey(dst *[tokenKeyBytes]byte, token uint32, id uint64) []byte {
	binary.LittleEndian.PutUint64(dst[0:], tokenWord(token))
	binary.LittleEndian.PutUint64(dst[8:], id>>6)
	return dst[:]
}

// tokenWord returns w0 of token's entries (stripe 0, §12.5).
func tokenWord(token uint32) uint64 { return uint64(token) << 32 }

// appendEnc appends enc of the VE1 value bytes data of kind k (no kind byte,
// §10.4) to dst. data must be exactly one encoding. top reports whether a list
// is allowed. It allocates only to grow dst.
func appendEnc(dst []byte, k record.Kind, data []byte, top bool) ([]byte, error) {
	n, out, err := encValue(dst, k, data, top)
	if err != nil {
		return dst, err
	}
	if n != len(data) {
		return dst, errMalformed("trailing bytes after a value")
	}
	return out, nil
}

// errMalformed returns the error of a malformed VE1 value.
func errMalformed(reason string) error {
	return fmt.Errorf("index: malformed property value: %s", reason)
}

// encValue appends enc of the VE1 value bytes at the head of data and returns
// the bytes consumed.
func encValue(dst []byte, k record.Kind, data []byte, top bool) (int, []byte, error) {
	switch k {
	case record.KindBool:
		if len(data) < 1 || data[0] > 1 {
			return 0, dst, errMalformed("boolean")
		}
		return 1, append(dst, classBool, data[0]), nil
	case record.KindInt64:
		i, n := binary.Varint(data)
		if n <= 0 {
			return 0, dst, errMalformed("integer")
		}
		return n, appendSigned(append(dst, classInt), i), nil
	case record.KindFloat64:
		if len(data) < 8 {
			return 0, dst, errMalformed("float")
		}
		return 8, appendFloat(append(dst, classFloat), math.Float64frombits(binary.LittleEndian.Uint64(data))), nil
	case record.KindString, record.KindBytes:
		body, n, err := lengthPrefixed(data)
		if err != nil {
			return 0, dst, err
		}
		class := classString
		if k == record.KindBytes {
			class = classBytes
		}
		return n, appendEscaped(append(dst, class), body), nil
	case record.KindTime:
		ns, n := binary.Varint(data)
		if n <= 0 {
			return 0, dst, errMalformed("time")
		}
		return n, appendSigned(append(dst, classTime), ns), nil
	case record.KindTemporal:
		body, n, err := lengthPrefixed(data)
		if err != nil {
			return 0, dst, err
		}
		out, err := appendTemporal(dst, body)
		return n, out, err
	case record.KindPoint:
		body, n, err := lengthPrefixed(data)
		if err != nil {
			return 0, dst, err
		}
		out, err := appendPoint(dst, body)
		return n, out, err
	case record.KindList:
		if !top {
			return 0, dst, errMalformed("nested list")
		}
		return appendList(dst, data)
	default:
		return 0, dst, errMalformed("unknown kind")
	}
}

// lengthPrefixed reads a uvarint length and the body it announces at the head
// of b; it returns the body (aliasing b) and the bytes consumed.
func lengthPrefixed(b []byte) ([]byte, int, error) {
	l, h := binary.Uvarint(b)
	if h <= 0 {
		return nil, 0, errMalformed("length")
	}
	if l > uint64(len(b)-h) { //nolint:gosec // G115: h <= len(b), so len(b)-h is non-negative
		return nil, 0, errMalformed("length overruns its buffer")
	}
	end := h + int(l) //nolint:gosec // G115: l <= len(b)-h checked above
	return b[h:end], end, nil
}

// appendList appends enc of the value bytes of a flat list: each element as
// class ‖ encoding, then the terminator 0x00 (§12.6).
func appendList(dst, b []byte) (int, []byte, error) {
	count, off := binary.Uvarint(b)
	if off <= 0 {
		return 0, dst, errMalformed("list count")
	}
	// Every element takes at least three bytes (kind, length, payload).
	if count > uint64(len(b)-off)/3 { //nolint:gosec // G115: off <= len(b), so len(b)-off is non-negative
		return 0, dst, errMalformed("list count overruns its buffer")
	}
	dst = append(dst, classList)
	for range count {
		if off >= len(b) {
			return 0, dst, errMalformed("list element overruns its buffer")
		}
		k := record.Kind(b[off])
		payload, n, err := lengthPrefixed(b[off+1:])
		if err != nil {
			return 0, dst, err
		}
		used, out, err := encValue(dst, k, payload, false)
		if err != nil {
			return 0, dst, err
		}
		if used != len(payload) {
			return 0, dst, errMalformed("list element length")
		}
		dst = out
		off += 1 + n
	}
	return off, append(dst, 0x00), nil
}

// appendSigned appends v as u64 BE of uint64(v) ^ 1<<63.
func appendSigned(dst []byte, v int64) []byte {
	return binary.BigEndian.AppendUint64(dst, uint64(v)^signBit64) //nolint:gosec // G115: two's-complement reinterpretation by design (§12.6)
}

// appendSigned32 appends v as u32 BE of uint32(v) ^ 1<<31.
func appendSigned32(dst []byte, v int32) []byte {
	return binary.BigEndian.AppendUint32(dst, uint32(v)^signBit32) //nolint:gosec // G115: two's-complement reinterpretation by design (§12.6)
}

// floatKey returns the order-preserving word of f: −0 is +0, every NaN is the
// canonical NaN (sorting after +Inf), negatives are complemented and
// non-negatives get their sign bit set.
func floatKey(f float64) uint64 {
	var bits uint64
	switch {
	case math.IsNaN(f):
		bits = canonicalNaN
	case f == 0:
		bits = 0
	default:
		bits = math.Float64bits(f)
	}
	if bits&signBit64 != 0 {
		return ^bits
	}
	return bits ^ signBit64
}

// appendFloat appends the order-preserving encoding of f (§12.6 Float64 rule).
func appendFloat(dst []byte, f float64) []byte {
	return binary.BigEndian.AppendUint64(dst, floatKey(f))
}

// appendEscaped appends b with every 0x00 escaped as 0x00 0xFF, then the
// terminator 0x00 0x01 (§12.6 String rule), which keeps byte order and makes
// the encoding prefix-free.
func appendEscaped(dst, b []byte) []byte {
	for {
		i := bytes.IndexByte(b, 0)
		if i < 0 {
			break
		}
		dst = append(dst, b[:i+1]...)
		dst = append(dst, 0xFF)
		b = b[i+1:]
	}
	dst = append(dst, b...)
	return append(dst, 0x00, 0x01)
}

// appendTemporal appends enc of an value.Temporal binary encoding (kind byte,
// then little-endian fields; graph/lpg/temporal.go AppendBinary) without
// building the value: class 0x50 + kind, then the fields of §12.6.
func appendTemporal(dst, b []byte) ([]byte, error) {
	if len(b) < 1 {
		return dst, errMalformed("empty temporal")
	}
	k := value.TemporalKind(b[0])
	i64 := func(off int) int64 { return int64(binary.LittleEndian.Uint64(b[off:])) } //nolint:gosec // G115: reinterpretation of the stored field
	i32 := func(off int) int32 { return int32(binary.LittleEndian.Uint32(b[off:])) } //nolint:gosec // G115: reinterpretation of the stored field
	u32 := func(off int) int64 { return int64(binary.LittleEndian.Uint32(b[off:])) }
	dst = append(dst, classTemporal+b[0])
	switch k {
	case value.TemporalDate, value.TemporalLocalTime:
		if len(b) != temporalDateBytes {
			return dst, errMalformed("temporal length")
		}
		return appendSigned(dst, i64(1)), nil
	case value.TemporalTime:
		if len(b) != temporalTimeBytes {
			return dst, errMalformed("temporal length")
		}
		off := i32(9)
		dst = appendSigned(dst, i64(1)-int64(off)*nanosPerSecond)
		return appendSigned32(dst, off), nil
	case value.TemporalLocalDateTime:
		if len(b) != temporalTimeBytes {
			return dst, errMalformed("temporal length")
		}
		dst = appendSigned(dst, i64(1))
		return appendSigned(dst, u32(9)), nil
	case value.TemporalDateTime:
		if len(b) < temporalDateTimeFixed || len(b) != temporalDateTimeFixed+int(b[17]) {
			return dst, errMalformed("temporal length")
		}
		dst = appendSigned(dst, i64(1))
		dst = appendSigned(dst, u32(9))
		dst = appendSigned32(dst, i32(13))
		return appendEscaped(dst, b[temporalDateTimeFixed:]), nil
	case value.TemporalDuration:
		if len(b) != temporalDurationBytes {
			return dst, errMalformed("temporal length")
		}
		dst = appendSigned(dst, i64(1))
		dst = appendSigned(dst, i64(9))
		dst = appendSigned(dst, i64(17))
		return appendSigned(dst, u32(25)), nil
	default:
		return dst, errMalformed("temporal kind")
	}
}

// appendPoint appends enc of an value.Point binary encoding (SRID i64, x, y and,
// for a 3D SRID, z, little-endian; graph/lpg/point.go AppendBinary).
func appendPoint(dst, b []byte) ([]byte, error) {
	if len(b) != point2DBytes && len(b) != point3DBytes {
		return dst, errMalformed("point length")
	}
	dst = appendSigned(append(dst, classPoint), int64(binary.LittleEndian.Uint64(b))) //nolint:gosec // G115: reinterpretation of the stored SRID
	for off := 8; off < len(b); off += 8 {
		dst = appendFloat(dst, math.Float64frombits(binary.LittleEndian.Uint64(b[off:])))
	}
	return dst, nil
}

// prefixSuccessor returns the smallest byte string greater than every string
// that starts with p, appended to dst: p with its last non-0xFF byte
// incremented and the bytes after it dropped. ok is false when p is empty or
// all 0xFF (no such string: the range is unbounded above).
func prefixSuccessor(dst, p []byte) ([]byte, bool) {
	for i := len(p) - 1; i >= 0; i-- {
		if p[i] != 0xFF {
			dst = append(dst, p[:i]...)
			return append(dst, p[i]+1), true
		}
	}
	return dst, false
}
