package record

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

func time0(ns int64) time.Time { return time.Unix(0, ns).UTC() }

// TestVE1GoldenVectors pins every kind of §10.4 to bytes written by hand from
// the table, never from the encoder.
func TestVE1GoldenVectors(t *testing.T) {
	f15 := []byte{0, 0, 0, 0, 0, 0, 0xF8, 0x3F} // 1.5 = 0x3FF8000000000000 LE
	tests := []struct {
		name string
		v    value.PropertyValue
		want []byte
	}{
		{"string", value.StringValue("héllo"), append([]byte{1, 6}, "héllo"...)},
		{"int64 -1 zigzag", value.Int64Value(-1), []byte{2, 0x01}},
		{"int64 300 zigzag", value.Int64Value(300), []byte{2, 0xD8, 0x04}},
		{"float64 1.5", value.Float64Value(1.5), append([]byte{3}, f15...)},
		{"bool true", value.BoolValue(true), []byte{4, 1}},
		{"bool false", value.BoolValue(false), []byte{4, 0}},
		{"time 1ns", value.TimeValue(time0(1)), []byte{5, 0x02}},
		{"time -1ns", value.TimeValue(time0(-1)), []byte{5, 0x01}},
		{"bytes", value.BytesValue([]byte{0xFF, 0x00}), []byte{6, 2, 0xFF, 0x00}},
		{"list [1, \"a\", true]", value.ListValue([]value.PropertyValue{value.Int64Value(1), value.StringValue("a"), value.BoolValue(true)}),
			[]byte{7, 3, 2, 1, 0x02, 1, 2, 1, 'a', 4, 1, 1}},
		{"empty list", value.ListValue(nil), []byte{7, 0}},
		{"temporal date", value.TemporalValue(value.Temporal{Kind: value.TemporalDate, Days: 3}),
			[]byte{8, 9, byte(value.TemporalDate), 3, 0, 0, 0, 0, 0, 0, 0}},
		{"point 2D", value.PointValue(value.Point{SRID: 7203, X: 1.5, Y: 1.5}),
			append(append(append([]byte{9, 24}, le64b(7203)...), f15...), f15...)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := AppendValue([]byte{0xEE}, tt.v)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got[1:], tt.want) || got[0] != 0xEE {
				t.Fatalf("AppendValue = %x, want %x", got[1:], tt.want)
			}
			dec, err := DecodeValue(Kind(tt.want[0]), tt.want[1:])
			if err != nil || !valEq(dec, tt.v) {
				t.Fatalf("DecodeValue = %v, %v", dec, err)
			}
			pre, n, err := DecodeValuePrefix(append(append([]byte(nil), tt.want...), 0xAA, 0xBB))
			if err != nil || n != len(tt.want) || !valEq(pre, tt.v) {
				t.Fatalf("DecodeValuePrefix = %v, %d, %v", pre, n, err)
			}
		})
	}
}

func le64b(v uint64) []byte { return binary.LittleEndian.AppendUint64(nil, v) }

func TestVE1RoundTripEveryKind(t *testing.T) {
	seen := map[value.PropertyKind]bool{}
	for _, v := range sampleValues(t) {
		seen[v.Kind()] = true
		enc, err := AppendValue(nil, v)
		if err != nil {
			t.Fatalf("AppendValue(%v): %v", v.Kind(), err)
		}
		if Kind(enc[0]) != Kind(v.Kind()) {
			t.Fatalf("kind byte %d for %v", enc[0], v.Kind())
		}
		dec, err := DecodeValue(Kind(enc[0]), enc[1:])
		if err != nil || !valEq(dec, v) {
			t.Fatalf("round trip of %v = %v, %v", v.Kind(), dec, err)
		}
		if n, err := valueLen(Kind(enc[0]), enc[1:]); err != nil || n != len(enc)-1 {
			t.Fatalf("valueLen = %d, %v; want %d", n, err, len(enc)-1)
		}
		// Decoded strings and byte arrays never alias the input.
		if b, ok := dec.Bytes(); ok && len(b) > 0 {
			enc[len(enc)-1] ^= 0xFF
			if b2, _ := dec.Bytes(); !bytes.Equal(b2, b) || valEq(dec, mustDecode(t, enc)) {
				t.Fatal("decoded bytes alias the encoding")
			}
		}
	}
	for k := value.PropString; k <= value.PropPoint; k++ {
		if !seen[k] {
			t.Fatalf("value.PropertyKind %d not covered", k)
		}
	}
}

