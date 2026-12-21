package boltwire

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

// stringKinds are the randgen string kinds a PackStream string may carry;
// InvalidUTF8 is included because the codec must preserve any byte string.
var stringKinds = []randgen.StringKind{
	randgen.ASCII, randgen.UTF8, randgen.InvalidUTF8, randgen.RealisticBlock, randgen.Token,
}

// sizeBoundaries are the element and byte counts at which PackStream changes
// its size marker (packstream/index.adoc: tiny 0..15, 8-bit, 16-bit and 32-bit
// size fields), with their neighbours.
var sizeBoundaries = []int{0, 1, 15, 16, 17, 255, 256, 257, 65535, 65536, 65537}

// genValue returns a random PackStream value of every kind, biased to marker
// boundaries, nested at most depth levels, its string and byte payloads
// drawing from *budget bytes.
func genValue(r *rand.Rand, depth int, budget *int) packstream.Value {
	k := r.IntN(9)
	if depth <= 0 && k >= 6 {
		k = r.IntN(6)
	}
	switch k {
	case 0:
		return nil
	case 1:
		return randgen.Bool(r)
	case 2:
		return randgen.Int64(r, math.MinInt64, math.MaxInt64)
	case 3:
		return randgen.Float64(r, math.Inf(-1), math.Inf(1))
	case 4:
		n := genLen(r, budget)
		return slices.Clone(randgen.Bytes(r, n))
	case 5:
		return genString(r, budget)
	case 6:
		n := genCount(r)
		l := make([]packstream.Value, n)
		for i := range l {
			l[i] = genValue(r, depth-1, budget)
		}
		return l
	case 7:
		n := genCount(r)
		m := make(map[string]packstream.Value, n)
		for range n {
			m[genString(r, budget)] = genValue(r, depth-1, budget)
		}
		return m
	default:
		s := packstream.Struct{Tag: byte(r.IntN(128)), Fields: make([]packstream.Value, r.IntN(16))}
		for i := range s.Fields {
			s.Fields[i] = genValue(r, depth-1, budget)
		}
		return s
	}
}

// genLen draws a payload length from *budget, biased to the size boundaries.
func genLen(r *rand.Rand, budget *int) int {
	n := r.IntN(40)
	if r.IntN(4) == 0 {
		n = testfw.Pick(r, sizeBoundaries)
	}
	n = min(n, *budget)
	*budget -= n
	return n
}

// genCount draws a small collection size, sometimes exactly 15 or 16.
func genCount(r *rand.Rand) int {
	if r.IntN(8) == 0 {
		return 15 + r.IntN(2)
	}
	return r.IntN(5)
}

// genString draws a string of any kind from *budget.
func genString(r *rand.Rand, budget *int) string {
	s := randgen.String(r, testfw.Pick(r, stringKinds), min(*budget, 300))
	*budget -= len(s)
	return s
}

// valueEqual reports whether a and b are the same PackStream value: floats
// compare by bit pattern, and an empty list, map or byte array equals its nil
// form (the wire cannot distinguish them).
func valueEqual(a, b packstream.Value) bool {
	switch x := a.(type) {
	case nil:
		return b == nil
	case bool, int64, string:
		return a == b
	case float64:
		y, ok := b.(float64)
		return ok && math.Float64bits(x) == math.Float64bits(y)
	case []byte:
		y, ok := b.([]byte)
		return ok && bytes.Equal(x, y)
	case []packstream.Value:
		y, ok := b.([]packstream.Value)
		return ok && slices.EqualFunc(x, y, valueEqual)
	case map[string]packstream.Value:
		y, ok := b.(map[string]packstream.Value)
		if !ok || len(x) != len(y) {
			return false
		}
		for k, v := range x {
			w, ok := y[k]
			if !ok || !valueEqual(v, w) {
				return false
			}
		}
		return true
	case packstream.Struct:
		y, ok := b.(packstream.Struct)
		return ok && x.Tag == y.Tag && slices.EqualFunc(x.Fields, y.Fields, valueEqual)
	default:
		return false
	}
}

