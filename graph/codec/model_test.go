package codec_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

// coder is the method set codec.Codec[T] and codec.WeightCodec[T] share.
type coder[T any] interface {
	Encode(buf []byte, v T) ([]byte, error)
	Decode(buf []byte) (T, []byte, error)
}

// panicError is a panic of Decode, reported as an error; it never wraps
// ErrDecode, so a check that requires ErrDecode rejects it.
type panicError struct{ msg string }

func (e *panicError) Error() string { return e.msg }

// safeDecode calls c.Decode and turns a panic into a *panicError.
func safeDecode[T any](c coder[T], buf []byte) (v T, rest []byte, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = &panicError{fmt.Sprintf("Decode(%x) panicked: %v", buf, p)}
		}
	}()
	return c.Decode(buf)
}

// asPanic returns err when it reports a panic, else nil.
func asPanic(err error) error {
	var pe *panicError
	if errors.As(err, &pe) {
		return pe
	}
	return nil
}

// checkRoundTrip encodes v after a prefix and decodes it followed by a
// trailer: Encode must keep the prefix, and Decode must return v and exactly
// the trailer. It then requires every proper prefix of the encoding, copied
// into a poisoned buffer, to fail with ErrDecode and never panic.
func checkRoundTrip[T any](r *rand.Rand, c coder[T], v T, eq func(a, b T) bool) error {
	prefix := randgen.Bytes(r, r.IntN(4))
	buf, err := c.Encode(prefix, v)
	if err != nil {
		return fmt.Errorf("Encode(%v): %w", v, err)
	}
	if !bytes.Equal(buf[:len(prefix)], prefix) {
		return fmt.Errorf("Encode(%v) changed the buffer's existing bytes", v)
	}
	enc := buf[len(prefix):]
	trailer := randgen.Bytes(r, r.IntN(4))
	in := append(append(randgen.Bytes(r, 0), enc...), trailer...)
	got, rest, err := safeDecode(c, in)
	switch {
	case asPanic(err) != nil:
		return err
	case err != nil:
		return fmt.Errorf("Decode(Encode(%v) = %x): %w", v, enc, err)
	case !eq(got, v):
		return fmt.Errorf("Decode(Encode(%v) = %x) = %v", v, enc, got)
	case !bytes.Equal(rest, trailer):
		return fmt.Errorf("Decode(Encode(%v) = %x) left tail %x, want %x", v, enc, rest, trailer)
	}
	for k := range len(enc) {
		cut := append(randgen.Bytes(r, 0), enc[:k]...)
		_, _, err := safeDecode(c, cut)
		switch {
		case asPanic(err) != nil:
			return err
		case !errors.Is(err, codec.ErrDecode):
			return fmt.Errorf("Decode of the %d-byte prefix %x of Encode(%v) = %x: error %w, want ErrDecode", k, cut, v, enc, err)
		}
	}
	return nil
}

// checkGarbage decodes arbitrary bytes: Decode must not panic; an error must
// wrap ErrDecode; a success must consume at least one byte, return a tail of
// buf, and decode its own re-encoding to an equal value.
func checkGarbage[T any](c coder[T], buf []byte, eq func(a, b T) bool) error {
	v, rest, err := safeDecode(c, buf)
	switch {
	case asPanic(err) != nil:
		return err
	case err != nil:
		if !errors.Is(err, codec.ErrDecode) {
			return fmt.Errorf("Decode(%x): error %w does not wrap ErrDecode", buf, err)
		}
		return nil
	case len(rest) >= len(buf) || !bytes.Equal(rest, buf[len(buf)-len(rest):]):
		return fmt.Errorf("Decode(%x) succeeded with tail %x, which is not a proper tail of the input", buf, rest)
	}
	enc, err := c.Encode(nil, v)
	if err != nil {
		return fmt.Errorf("Encode(Decode(%x) = %v): %w", buf, v, err)
	}
	again, _, err := safeDecode(c, enc)
	switch {
	case asPanic(err) != nil:
		return err
	case err != nil || !eq(again, v):
		return fmt.Errorf("Decode(%x) = %v does not survive a re-encoding (%x → %v, %w)", buf, v, enc, again, err)
	}
	return nil
}

