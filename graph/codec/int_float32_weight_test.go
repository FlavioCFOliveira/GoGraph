package codec

import (
	"bytes"
	"errors"
	"math"
	"strconv"
	"testing"

	"pgregory.net/rapid"
)

// fataler is the subset of testing.T and rapid.T the round-trip checks use.
type fataler interface {
	Fatalf(format string, args ...any)
}

func TestWeightCodec_Int_Roundtrip(t *testing.T) {
	t.Parallel()
	c := IntWeight()
	check := func(t fataler, want int) {
		buf, err := c.Encode(nil, want)
		if err != nil {
			t.Fatalf("Encode(%d): %v", want, err)
		}
		got, rest, err := c.Decode(buf)
		if err != nil {
			t.Fatalf("Decode(%d): %v", want, err)
		}
		if got != want || len(rest) != 0 {
			t.Fatalf("round-trip: got %d rest %d, want %d rest 0", got, len(rest), want)
		}
	}
	rapid.Check(t, func(r *rapid.T) { check(r, rapid.Int().Draw(r, "w")) })
	for _, w := range []int{0, 1, -1, 63, -64, 64, -65, math.MaxInt32, math.MinInt32, math.MaxInt, math.MinInt} {
		check(t, w)
	}
}

// TestWeightCodec_Int_WireMatchesInt64 pins the IntWeight wire form to the
// signed varint of Int and Int64Weight, so an int-weighted store and an
// int64-weighted store share one byte layout.
func TestWeightCodec_Int_WireMatchesInt64(t *testing.T) {
	t.Parallel()
	for _, w := range []int{0, -1, 300, -300, math.MaxInt, math.MinInt} {
		got, _ := IntWeight().Encode(nil, w)
		want, _ := Int64Weight().Encode(nil, int64(w))
		key, _ := Int().Encode(nil, w)
		if !bytes.Equal(got, want) || !bytes.Equal(got, key) {
			t.Fatalf("IntWeight(%d) = % x, Int64Weight = % x, Int = % x", w, got, want, key)
		}
	}
	if _, ok := IntWeight().(interface{ FixedWidth() int }); ok {
		t.Fatal("the varint int weight codec must not declare a fixed width")
	}
}

func TestWeightCodec_Int_DecodeRejects(t *testing.T) {
	t.Parallel()
	cases := map[string][]byte{
		"empty":     nil,
		"truncated": {0x80},
		"overflow":  {0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x01},
	}
	if strconv.IntSize == 32 {
		cases["out of range"], _ = Int64Weight().Encode(nil, math.MaxInt32+1)
	}
	for name, buf := range cases {
		if _, _, err := IntWeight().Decode(buf); !errors.Is(err, ErrDecode) {
			t.Fatalf("%s: err = %v, want ErrDecode", name, err)
		}
	}
}

func TestWeightCodec_Float32_Roundtrip(t *testing.T) {
	t.Parallel()
	c := Float32Weight()
	check := func(t fataler, want float32) {
		buf, err := c.Encode(nil, want)
		if err != nil {
			t.Fatalf("Encode(%v): %v", want, err)
		}
		if len(buf) != 4 {
			t.Fatalf("Encode(%v) wrote %d bytes, want 4", want, len(buf))
		}
		got, rest, err := c.Decode(buf)
		if err != nil {
			t.Fatalf("Decode(%v): %v", want, err)
		}
		if math.Float32bits(got) != math.Float32bits(want) || len(rest) != 0 {
			t.Fatalf("round-trip: got %#x rest %d, want %#x rest 0", math.Float32bits(got), len(rest), math.Float32bits(want))
		}
	}
	rapid.Check(t, func(r *rapid.T) { check(r, rapid.Float32().Draw(r, "w")) })
	edge := []float32{
		0,
		float32(math.Copysign(0, -1)),
		float32(math.Inf(+1)),
		float32(math.Inf(-1)),
		float32(math.NaN()),
		math.Float32frombits(0x7f800001), // signalling NaN, minimal payload
		math.Float32frombits(0xffc00001), // negative quiet NaN with payload
		math.MaxFloat32,
		-math.MaxFloat32,
		math.SmallestNonzeroFloat32,
		-math.SmallestNonzeroFloat32,
		-1,
	}
	for _, w := range edge {
		check(t, w)
	}
}

