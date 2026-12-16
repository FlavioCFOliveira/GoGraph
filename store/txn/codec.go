package txn

import (
	"encoding"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
)

// Codec encodes and decodes node-identifier values of type N onto the
// transactional op log. It is an alias of [codec.Codec], which owns the
// contract and the built-in encodings; see that type for the concurrency
// contract.
type Codec[N comparable] = codec.Codec[N]

// ErrCodecDecode is the sentinel returned by built-in codecs whenever the
// input buffer is too short, malformed, or violates a length invariant. It
// is the same error value as [codec.ErrDecode].
var ErrCodecDecode = codec.ErrDecode

// NewStringCodec returns [codec.String].
func NewStringCodec() Codec[string] { return codec.String() }

// NewIntCodec returns [codec.Int].
func NewIntCodec() Codec[int] { return codec.Int() }

// NewInt32Codec returns [codec.Int32].
func NewInt32Codec() Codec[int32] { return codec.Int32() }

// NewInt64Codec returns [codec.Int64].
func NewInt64Codec() Codec[int64] { return codec.Int64() }

// NewUint64Codec returns [codec.Uint64].
func NewUint64Codec() Codec[uint64] { return codec.Uint64() }

// NewUUIDCodec returns [codec.UUID].
func NewUUIDCodec() Codec[[16]byte] { return codec.UUID() }

// NewBinaryMarshalerCodec returns [codec.BinaryMarshaler].
func NewBinaryMarshalerCodec[N comparable, P interface {
	*N
	encoding.BinaryMarshaler
	encoding.BinaryUnmarshaler
}]() Codec[N] {
	return codec.BinaryMarshaler[N, P]()
}