// codecCase is one codec with its biased value generator, type-erased.
type codecCase struct {
	name      string
	roundTrip func(r *rand.Rand) error
	garbage   func(buf []byte) error
}

func newCase[T any](name string, c coder[T], gen func(*rand.Rand) T, eq func(a, b T) bool) codecCase {
	return codecCase{
		name:      name,
		roundTrip: func(r *rand.Rand) error { return checkRoundTrip(r, c, gen(r), eq) },
		garbage:   func(buf []byte) error { return checkGarbage(c, buf, eq) },
	}
}

func eqOf[T comparable](a, b T) bool { return a == b }

func eqF64(a, b float64) bool { return math.Float64bits(a) == math.Float64bits(b) }
func eqF32(a, b float32) bool { return math.Float32bits(a) == math.Float32bits(b) }

// genF64 draws a biased float64, with ±Inf, -0 and NaN payloads.
func genF64(r *rand.Rand) float64 {
	switch r.IntN(10) {
	case 0:
		return math.Float64frombits(0x7FF0000000000000 | r.Uint64()&0x000FFFFFFFFFFFFF | 1 | r.Uint64()&(1<<63)) // NaN
	case 1:
		return testfw.Pick(r, []float64{math.Inf(1), math.Inf(-1), math.Copysign(0, -1), math.MaxFloat64, math.SmallestNonzeroFloat64})
	default:
		return randgen.Float64(r, -math.MaxFloat64, math.MaxFloat64)
	}
}

// genF32 draws a biased float32, with ±Inf, -0 and NaN payloads.
func genF32(r *rand.Rand) float32 {
	switch r.IntN(10) {
	case 0:
		return math.Float32frombits(0x7F800001 | r.Uint32()&0x807FFFFF) // NaN
	case 1:
		return testfw.Pick(r, []float32{float32(math.Inf(1)), float32(math.Inf(-1)), float32(math.Copysign(0, -1)), math.MaxFloat32, math.SmallestNonzeroFloat32})
	default:
		return float32(randgen.Float64(r, -math.MaxFloat32, math.MaxFloat32))
	}
}

// genString draws a biased string of a random kind.
func genString(r *rand.Rand) string {
	kinds := []randgen.StringKind{randgen.ASCII, randgen.UTF8, randgen.InvalidUTF8, randgen.RealisticBlock, randgen.Token}
	return randgen.String(r, testfw.Pick(r, kinds), 300)
}

// pairKey is a fixed-size binary-marshalled key: 4 bytes of A, 2 of B.
type pairKey struct {
	A uint32
	B uint16
}

// MarshalBinary encodes k in 6 bytes.
func (k *pairKey) MarshalBinary() ([]byte, error) {
	return binary.LittleEndian.AppendUint16(binary.LittleEndian.AppendUint32(nil, k.A), k.B), nil
}

// UnmarshalBinary decodes exactly 6 bytes.
func (k *pairKey) UnmarshalBinary(b []byte) error {
	if len(b) != 6 {
		return fmt.Errorf("pairKey: %d bytes, want 6", len(b))
	}
	k.A, k.B = binary.LittleEndian.Uint32(b), binary.LittleEndian.Uint16(b[4:])
	return nil
}

func genPair(r *rand.Rand) pairKey {
	return pairKey{uint32(randgen.Uint64(r, 0, math.MaxUint32)), uint16(randgen.Uint64(r, 0, math.MaxUint16))}
}