// encode returns the PackStream encoding of v.
func encode(v packstream.Value) ([]byte, error) {
	var buf bytes.Buffer
	enc := packstream.NewEncoder(&buf)
	if err := enc.WriteValue(v); err != nil {
		return nil, err
	}
	if err := enc.Flush(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// decodeAll decodes every value of b and requires the input to be consumed.
func decodeAll(b []byte) ([]packstream.Value, error) {
	rd := bytes.NewReader(b)
	dec := packstream.NewDecoder(rd)
	var out []packstream.Value
	for rd.Len() > 0 {
		v, err := dec.ReadValue()
		if err != nil {
			return out, err
		}
		out = append(out, v)
	}
	return out, nil
}

// roundTrip encodes v, decodes it, and fails t unless the decoded value equals
// v and consumed the whole encoding. It returns the encoding.
func roundTrip(t *testing.T, v packstream.Value) []byte {
	t.Helper()
	b, err := encode(v)
	if err != nil {
		t.Fatalf("encode %s: %v", describe(v), err)
	}
	got, err := decodeAll(b)
	if err != nil {
		t.Fatalf("decode %s (% x...): %v", describe(v), head(b), err)
	}
	if len(got) != 1 || !valueEqual(v, got[0]) {
		t.Fatalf("round trip of %s: decoded %d values, first %s; encoding % x...", describe(v), len(got), describeFirst(got), head(b))
	}
	return b
}

// head returns at most the first 24 bytes of b, for failure messages.
func head(b []byte) []byte { return b[:min(len(b), 24)] }

func describeFirst(vs []packstream.Value) string {
	if len(vs) == 0 {
		return "none"
	}
	return describe(vs[0])
}

// describe renders v briefly: kind, size, and a short value.
func describe(v packstream.Value) string {
	switch x := v.(type) {
	case float64:
		return fmt.Sprintf("float %#016x", math.Float64bits(x))
	case string:
		return fmt.Sprintf("string(%d bytes) %q", len(x), x[:min(len(x), 16)])
	case []byte:
		return fmt.Sprintf("bytes(%d)", len(x))
	case []packstream.Value:
		return fmt.Sprintf("list(%d)", len(x))
	case map[string]packstream.Value:
		return fmt.Sprintf("map(%d)", len(x))
	case packstream.Struct:
		return fmt.Sprintf("struct(tag %#x, %d fields)", x.Tag, len(x.Fields))
	default:
		return fmt.Sprintf("%T %v", v, v)
	}
}

// specHeader is the reference encoding of a marker plus size, written from the
// PackStream marker table (packstream/index.adoc): the tiny form below 16 when
// tiny is non-zero, then the 8-, 16- and 32-bit size forms.
func specHeader(tiny, m8, m16, m32 byte, n int) []byte {
	switch {
	case tiny != 0 && n < 16:
		return []byte{tiny | byte(n)}
	case n <= math.MaxUint8:
		return []byte{m8, byte(n)}
	case n <= math.MaxUint16:
		return binary.BigEndian.AppendUint16([]byte{m16}, uint16(n))
	default:
		return binary.BigEndian.AppendUint32([]byte{m32}, uint32(n))
	}
}

// specEncode is the reference PackStream encoder: the most compact marker of
// each value, per packstream/index.adoc. Map entries are written in sorted key
// order, so its output equals the codec's only for maps of at most one entry.
func specEncode(v packstream.Value) []byte {
	return appendSpec(nil, v)
}

func appendSpec(b []byte, v packstream.Value) []byte {
	switch x := v.(type) {
	case nil:
		return append(b, 0xC0)
	case bool:
		if x {
			return append(b, 0xC3)
		}
		return append(b, 0xC2)
	case int64:
		switch {
		case x >= -16 && x <= 127:
			return append(b, byte(x))
		case x >= math.MinInt8 && x <= math.MaxInt8:
			return append(b, 0xC8, byte(x))
		case x >= math.MinInt16 && x <= math.MaxInt16:
			return binary.BigEndian.AppendUint16(append(b, 0xC9), uint16(x))
		case x >= math.MinInt32 && x <= math.MaxInt32:
			return binary.BigEndian.AppendUint32(append(b, 0xCA), uint32(x))
		default:
			return binary.BigEndian.AppendUint64(append(b, 0xCB), uint64(x))
		}
	case float64:
		return binary.BigEndian.AppendUint64(append(b, 0xC1), math.Float64bits(x))
	case []byte:
		return append(append(b, specHeader(0, 0xCC, 0xCD, 0xCE, len(x))...), x...)
	case string:
		return append(append(b, specHeader(0x80, 0xD0, 0xD1, 0xD2, len(x))...), x...)
	case []packstream.Value:
		b = append(b, specHeader(0x90, 0xD4, 0xD5, 0xD6, len(x))...)
		for _, e := range x {
			b = appendSpec(b, e)
		}
		return b
	case map[string]packstream.Value:
		b = append(b, specHeader(0xA0, 0xD8, 0xD9, 0xDA, len(x))...)
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			b = appendSpec(appendSpec(b, k), x[k])
		}
		return b
	case packstream.Struct:
		b = append(b, 0xB0|byte(len(x.Fields)), x.Tag)
		for _, f := range x.Fields {
			b = appendSpec(b, f)
		}
		return b
	default:
		panic(fmt.Sprintf("specEncode: %T is not a PackStream value", v))
	}
}

// hasMultiEntryMap reports whether v holds a map of more than one entry,
// whose encoded entry order is unspecified.
func hasMultiEntryMap(v packstream.Value) bool {
	switch x := v.(type) {
	case []packstream.Value:
		return slices.ContainsFunc(x, hasMultiEntryMap)
	case map[string]packstream.Value:
		if len(x) > 1 {
			return true
		}
		for _, e := range x {
			if hasMultiEntryMap(e) {
				return true
			}
		}
	case packstream.Struct:
		return slices.ContainsFunc(x.Fields, hasMultiEntryMap)
	}
	return false
}
