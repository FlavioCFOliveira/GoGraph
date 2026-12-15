package txn

import (
	"encoding"
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
)

// WeightCodec encodes and decodes edge-weight values of type W onto the
// transactional op log, used by the v2 [OpAddEdgeWeighted] frame layout to
// persist a typed weight between the codec-encoded endpoints and the
// trailing label. It is an alias of [codec.WeightCodec], which owns the
// contract and the built-in encodings; see that type for the concurrency
// contract.
type WeightCodec[W any] = codec.WeightCodec[W]

// ErrNoWeightCodec is returned by [Tx.AddEdge] when the caller passes
// a non-zero weight to a store that was constructed without a typed
// [WeightCodec] (i.e. via [NewStore] or [NewStoreWithCodec]). Zero-
// weight calls remain accepted on those constructors and buffer an
// [OpAddEdge] (unweighted) record.
var ErrNoWeightCodec = errors.New("txn: store has no WeightCodec; cannot persist non-zero edge weight")

// NewInt64WeightCodec returns [codec.Int64Weight].
func NewInt64WeightCodec() WeightCodec[int64] { return codec.Int64Weight() }

// NewFloat64WeightCodec returns [codec.Float64Weight].
func NewFloat64WeightCodec() WeightCodec[float64] { return codec.Float64Weight() }

// NewBinaryMarshalerWeightCodec returns [codec.BinaryMarshalerWeight].
func NewBinaryMarshalerWeightCodec[W any, P interface {
	*W
	encoding.BinaryMarshaler
	encoding.BinaryUnmarshaler
}]() WeightCodec[W] {
	return codec.BinaryMarshalerWeight[W, P]()
}