func mustDecode(t *testing.T, enc []byte) value.PropertyValue {
	t.Helper()
	v, err := DecodeValue(Kind(enc[0]), enc[1:])
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestVE1EncoderRefusals(t *testing.T) {
	tests := []struct {
		name string
		v    value.PropertyValue
	}{
		{"zero value", value.PropertyValue{}},
		{"nested list", value.ListValue([]value.PropertyValue{value.ListValue(nil)})},
		{"invalid temporal", value.TemporalValue(value.Temporal{Kind: 99})},
		{"invalid point", value.PointValue(value.Point{SRID: 1})},
		{"list with invalid element", value.ListValue([]value.PropertyValue{value.Int64Value(1), {}})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dst := []byte{1, 2, 3}
			got, err := AppendValue(dst, tt.v)
			if !errors.Is(err, ErrInvalidValue) || len(got) != 3 {
				t.Fatalf("AppendValue = %x, %v; want ErrInvalidValue and dst unchanged", got, err)
			}
		})
	}
}

func TestVE1DecoderRejections(t *testing.T) {
	tests := []struct {
		name string
		kind Kind
		data []byte
	}{
		{"unknown kind 0", 0, []byte{0}},
		{"unknown kind 10", 10, []byte{0}},
		{"out-of-line kind", KindString | outOfLine, []byte{0}},
		{"string length overrun", KindString, []byte{5, 'a'}},
		{"string trailing byte", KindString, []byte{1, 'a', 'b'}},
		{"string malformed length", KindString, []byte{0x80}},
		{"string length above MaxValueBytes", KindString, binary.AppendUvarint(nil, MaxValueBytes+1)},
		{"int64 empty", KindInt64, nil},
		{"int64 overlong varint", KindInt64, bytes.Repeat([]byte{0xFF}, 11)},
		{"float short", KindFloat64, make([]byte, 7)},
		{"bool 2", KindBool, []byte{2}},
		{"bool empty", KindBool, nil},
		{"time empty", KindTime, nil},
		{"temporal garbage", KindTemporal, []byte{2, 0xEE, 0xEE}},
		{"point wrong length", KindPoint, append([]byte{9}, make([]byte, 9)...)},
		{"list nested", KindList, []byte{1, byte(KindList), 1, 0}},
		{"list element length mismatch", KindList, []byte{1, byte(KindInt64), 2, 0x02, 0x00}},
		{"list count overrun", KindList, []byte{5, byte(KindBool), 1, 1}},
		{"list element unknown kind", KindList, []byte{1, 0x20, 1, 0}},
		{"list element out of line", KindList, []byte{1, byte(KindBool) | outOfLine, 1, 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := DecodeValue(tt.kind, tt.data); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("DecodeValue = %v, want ErrCorrupt", err)
			}
		})
	}
	if _, _, err := DecodeValuePrefix(nil); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("DecodeValuePrefix(nil) = %v", err)
	}
	if _, _, err := DecodeValuePrefix([]byte{byte(KindString) | outOfLine, 0}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("DecodeValuePrefix(out of line) = %v", err)
	}
}

// TestVE1HostileLengthNotAllocated feeds length and count fields far above the
// bytes present and asserts the decoder fails without allocating what they
// announce (§1.4 rule 3).
func TestVE1HostileLengthNotAllocated(t *testing.T) {
	tests := []struct {
		name string
		kind Kind
		data []byte
	}{
		{"string 4 GiB", KindString, binary.AppendUvarint(nil, math.MaxUint32)},
		{"bytes 4 GiB", KindBytes, append(binary.AppendUvarint(nil, math.MaxUint32), 1, 2, 3)},
		{"list 2^62 elements", KindList, append(binary.AppendUvarint(nil, 1<<62), 4, 1, 1)},
		{"list 1M elements in 30 bytes", KindList, append(binary.AppendUvarint(nil, 1<<20), make([]byte, 30)...)},
		{"temporal 4 GiB", KindTemporal, binary.AppendUvarint(nil, math.MaxUint32)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := DecodeValue(tt.kind, tt.data); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("DecodeValue = %v, want ErrCorrupt", err)
			}
			per := allocBytesPer(100, func() { _, _ = DecodeValue(tt.kind, tt.data) })
			if per > 1024 {
				t.Fatalf("a refused hostile value allocates %d B per decode", per)
			}
		})
	}
}

func TestTimeRange(t *testing.T) {
	if _, err := AppendValue(nil, value.TimeValue(time.Unix(0, math.MaxInt64).Add(time.Nanosecond))); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("time after the int64-ns range: %v", err)
	}
	if _, err := AppendValue(nil, value.TimeValue(time.Unix(0, math.MinInt64).Add(-time.Nanosecond))); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("time before the int64-ns range: %v", err)
	}
}