// TestWeightCodec_Float32_GoldenBytes locks down the wire form: 1.5 is
// 0x3FC00000, little-endian 00 00 C0 3F.
func TestWeightCodec_Float32_GoldenBytes(t *testing.T) {
	t.Parallel()
	got, _ := Float32Weight().Encode([]byte{0xAA}, 1.5)
	if want := []byte{0xAA, 0x00, 0x00, 0xC0, 0x3F}; !bytes.Equal(got, want) {
		t.Fatalf("float32 wire form drift: got % x want % x", got, want)
	}
}

func TestWeightCodec_Float32_DecodeRejectsShort(t *testing.T) {
	t.Parallel()
	for n := range 4 {
		if _, _, err := Float32Weight().Decode(make([]byte, n)); !errors.Is(err, ErrDecode) {
			t.Fatalf("Decode(%d bytes) err = %v, want ErrDecode", n, err)
		}
	}
}

// TestWeightCodec_FixedWidth pins the declared width of each fixed-width
// weight codec to the length it actually encodes, the invariant the paged
// store's weight-encoding detection checks.
func TestWeightCodec_FixedWidth(t *testing.T) {
	t.Parallel()
	type fixedWidther interface{ FixedWidth() int }
	f32, _ := Float32Weight().Encode(nil, 0)
	f64, _ := Float64Weight().Encode(nil, 0)
	for _, tc := range []struct {
		name string
		c    any
		enc  []byte
		want int
	}{
		{"float32", Float32Weight(), f32, 4},
		{"float64", Float64Weight(), f64, 8},
	} {
		fw, ok := tc.c.(fixedWidther)
		if !ok {
			t.Fatalf("%s: codec does not declare FixedWidth", tc.name)
		}
		if got := fw.FixedWidth(); got != tc.want || got != len(tc.enc) {
			t.Fatalf("%s: FixedWidth = %d, encoded %d bytes, want %d", tc.name, got, len(tc.enc), tc.want)
		}
	}
}

// FuzzWeightCodec_IntFloat32 feeds arbitrary bytes to the IntWeight and
// Float32Weight decoders: they must never panic, and every accepted value
// must re-encode to exactly the bytes it consumed.
func FuzzWeightCodec_IntFloat32(f *testing.F) {
	for _, seed := range [][]byte{nil, {0x00}, {0x7f}, {0x80}, {0x00, 0x00, 0xC0, 0x3F}, {0x01, 0x00, 0x80, 0x7F, 0xFF}} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, buf []byte) {
		if v, rest, err := IntWeight().Decode(buf); err == nil {
			enc, _ := IntWeight().Encode(nil, v)
			if consumed := buf[:len(buf)-len(rest)]; !bytes.Equal(enc, consumed) && !isNonMinimalVarint(consumed) {
				t.Fatalf("int: re-encode % x, consumed % x", enc, consumed)
			}
		}
		if v, rest, err := Float32Weight().Decode(buf); err == nil {
			enc, _ := Float32Weight().Encode(nil, v)
			if consumed := buf[:len(buf)-len(rest)]; !bytes.Equal(enc, consumed) {
				t.Fatalf("float32: re-encode % x, consumed % x", enc, consumed)
			}
		}
	})
}

// isNonMinimalVarint reports whether b is a varint padded with redundant
// continuation groups (e.g. 0x80 0x00 for zero): binary.Varint accepts it,
// but the canonical encoder never produces it.
func isNonMinimalVarint(b []byte) bool {
	return len(b) > 1 && b[len(b)-1] == 0x00
}
