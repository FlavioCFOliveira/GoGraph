package codec

import (
	"encoding"
	"encoding/binary"
	"fmt"
	"math"
)

// WeightCodec encodes and decodes edge-weight values of type W. It is the
// W-side dual of [Codec] and has the same contract: Encode appends the wire
// form of w to buf and returns the extended slice; Decode reads a value
// from the head of buf, returning the decoded value, the unread tail, and
// any error.
//
// A WeightCodec whose type W is pointer-free and fixed-size may also
// declare a method FixedWidth() int returning the exact byte length of
// every encoding; the paged store then keeps the weight in fixed-width
// form (storage format §9.2). [Float64Weight] and [Float32Weight] declare
// it; the varint and length-prefixed codecs do not.
//
// Concurrency: a WeightCodec value is expected to be cheap to copy and
// safe for concurrent use; the built-in codecs in this package are
// stateless and therefore inherently safe.
type WeightCodec[W any] interface {
	// Encode appends the wire form of w to buf and returns the
	// extended slice. The returned slice may alias buf.
	Encode(buf []byte, w W) ([]byte, error)
	// Decode reads a value from the head of buf, returning the
	// decoded value, the remaining unread tail, and any error. On
	// error, value and tail are unspecified.
	Decode(buf []byte) (value W, rest []byte, err error)
}

// ---- integer weight codecs ---------------------------------------------

type int64WeightCodec struct{}

// Int64Weight returns the canonical WeightCodec[int64]. The wire form is a
// signed varint, matching [Int64] so that the on-disk shape is symmetrical
// for the common signed-integer instantiation.
func Int64Weight() WeightCodec[int64] { return int64WeightCodec{} }

func (int64WeightCodec) Encode(buf []byte, w int64) ([]byte, error) {
	return binary.AppendVarint(buf, w), nil
}

func (int64WeightCodec) Decode(buf []byte) (value int64, rest []byte, err error) {
	x, n := binary.Varint(buf)
	if n <= 0 {
		return 0, buf, fmt.Errorf("%w: int64 weight varint", ErrDecode)
	}
	return x, buf[n:], nil
}

type intWeightCodec struct{}

// IntWeight returns the canonical WeightCodec[int]. The wire form is a
// signed varint of the value as int64, identical to [Int] and
// [Int64Weight]; Decode rejects a value outside the platform's int range.
func IntWeight() WeightCodec[int] { return intWeightCodec{} }

func (intWeightCodec) Encode(buf []byte, w int) ([]byte, error) {
	return binary.AppendVarint(buf, int64(w)), nil
}

func (intWeightCodec) Decode(buf []byte) (value int, rest []byte, err error) {
	x, n := binary.Varint(buf)
	if n <= 0 {
		return 0, buf, fmt.Errorf("%w: int weight varint", ErrDecode)
	}
	if x > math.MaxInt || x < math.MinInt {
		return 0, buf, fmt.Errorf("%w: int weight out of range", ErrDecode)
	}
	return int(x), buf[n:], nil
}

// ---- floating-point weight codecs --------------------------------------

type float64WeightCodec struct{}

// Float64Weight returns the canonical WeightCodec[float64]. The wire form
// is a fixed 8-byte little-endian IEEE 754 layout produced by
// [math.Float64bits] and reconstructed by [math.Float64frombits]. The codec
// round-trips bits losslessly, including +0.0 versus -0.0, ±Inf, and every
// NaN payload; NaN comparison rules apply on read (NaN != NaN), so callers
// that store NaN weights must compare via bit pattern or [math.IsNaN]
// rather than the equality operator.
func Float64Weight() WeightCodec[float64] { return float64WeightCodec{} }

func (float64WeightCodec) Encode(buf []byte, w float64) ([]byte, error) {
	return binary.LittleEndian.AppendUint64(buf, math.Float64bits(w)), nil
}

// FixedWidth reports the codec's fixed encoding width, 8 bytes. A store
// whose weights use this codec stores them with the fixed encoding and, by
// default, copies them into adjacency entries (D18, sprint decision 543).
func (float64WeightCodec) FixedWidth() int { return 8 }

