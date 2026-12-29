package codec

import (
	"encoding"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// Codec encodes and decodes node-key values of type N. Implementations
// append the encoded form to the caller-supplied buffer and reverse the
// process from the head of a buffer, returning the decoded value plus the
// unread tail. The append-style API keeps the common path zero-alloc when
// callers reuse a scratch buffer.
//
// Concurrency: a Codec value is expected to be cheap to copy and safe for
// concurrent use; the built-in codecs in this package are stateless and
// therefore inherently safe.
type Codec[N comparable] interface {
	// Encode appends the wire form of v to buf and returns the
	// extended slice. The returned slice may alias buf.
	Encode(buf []byte, v N) ([]byte, error)
	// Decode reads a value from the head of buf, returning the
	// decoded value, the remaining unread tail, and any error. On
	// error, value and tail are unspecified.
	Decode(buf []byte) (value N, rest []byte, err error)
}

// Named is an optional interface of a [Codec] or a [WeightCodec]: it identifies the wire
// form. A store records the names of its codecs when it is created and refuses to be
// opened with others, which would read keys as other values or write keys in a second
// form. The name must change when the bytes written for a value change. It is at most 64
// bytes of UTF-8 without a zero byte, and must be the same on every call.
//
// The built-in codecs have names that describe the bytes and not the Go type, so a store
// written with [Int] may be opened with [Int64]. A codec without a name works, but a store
// cannot tell two such codecs apart: give your own codec a name before you create a store
// with it. A store keeps the name, or its absence, that it was created with.
//
// Concurrency: CodecName is called from any goroutine, and must be safe for that.
type Named interface{ CodecName() string }

// Name returns the name of codec c, a [Codec] or a [WeightCodec], or "" when it has none
// or is nil.
func Name(c any) string {
	if n, ok := c.(Named); ok {
		return n.CodecName()
	}
	return ""
}

// The names of the wire forms of the built-in codecs. They are part of the storage
// format: a form that changes gets a new name.
const (
	nameString  = "gograph/string-u32"
	nameVarint  = "gograph/varint"
	nameUvarint = "gograph/uvarint"
	nameUUID    = "gograph/uuid"
	nameFloat64 = "gograph/float64-le"
	nameFloat32 = "gograph/float32-le"
)

// ErrDecode is the sentinel returned by built-in codecs whenever the input
// buffer is too short, malformed, or violates a length or range invariant
// (e.g. an invalid varint, an oversize length prefix, an out-of-range
// value).
var ErrDecode = errors.New("codec: malformed payload")

// ---- string codec ------------------------------------------------------

type stringCodec struct{}

// String returns the canonical Codec[string]. The wire form is a uint32
// little-endian length prefix followed by the UTF-8 bytes. Encode rejects a
// string longer than math.MaxUint32 bytes.
func String() Codec[string] { return stringCodec{} }

func (stringCodec) Encode(buf []byte, v string) ([]byte, error) {
	// Without this rejection a node key >= 4 GiB truncated its length
	// prefix and Decode then read the wrong body (rmp #2742).
	if uint64(len(v)) > math.MaxUint32 {
		return buf, fmt.Errorf("codec: string node key exceeds uint32 (%d bytes)", len(v))
	}
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(v)))
	return append(buf, v...), nil
}

func (stringCodec) Decode(buf []byte) (value string, rest []byte, err error) {
	if len(buf) < 4 {
		return "", buf, fmt.Errorf("%w: string length prefix", ErrDecode)
	}
	n := binary.LittleEndian.Uint32(buf)
	rest = buf[4:]
	if uint64(len(rest)) < uint64(n) {
		return "", buf, fmt.Errorf("%w: string body (want %d, have %d)", ErrDecode, n, len(rest))
	}
	// Copy the payload so the returned value does not alias buf.
	value = string(rest[:n])
	return value, rest[n:], nil
}

// ---- integer codecs (signed via varint, unsigned via uvarint) ----------

type intCodec struct{}

// Int returns the canonical Codec[int]. The wire form is a signed varint
// ([binary.AppendVarint] of the value as int64).
func Int() Codec[int] { return intCodec{} }

func (intCodec) Encode(buf []byte, v int) ([]byte, error) {
	return binary.AppendVarint(buf, int64(v)), nil
}

func (intCodec) Decode(buf []byte) (value int, rest []byte, err error) {
	x, n := binary.Varint(buf)
	if n <= 0 {
		return 0, buf, fmt.Errorf("%w: int varint", ErrDecode)
	}
	if x > math.MaxInt || x < math.MinInt {
		return 0, buf, fmt.Errorf("%w: int out of range", ErrDecode)
	}
	return int(x), buf[n:], nil
}

type int32Codec struct{}

// Int32 returns the canonical Codec[int32]. The wire form is a signed
// varint.
func Int32() Codec[int32] { return int32Codec{} }

func (int32Codec) Encode(buf []byte, v int32) ([]byte, error) {
	return binary.AppendVarint(buf, int64(v)), nil
}

func (int32Codec) Decode(buf []byte) (value int32, rest []byte, err error) {
	x, n := binary.Varint(buf)
	if n <= 0 {
		return 0, buf, fmt.Errorf("%w: int32 varint", ErrDecode)
	}
	if x > math.MaxInt32 || x < math.MinInt32 {
		return 0, buf, fmt.Errorf("%w: int32 out of range", ErrDecode)
	}
	return int32(x), buf[n:], nil
}

