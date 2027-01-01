package boltwire

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

// checkSpecBytes fails t unless the codec's encoding of v equals the reference
// encoding of packstream/index.adoc.
func checkSpecBytes(t *testing.T, v packstream.Value, got []byte) {
	t.Helper()
	want := specEncode(v)
	if bytes.Equal(got, want) {
		return
	}
	i := 0
	for i < min(len(got), len(want)) && got[i] == want[i] {
		i++
	}
	t.Fatalf("encoding of %s differs from the spec at byte %d of %d: got % x..., spec % x...", describe(v), i, len(want), head(got[i:]), head(want[i:]))
}

// TestIntegerMarkerBoundaries round-trips every integer at and next to a
// marker boundary (TINY_INT −16..127, INT_8, INT_16, INT_32, INT_64) plus
// biased random integers, and requires the most compact marker of the spec.
func TestIntegerMarkerBoundaries(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	bounds := []int64{
		math.MinInt64, math.MinInt64 + 1,
		math.MinInt32 - 1, math.MinInt32, math.MinInt32 + 1,
		math.MinInt16 - 1, math.MinInt16, math.MinInt16 + 1,
		math.MinInt8 - 1, math.MinInt8, math.MinInt8 + 1,
		-17, -16, -15, -1, 0, 1, 126, 127, 128,
		math.MaxInt8 + 1, math.MaxInt16 - 1, math.MaxInt16, math.MaxInt16 + 1,
		math.MaxInt32 - 1, math.MaxInt32, math.MaxInt32 + 1,
		math.MaxInt64 - 1, math.MaxInt64,
	}
	for v := int64(-130); v <= 130; v++ {
		bounds = append(bounds, v)
	}
	for range testfw.AtLeast(r, 2000) {
		bounds = append(bounds, randgen.Int64(r, math.MinInt64, math.MaxInt64))
	}
	for _, v := range bounds {
		checkSpecBytes(t, v, roundTrip(t, v))
	}
}

// TestFloatBitExact round-trips floats by bit pattern: ±0, ±Inf, NaNs with
// distinct payloads and signs, subnormals, extremes, and biased random floats.
func TestFloatBitExact(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	n := testfw.AtLeast(r, 2000)
	bits := make([]uint64, 0, 16+2*n)
	bits = append(bits,
		0, 1<<63, // +0, −0
		0x7FF0000000000000, 0xFFF0000000000000, // ±Inf
		0x7FF8000000000000, 0xFFF8000000000000, // quiet NaN, both signs
		0x7FF0000000000001, 0x7FF4000000000000, // signalling NaN payloads
		0x7FFFFFFFFFFFFFFF, 0xFFFFFFFFFFFFFFFF, // all-ones payloads
		0x7FF8DEADBEEF0001,
		1, 0x000FFFFFFFFFFFFF, 0x0010000000000000, // subnormals, smallest normal
		0x7FEFFFFFFFFFFFFF, 0xFFEFFFFFFFFFFFFF, // ±MaxFloat64
	)
	for range n {
		bits = append(bits, r.Uint64(), math.Float64bits(randgen.Float64(r, math.Inf(-1), math.Inf(1))))
	}
	for _, b := range bits {
		v := math.Float64frombits(b)
		checkSpecBytes(t, v, roundTrip(t, v))
	}
}

// boundaryString returns a string of exactly n bytes of the given kind.
func boundaryString(env *testfw.Env, kind randgen.StringKind, n int) string {
	s := randgen.String(env.Rand(), kind, n)
	if len(s) < n {
		s += strings.Repeat("a", n-len(s))
	}
	return s
}

// TestStringAndBytesSizeBoundaries round-trips strings of every randgen kind —
// invalid UTF-8 included, which the codec must carry byte for byte because its
// godoc defines no validation — and byte arrays, at every size boundary.
func TestStringAndBytesSizeBoundaries(t *testing.T) {
	env := testfw.Begin(t)
	for _, n := range sizeBoundaries {
		for _, kind := range stringKinds {
			s := boundaryString(env, kind, n)
			checkSpecBytes(t, s, roundTrip(t, s))
		}
		b := randgen.Bytes(env.Rand(), n)
		checkSpecBytes(t, b, roundTrip(t, b))
	}
}