func (float64WeightCodec) Decode(buf []byte) (value float64, rest []byte, err error) {
	if len(buf) < 8 {
		return 0, buf, fmt.Errorf("%w: float64 weight body (want 8, have %d)", ErrDecode, len(buf))
	}
	return math.Float64frombits(binary.LittleEndian.Uint64(buf)), buf[8:], nil
}

type float32WeightCodec struct{}

// Float32Weight returns the canonical WeightCodec[float32]. The wire form
// is a fixed 4-byte little-endian IEEE 754 layout produced by
// [math.Float32bits] and reconstructed by [math.Float32frombits]. Like
// [Float64Weight] it round-trips bits losslessly, including +0.0 versus
// -0.0, ±Inf, and every NaN payload.
func Float32Weight() WeightCodec[float32] { return float32WeightCodec{} }

func (float32WeightCodec) Encode(buf []byte, w float32) ([]byte, error) {
	return binary.LittleEndian.AppendUint32(buf, math.Float32bits(w)), nil
}

// FixedWidth reports the codec's fixed encoding width, 4 bytes. A store
// whose weights use this codec stores them with the fixed encoding and, by
// default, copies them into adjacency entries (D18, sprint decision 543).
func (float32WeightCodec) FixedWidth() int { return 4 }

func (float32WeightCodec) Decode(buf []byte) (value float32, rest []byte, err error) {
	if len(buf) < 4 {
		return 0, buf, fmt.Errorf("%w: float32 weight body (want 4, have %d)", ErrDecode, len(buf))
	}
	return math.Float32frombits(binary.LittleEndian.Uint32(buf)), buf[4:], nil
}

// ---- BinaryMarshaler weight codec (arbitrary user weight types) --------

// BinaryMarshalerWeight returns a WeightCodec[W] that delegates encoding
// and decoding to the [encoding.BinaryMarshaler] and
// [encoding.BinaryUnmarshaler] methods on *W. The wire form is a uint32
// little-endian length prefix followed by the marshaler's opaque payload;
// Encode rejects a payload longer than math.MaxUint32 bytes.
//
// The type parameter P pins *W as the receiver for the marshaler methods,
// mirroring [BinaryMarshaler] for keys. A typical instantiation:
//
//	weights := codec.BinaryMarshalerWeight[MyWeight, *MyWeight]()
//
// where MyWeight is a value type with MarshalBinary and UnmarshalBinary
// methods declared on *MyWeight.
func BinaryMarshalerWeight[W any, P interface {
	*W
	encoding.BinaryMarshaler
	encoding.BinaryUnmarshaler
}]() WeightCodec[W] {
	return binaryMarshalerWeightCodec[W, P]{}
}

type binaryMarshalerWeightCodec[W any, P interface {
	*W
	encoding.BinaryMarshaler
	encoding.BinaryUnmarshaler
}] struct{}

func (binaryMarshalerWeightCodec[W, P]) Encode(buf []byte, w W) ([]byte, error) {
	// MarshalBinary is invoked on a pointer to a local copy of w so
	// callers see no observable mutation of their value.
	tmp := w
	data, err := P(&tmp).MarshalBinary()
	if err != nil {
		return buf, fmt.Errorf("codec: weight BinaryMarshaler returned error: %w", err)
	}
	if uint64(len(data)) > math.MaxUint32 {
		return buf, fmt.Errorf("codec: weight BinaryMarshaler payload exceeds uint32 (%d bytes)", len(data))
	}
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(data)))
	return append(buf, data...), nil
}

func (binaryMarshalerWeightCodec[W, P]) Decode(buf []byte) (value W, rest []byte, err error) {
	if len(buf) < 4 {
		return value, buf, fmt.Errorf("%w: BinaryMarshaler weight length prefix", ErrDecode)
	}
	n := binary.LittleEndian.Uint32(buf)
	rest = buf[4:]
	if uint64(len(rest)) < uint64(n) {
		return value, buf, fmt.Errorf("%w: BinaryMarshaler weight body (want %d, have %d)", ErrDecode, n, len(rest))
	}
	if uerr := P(&value).UnmarshalBinary(rest[:n]); uerr != nil {
		var zero W
		return zero, buf, fmt.Errorf("%w: BinaryUnmarshaler weight: %v", ErrDecode, uerr) //nolint:errorlint // wrap with sentinel + verb message
	}
	return value, rest[n:], nil
}