// codecCases covers every codec package codec provides.
func codecCases() []codecCase {
	return []codecCase{
		newCase("Int", codec.Int(), func(r *rand.Rand) int { return int(randgen.Int64(r, math.MinInt, math.MaxInt)) }, eqOf[int]),
		newCase("Int32", codec.Int32(), func(r *rand.Rand) int32 { return int32(randgen.Int64(r, math.MinInt32, math.MaxInt32)) }, eqOf[int32]),
		newCase("Int64", codec.Int64(), func(r *rand.Rand) int64 { return randgen.Int64(r, math.MinInt64, math.MaxInt64) }, eqOf[int64]),
		newCase("Uint64", codec.Uint64(), func(r *rand.Rand) uint64 { return randgen.Uint64(r, 0, math.MaxUint64) }, eqOf[uint64]),
		newCase("String", codec.String(), genString, eqOf[string]),
		newCase("UUID", codec.UUID(), func(r *rand.Rand) [16]byte { return [16]byte(randgen.Bytes(r, 16)) }, eqOf[[16]byte]),
		newCase("BinaryMarshaler", codec.BinaryMarshaler[pairKey, *pairKey](), genPair, eqOf[pairKey]),
		newCase("Float64Weight", codec.Float64Weight(), genF64, eqF64),
		newCase("Float32Weight", codec.Float32Weight(), genF32, eqF32),
		newCase("Int64Weight", codec.Int64Weight(), func(r *rand.Rand) int64 { return randgen.Int64(r, math.MinInt64, math.MaxInt64) }, eqOf[int64]),
		newCase("IntWeight", codec.IntWeight(), func(r *rand.Rand) int { return int(randgen.Int64(r, math.MinInt, math.MaxInt)) }, eqOf[int]),
		newCase("BinaryMarshalerWeight", codec.BinaryMarshalerWeight[pairKey, *pairKey](), genPair, eqOf[pairKey]),
	}
}

