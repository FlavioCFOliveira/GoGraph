package record

import (
	"encoding/binary"
	"math"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Kind is the VE1 kind tag of a property value (§10.4). Its value is the
// [value.PropertyKind] enum value, which lpg never reorders or reuses; the
// guards below fail compilation if that enum ever moves.
//
// Kind is a plain value and safe for concurrent use.
type Kind uint8

// The VE1 kinds (§10.4).
const (
	KindString   = Kind(value.PropString)
	KindInt64    = Kind(value.PropInt64)
	KindFloat64  = Kind(value.PropFloat64)
	KindBool     = Kind(value.PropBool)
	KindTime     = Kind(value.PropTime)
	KindBytes    = Kind(value.PropBytes)
	KindList     = Kind(value.PropList)
	KindTemporal = Kind(value.PropTemporal)
	KindPoint    = Kind(value.PropPoint)
)

// Compile-time guards: the VE1 tags of §10.4 are fixed numbers (3394 c4289).
var (
	_ = [1]struct{}{}[KindString-1]
	_ = [1]struct{}{}[KindInt64-2]
	_ = [1]struct{}{}[KindFloat64-3]
	_ = [1]struct{}{}[KindBool-4]
	_ = [1]struct{}{}[KindTime-5]
	_ = [1]struct{}{}[KindBytes-6]
	_ = [1]struct{}{}[KindList-7]
	_ = [1]struct{}{}[KindTemporal-8]
	_ = [1]struct{}{}[KindPoint-9]
)

// Valid reports whether k is one of the nine VE1 kinds.
func (k Kind) Valid() bool { return k >= KindString && k <= KindPoint }

// Format limits (§2.1, §8.4, §10.4).
const (
	// BigValueBytes is the largest VE1 encoding (kind byte included) stored
	// inside a property block; a longer value goes to an overflow chain.
	BigValueBytes = pagefile.BigValueBytes
	// PropBlockMaxBytes is the longest property block stored inside a record;
	// a longer block is stored whole in a chain (PROPS_CHAIN, §8.3).
	PropBlockMaxBytes = pagefile.PropBlockMaxBytes
	// MaxValueBytes bounds every length the codec writes or accepts: a string,
	// byte array, list count, list element or chain. It matches the bound of
	// the previous durable engine (MaxUint32).
	MaxValueBytes = math.MaxUint32
	// outOfLine is the bit set on the kind byte of an out-of-line value (§8.4).
	outOfLine = 0x80
	// minListElemBytes is the smallest list element: kind u8, a one-byte
	// uvarint length and a one-byte payload (every scalar encoding is at least
	// one byte).
	minListElemBytes = 3
)

// AppendValue appends the VE1 encoding of v — its kind byte, then its value
// bytes — to dst. It refuses, with an error wrapping [ErrInvalidValue], an
// unknown kind, a nested list, an invalid temporal or point, a time outside the
// int64-nanosecond range, and any length above [MaxValueBytes]; dst is then
// returned unchanged in length.
func AppendValue(dst []byte, v value.PropertyValue) ([]byte, error) {
	k := Kind(v.Kind())
	if !k.Valid() {
		return dst, invalid("unknown property kind")
	}
	mark := len(dst)
	out, err := appendValueBytes(append(dst, byte(k)), v, true)
	if err != nil {
		return dst[:mark], err
	}
	return out, nil
}

// CheckValue returns the error, wrapping [ErrInvalidValue], with which [AppendValue]
// refuses v, or nil when it encodes v. It encodes nothing: a caller that makes several
// writes checks the value before the first of them.
func CheckValue(v value.PropertyValue) error { return checkValue(v, true) }

// checkValue is CheckValue; list reports whether a list is allowed at this level.
func checkValue(v value.PropertyValue, list bool) error {
	switch Kind(v.Kind()) {
	case KindString:
		if s, _ := v.String(); uint64(len(s)) > MaxValueBytes {
			return invalid("string longer than MaxValueBytes")
		}
	case KindBytes:
		if b, _ := v.Bytes(); uint64(len(b)) > MaxValueBytes {
			return invalid("byte array longer than MaxValueBytes")
		}
	case KindInt64, KindFloat64, KindBool:
	case KindTime:
		if t, _ := v.Time(); !timeInRange(t) {
			return invalid("time outside the int64-nanosecond range")
		}
	case KindTemporal:
		if t, _ := v.Temporal(); !t.Valid() {
			return invalid("invalid temporal")
		}
	case KindPoint:
		var buf [32]byte
		p, _ := v.Point()
		if _, err := p.AppendBinary(buf[:0]); err != nil {
			return invalid("invalid point")
		}
	case KindList:
		if !list {
			return invalid("nested list")
		}
		elems, _ := v.List()
		if uint64(len(elems)) > MaxValueBytes {
			return invalid("list longer than MaxValueBytes")
		}
		for i := range elems {
			if err := checkValue(elems[i], false); err != nil {
				return err
			}
		}
	default:
		if !list {
			return invalid("unknown list element kind")
		}
		return invalid("unknown property kind")
	}
	return nil
}

// timeInRange reports whether t has an int64 count of nanoseconds since 1970.
func timeInRange(t time.Time) bool {
	return !t.Before(time.Unix(0, math.MinInt64)) && !t.After(time.Unix(0, math.MaxInt64))
}

// appendValueBytes appends the value bytes of v (no kind byte). list reports
// whether a PropList is allowed (false for a list element).
func appendValueBytes(dst []byte, v value.PropertyValue, list bool) ([]byte, error) {
	switch Kind(v.Kind()) {
	case KindString:
		s, _ := v.String()
		if uint64(len(s)) > MaxValueBytes {
			return dst, invalid("string longer than MaxValueBytes")
		}
		dst = binary.AppendUvarint(dst, uint64(len(s)))
		return append(dst, s...), nil
	case KindInt64:
		i, _ := v.Int64()
		return binary.AppendVarint(dst, i), nil
	case KindFloat64:
		f, _ := v.Float64()
		return binary.LittleEndian.AppendUint64(dst, math.Float64bits(f)), nil
	case KindBool:
		b, _ := v.Bool()
		if b {
			return append(dst, 1), nil
		}
		return append(dst, 0), nil
	case KindTime:
		t, _ := v.Time()
		if !timeInRange(t) {
			return dst, invalid("time outside the int64-nanosecond range")
		}
		return binary.AppendVarint(dst, t.UnixNano()), nil
	case KindBytes:
		b, _ := v.Bytes()
		if uint64(len(b)) > MaxValueBytes {
			return dst, invalid("byte array longer than MaxValueBytes")
		}
		dst = binary.AppendUvarint(dst, uint64(len(b)))
		return append(dst, b...), nil
	case KindTemporal:
		t, _ := v.Temporal()
		mark := len(dst)
		out, err := t.AppendBinary(dst)
		if err != nil {
			return dst[:mark], invalid("invalid temporal")
		}
		return prefixLength(out, mark), nil
	case KindPoint:
		p, _ := v.Point()
		mark := len(dst)
		out, err := p.AppendBinary(dst)
		if err != nil {
			return dst[:mark], invalid("invalid point")
		}
		return prefixLength(out, mark), nil
	case KindList:
		if !list {
			return dst, invalid("nested list")
		}
		return appendList(dst, v)
	default:
		return dst, invalid("unknown property kind")
	}
}

// appendList appends the value bytes of a flat list: uvarint count, then per
// element its kind byte, uvarint payload length and payload — the element's
// value bytes of §10.4.
func appendList(dst []byte, v value.PropertyValue) ([]byte, error) {
	elems, _ := v.List()
	if uint64(len(elems)) > MaxValueBytes {
		return dst, invalid("list longer than MaxValueBytes")
	}
	dst = binary.AppendUvarint(dst, uint64(len(elems)))
	for _, e := range elems {
		k := Kind(e.Kind())
		if !k.Valid() {
			return dst, invalid("unknown list element kind")
		}
		if k == KindList {
			return dst, invalid("nested list")
		}
		dst = append(dst, byte(k))
		mark := len(dst)
		var err error
		if dst, err = appendValueBytes(dst, e, false); err != nil {
			return dst, err
		}
		dst = prefixLength(dst, mark)
	}
	return dst, nil
}

// prefixLength inserts, at dst[mark], the uvarint length of dst[mark:], moving
// those bytes up. It allocates only when dst must grow by the prefix.
func prefixLength(dst []byte, mark int) []byte {
	n := len(dst[mark:])
	var hdr [binary.MaxVarintLen64]byte
	h := binary.PutUvarint(hdr[:], uint64(len(dst[mark:])))
	dst = append(dst, hdr[:h]...)
	copy(dst[mark+h:], dst[mark:mark+n])
	copy(dst[mark:], hdr[:h])
	return dst
}

// DecodeValue decodes the value bytes data of a value of kind k (no kind byte;
// for an out-of-line value, the bytes its chain holds). data must be exactly
// one encoding. Strings and byte arrays are copied, so the result never aliases
// data. A malformed encoding returns an error wrapping [ErrCorrupt].
func DecodeValue(k Kind, data []byte) (value.PropertyValue, error) {
	v, n, err := parseValue(k, data, true, true)
	if err != nil {
		return value.PropertyValue{}, err
	}
	if n != len(data) {
		return value.PropertyValue{}, corrupt("trailing bytes after a value")
	}
	return v, nil
}

// valueLen returns the length of the value bytes of kind k at the head of b,
// checking their structure without building the value and without allocating.
func valueLen(k Kind, b []byte) (int, error) {
	_, n, err := parseValue(k, b, true, false)
	return n, err
}

// parseValue parses the value bytes of kind k at the head of b and returns the
// value (when build) and the bytes consumed. list reports whether a list is
// allowed at this level.
func parseValue(k Kind, b []byte, list, build bool) (value.PropertyValue, int, error) {
	switch k {
	case KindString, KindBytes, KindTemporal, KindPoint:
		body, n, err := lengthPrefixed(b)
		if err != nil || !build {
			return value.PropertyValue{}, n, err
		}
		v, err := buildPrefixed(k, body)
		return v, n, err
	case KindInt64:
		i, n := binary.Varint(b)
		if n <= 0 {
			return value.PropertyValue{}, 0, corrupt("malformed integer")
		}
		if !build {
			return value.PropertyValue{}, n, nil
		}
		return value.Int64Value(i), n, nil
	case KindFloat64:
		if len(b) < 8 {
			return value.PropertyValue{}, 0, corrupt("short float")
		}
		if !build {
			return value.PropertyValue{}, 8, nil
		}
		return value.Float64Value(math.Float64frombits(binary.LittleEndian.Uint64(b))), 8, nil
	case KindBool:
		if len(b) < 1 || b[0] > 1 {
			return value.PropertyValue{}, 0, corrupt("malformed boolean")
		}
		if !build {
			return value.PropertyValue{}, 1, nil
		}
		return value.BoolValue(b[0] == 1), 1, nil
	case KindTime:
		ns, n := binary.Varint(b)
		if n <= 0 {
			return value.PropertyValue{}, 0, corrupt("malformed time")
		}
		if !build {
			return value.PropertyValue{}, n, nil
		}
		return value.TimeValue(time.Unix(0, ns).UTC()), n, nil
	case KindList:
		if !list {
			return value.PropertyValue{}, 0, corrupt("nested list")
		}
		return parseList(b, build)
	default:
		return value.PropertyValue{}, 0, corrupt("unknown value kind")
	}
}

// lengthPrefixed reads a uvarint length and the body it announces at the head
// of b, returning the body (aliasing b) and the bytes consumed.
func lengthPrefixed(b []byte) (body []byte, n int, err error) {
	l, h := binary.Uvarint(b)
	if h <= 0 {
		return nil, 0, corrupt("malformed length")
	}
	if l > MaxValueBytes || l > uint64(len(b[h:])) {
		return nil, 0, corrupt("length overruns its buffer")
	}
	end := h + int(l)
	return b[h:end:end], end, nil
}

// buildPrefixed builds the value of a length-prefixed kind from its body.
func buildPrefixed(k Kind, body []byte) (value.PropertyValue, error) {
	switch k {
	case KindString:
		return value.StringValue(string(body)), nil
	case KindBytes:
		return value.BytesValue(append([]byte(nil), body...)), nil
	case KindTemporal:
		var t value.Temporal
		if err := t.UnmarshalBinary(body); err != nil {
			return value.PropertyValue{}, corrupt("malformed temporal")
		}
		return value.TemporalValue(t), nil
	default: // KindPoint
		var p value.Point
		if err := p.UnmarshalBinary(body); err != nil {
			return value.PropertyValue{}, corrupt("malformed point")
		}
		return value.PointValue(p), nil
	}
}

// parseList parses the value bytes of a flat list. The element count sizes the
// result only after it is checked against the bytes present: every element
// takes at least minListElemBytes.
func parseList(b []byte, build bool) (value.PropertyValue, int, error) {
	count, off := binary.Uvarint(b)
	if off <= 0 {
		return value.PropertyValue{}, 0, corrupt("malformed list count")
	}
	if count > uint64(len(b[off:]))/minListElemBytes {
		return value.PropertyValue{}, 0, corrupt("list count overruns its buffer")
	}
	var elems []value.PropertyValue
	if build {
		elems = make([]value.PropertyValue, 0, int(count)) //nolint:gosec // G115: count <= len(b)/3 checked above
	}
	for range count {
		if off >= len(b) {
			return value.PropertyValue{}, 0, corrupt("list element overruns its buffer")
		}
		k := Kind(b[off])
		payload, n, err := lengthPrefixed(b[off+1:])
		if err != nil {
			return value.PropertyValue{}, 0, err
		}
		v, used, err := parseValue(k, payload, false, build)
		if err != nil {
			return value.PropertyValue{}, 0, err
		}
		if used != len(payload) {
			return value.PropertyValue{}, 0, corrupt("list element length mismatch")
		}
		if build {
			elems = append(elems, v)
		}
		off += 1 + n
	}
	if !build {
		return value.PropertyValue{}, off, nil
	}
	return value.ListValue(elems), off, nil
}