// TestCollectionSizeBoundaries round-trips lists and maps at every size
// boundary, and nested collections; list encodings must equal the spec bytes,
// map encodings must start with the spec header.
func TestCollectionSizeBoundaries(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, n := range sizeBoundaries {
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			l := make([]packstream.Value, n)
			for i := range l {
				l[i] = randgen.Int64(r, -200, 200)
			}
			checkSpecBytes(t, l, roundTrip(t, l))

			m := make(map[string]packstream.Value, n)
			for i := range n {
				m[fmt.Sprintf("k%d", i)] = int64(i)
			}
			got := roundTrip(t, m)
			want := specHeader(0xA0, 0xD8, 0xD9, 0xDA, n)
			if !bytes.HasPrefix(got, want) {
				t.Fatalf("map(%d) header % x, spec % x", n, head(got), want)
			}

			nested := []packstream.Value{l, map[string]packstream.Value{"l": l}, packstream.Struct{Tag: 0x4E, Fields: []packstream.Value{l}}}
			checkSpecBytes(t, nested, roundTrip(t, nested))
		})
	}
}

// TestStructFieldCounts round-trips structures of 0..15 fields with every tag
// class, and refuses 16 fields (TinyStruct only).
func TestStructFieldCounts(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for n := range 16 {
		for _, tag := range []byte{0, 0x01, 0x4E, 0x7F, byte(r.IntN(128))} {
			s := packstream.Struct{Tag: tag, Fields: make([]packstream.Value, n)}
			for i := range s.Fields {
				budget := 256
				s.Fields[i] = genValue(r, 1, &budget)
			}
			got := roundTrip(t, s)
			if !hasMultiEntryMap(s) {
				checkSpecBytes(t, s, got)
			}
		}
	}
	if _, err := encode(packstream.Struct{Fields: make([]packstream.Value, 16)}); err == nil {
		t.Fatal("a 16-field structure encoded without error; PackStream structures hold at most 15 fields")
	}
}

// TestRandomValuesRoundTrip round-trips random nested values of every kind.
func TestRandomValuesRoundTrip(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 1500) {
		budget := 1 << 14
		v := genValue(r, 4, &budget)
		got := roundTrip(t, v)
		if !hasMultiEntryMap(v) {
			checkSpecBytes(t, v, got)
		}
	}
}

// TestNestingDepthBoundary decodes 128 nested lists and rejects 129 with
// ErrNestingTooDeep; the encoder enforces the same bound.
func TestNestingDepthBoundary(t *testing.T) {
	testfw.Begin(t)
	nest := func(n int) packstream.Value {
		var v packstream.Value
		for range n {
			v = []packstream.Value{v}
		}
		return v
	}
	roundTrip(t, nest(128))
	b := append(bytes.Repeat([]byte{0x91}, 129), 0xC0)
	if _, err := decodeAll(b); !isErr(err, packstream.ErrNestingTooDeep) {
		t.Fatalf("129 nested lists: err %v, want ErrNestingTooDeep", err)
	}
	if _, err := encode(nest(130)); !isErr(err, packstream.ErrNestingTooDeep) {
		t.Fatalf("encoding 130 nested lists: err %v, want ErrNestingTooDeep", err)
	}
}

// TestDuplicateMapKeysLastWins decodes a map that repeats a key: the spec
// (packstream/index.adoc, Dictionary) requires the last value to win.
func TestDuplicateMapKeysLastWins(t *testing.T) {
	testfw.Begin(t)
	got, err := decodeAll([]byte{0xA3, 0x85, 'k', 'e', 'y', '_', '1', 0x01, 0x85, 'k', 'e', 'y', '_', '2', 0x02, 0x85, 'k', 'e', 'y', '_', '1', 0x03})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]packstream.Value{"key_1": int64(3), "key_2": int64(2)}
	if len(got) != 1 || !valueEqual(got[0], want) {
		t.Fatalf("decoded %v, want %v", got, want)
	}
}