// TestCodecRoundTrip requires every codec to round-trip biased values after
// a prefix and before a trailer, and to refuse every proper prefix of an
// encoding with ErrDecode, without panicking.
func TestCodecRoundTrip(t *testing.T) {
	testfw.Begin(t)
	for _, c := range codecCases() {
		t.Run(c.name, func(t *testing.T) {
			env := testfw.Begin(t)
			r := env.Rand()
			for range testfw.AtLeast(r, 200) {
				if err := c.roundTrip(r); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// TestCodecMalformed requires every codec to decode random garbage without
// panicking (error wrapping ErrDecode, or a value that survives
// re-encoding), and fixed malformed inputs to fail with ErrDecode.
func TestCodecMalformed(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	cases := codecCases()
	for range testfw.AtLeast(r, 300) {
		buf := randgen.Bytes(r, testfw.Pick(r, []int{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 16, 17, 32}))
		for _, c := range cases {
			if err := c.garbage(buf); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
		}
	}

	overlong := append(bytes.Repeat([]byte{0x80}, 10), 0x01)
	big := binary.AppendVarint(nil, 1<<40)
	prefixed := func(n uint32, body int) []byte {
		return append(binary.LittleEndian.AppendUint32(nil, n), make([]byte, body)...)
	}
	fixed := []struct {
		name   string
		decode func([]byte) error
		in     []byte
	}{
		{"Int32-out-of-range", decodeErr(codec.Int32()), big},
		{"Int-overlong-varint", decodeErr(codec.Int()), overlong},
		{"Int64-overlong-varint", decodeErr(codec.Int64()), overlong},
		{"Uint64-overlong-uvarint", decodeErr(codec.Uint64()), overlong},
		{"Int64Weight-overlong-varint", decodeErr(codec.Int64Weight()), overlong},
		{"UUID-15-bytes", decodeErr(codec.UUID()), make([]byte, 15)},
		{"String-length-beyond-body", decodeErr(codec.String()), prefixed(math.MaxUint32, 8)},
		{"Float64Weight-7-bytes", decodeErr(codec.Float64Weight()), make([]byte, 7)},
		{"Float32Weight-3-bytes", decodeErr(codec.Float32Weight()), make([]byte, 3)},
		{"BinaryMarshaler-unmarshaler-refuses", decodeErr(codec.BinaryMarshaler[pairKey, *pairKey]()), prefixed(5, 5)},
		{"BinaryMarshalerWeight-unmarshaler-refuses", decodeErr(codec.BinaryMarshalerWeight[pairKey, *pairKey]()), prefixed(7, 7)},
		{"BinaryMarshaler-short-prefix", decodeErr(codec.BinaryMarshaler[pairKey, *pairKey]()), []byte{6, 0, 0}},
	}
	for _, tc := range fixed {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			if err := tc.decode(tc.in); !errors.Is(err, codec.ErrDecode) {
				t.Fatalf("Decode(%x): error %v, want ErrDecode", tc.in, err)
			}
		})
	}
}

// decodeErr returns a function decoding with c and returning its error
// (a *panicError, which wraps no sentinel, for a panic).
func decodeErr[T any](c coder[T]) func([]byte) error {
	return func(b []byte) error {
		_, _, err := safeDecode(c, b)
		return err
	}
}

// FuzzCodec decodes fuzzed bytes with every codec (no panic, ErrDecode or a
// value that survives re-encoding) and round-trips values drawn from a
// generator seeded by the fuzzed seed.
func FuzzCodec(f *testing.F) {
	env := testfw.Begin(f)
	f.Add(uint64(0), []byte{})
	f.Add(uint64(math.MaxUint64), bytes.Repeat([]byte{0x80}, 11))
	f.Add(env.Rand().Uint64(), []byte{6, 0, 0, 0, 1, 2, 3, 4, 5, 6})
	f.Add(env.Rand().Uint64(), []byte{0xFF, 0xFF, 0xFF, 0xFF})
	cases := codecCases()
	f.Fuzz(func(t *testing.T, seed uint64, data []byte) {
		r := rand.New(rand.NewPCG(seed, seed^0x9E3779B97F4A7C15)) //nolint:gosec // G404: a seeded, reproducible generator is the point; nothing here is a secret
		for _, c := range cases {
			if err := c.garbage(data); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if err := c.roundTrip(r); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
		}
	})
}

// TestCodecDetectors feeds the codec checks deliberately broken codecs and
// requires each to report the defect with the expected message.
func TestCodecDetectors(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		name   string
		detect func(r *rand.Rand) error
		want   string
	}{
		{"codec-accepts-truncation", func(r *rand.Rand) error {
			return checkRoundTrip(r, padding{}, 1.5, eqF64)
		}, "want ErrDecode"},
		{"codec-panics", func(r *rand.Rand) error {
			return checkGarbage(panicky{}, nil, eqF64)
		}, "panicked"},
		{"codec-wrong-sentinel", func(r *rand.Rand) error {
			return checkGarbage(wrongSentinel{}, []byte{1}, eqF64)
		}, "does not wrap ErrDecode"},
		{"codec-loses-signed-zero", func(r *rand.Rand) error {
			return checkRoundTrip(r, canonical{}, math.Copysign(0, -1), eqF64)
		}, "Decode(Encode(-0)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			err := tc.detect(env.Rand())
			if err == nil {
				t.Fatal("the check accepted the broken input")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("report %q lacks %q", err, tc.want)
			}
		})
	}
}

// padding is a float64 codec that decodes a short buffer as zero-padded.
type padding struct{}

func (padding) Encode(b []byte, w float64) ([]byte, error) {
	return codec.Float64Weight().Encode(b, w)
}

func (padding) Decode(b []byte) (float64, []byte, error) {
	if len(b) < 8 {
		return 0, nil, nil
	}
	return codec.Float64Weight().Decode(b)
}

// panicky decodes without a length check.
type panicky struct{ padding }

func (panicky) Decode(b []byte) (float64, []byte, error) { return float64(b[0]), b[1:], nil }

// wrongSentinel refuses short input with an error that is not ErrDecode.
type wrongSentinel struct{ padding }

func (wrongSentinel) Decode(b []byte) (float64, []byte, error) {
	if len(b) < 8 {
		return 0, b, errors.New("short")
	}
	return codec.Float64Weight().Decode(b)
}

// canonical encodes -0 as +0.
type canonical struct{ padding }

func (canonical) Encode(b []byte, w float64) ([]byte, error) {
	if w == 0 {
		w = 0 // drops the sign of -0
	}
	return codec.Float64Weight().Encode(b, w)
}