type int64Codec struct{}

// Int64 returns the canonical Codec[int64]. The wire form is a signed
// varint.
func Int64() Codec[int64] { return int64Codec{} }

func (int64Codec) Encode(buf []byte, v int64) ([]byte, error) {
	return binary.AppendVarint(buf, v), nil
}

func (int64Codec) Decode(buf []byte) (value int64, rest []byte, err error) {
	x, n := binary.Varint(buf)
	if n <= 0 {
		return 0, buf, fmt.Errorf("%w: int64 varint", ErrDecode)
	}
	return x, buf[n:], nil
}

type uint64Codec struct{}

// Uint64 returns the canonical Codec[uint64]. The wire form is an unsigned
// varint.
func Uint64() Codec[uint64] { return uint64Codec{} }

func (uint64Codec) Encode(buf []byte, v uint64) ([]byte, error) {
	return binary.AppendUvarint(buf, v), nil
}

func (uint64Codec) Decode(buf []byte) (value uint64, rest []byte, err error) {
	x, n := binary.Uvarint(buf)
	if n <= 0 {
		return 0, buf, fmt.Errorf("%w: uint64 uvarint", ErrDecode)
	}
	return x, buf[n:], nil
}

// ---- UUID codec ([16]byte fixed-width) ---------------------------------

type uuidCodec struct{}

// UUID returns the canonical Codec[[16]byte]. The wire form is the 16
// bytes of the value in array order, with no length prefix because the
// size is constant.
func UUID() Codec[[16]byte] { return uuidCodec{} }

func (uuidCodec) Encode(buf []byte, v [16]byte) ([]byte, error) {
	return append(buf, v[:]...), nil
}

func (uuidCodec) Decode(buf []byte) (value [16]byte, rest []byte, err error) {
	if len(buf) < 16 {
		return value, buf, fmt.Errorf("%w: uuid body (want 16, have %d)", ErrDecode, len(buf))
	}
	copy(value[:], buf[:16])
	return value, buf[16:], nil
}

// ---- BinaryMarshaler codec (arbitrary user types) ----------------------

// BinaryMarshaler returns a Codec[N] that delegates encoding and decoding
// to the [encoding.BinaryMarshaler] and [encoding.BinaryUnmarshaler]
// methods on *N. The wire form is a uint32 little-endian length prefix
// followed by the marshaler's opaque payload; Encode rejects a payload
// longer than math.MaxUint32 bytes.
//
// The type parameter P pins *N as the receiver for the marshaler methods,
// the standard Go pattern for "value type plus pointer-receiver methods".
// A typical instantiation:
//
//	keys := codec.BinaryMarshaler[MyKey, *MyKey]()
//
// where MyKey is a value type with MarshalBinary and UnmarshalBinary
// methods declared on *MyKey.
func BinaryMarshaler[N comparable, P interface {
	*N
	encoding.BinaryMarshaler
	encoding.BinaryUnmarshaler
}]() Codec[N] {
	return binaryMarshalerCodec[N, P]{}
}

type binaryMarshalerCodec[N comparable, P interface {
	*N
	encoding.BinaryMarshaler
	encoding.BinaryUnmarshaler
}] struct{}

func (binaryMarshalerCodec[N, P]) Encode(buf []byte, v N) ([]byte, error) {
	// MarshalBinary is invoked on a pointer to a local copy of v so
	// callers see no observable mutation of their value.
	tmp := v
	data, err := P(&tmp).MarshalBinary()
	if err != nil {
		return buf, fmt.Errorf("codec: BinaryMarshaler returned error: %w", err)
	}
	if uint64(len(data)) > math.MaxUint32 {
		return buf, fmt.Errorf("codec: BinaryMarshaler payload exceeds uint32 (%d bytes)", len(data))
	}
	buf = binary.LittleEndian.AppendUint32(buf, uint32(len(data)))
	return append(buf, data...), nil
}

func (binaryMarshalerCodec[N, P]) Decode(buf []byte) (value N, rest []byte, err error) {
	if len(buf) < 4 {
		return value, buf, fmt.Errorf("%w: BinaryMarshaler length prefix", ErrDecode)
	}
	n := binary.LittleEndian.Uint32(buf)
	rest = buf[4:]
	if uint64(len(rest)) < uint64(n) {
		return value, buf, fmt.Errorf("%w: BinaryMarshaler body (want %d, have %d)", ErrDecode, n, len(rest))
	}
	if uerr := P(&value).UnmarshalBinary(rest[:n]); uerr != nil {
		var zero N
		return zero, buf, fmt.Errorf("%w: BinaryUnmarshaler: %v", ErrDecode, uerr) //nolint:errorlint // wrap with sentinel + verb message
	}
	return value, rest[n:], nil
}

// ---- names --------------------------------------------------------------

func (stringCodec) CodecName() string        { return nameString }
func (intCodec) CodecName() string           { return nameVarint }
func (int32Codec) CodecName() string         { return nameVarint }
func (int64Codec) CodecName() string         { return nameVarint }
func (uint64Codec) CodecName() string        { return nameUvarint }
func (uuidCodec) CodecName() string          { return nameUUID }
func (int64WeightCodec) CodecName() string   { return nameVarint }
func (intWeightCodec) CodecName() string     { return nameVarint }
func (float64WeightCodec) CodecName() string { return nameFloat64 }
func (float32WeightCodec) CodecName() string { return nameFloat32 }
