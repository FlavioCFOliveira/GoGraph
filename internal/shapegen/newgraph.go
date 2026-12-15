package shapegen

import (
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// ErrNoCodec is returned by the default graph constructor for a key or weight
// type it has no codec for; such a shape is built with [BuildWith] and a
// caller-supplied constructor.
var ErrNoCodec = errors.New("shapegen: no codec for the graph's key or weight type")

// newGraph returns an empty graph over the paged engine's in-memory mode
// ([lpg.New]) for the key and weight types the catalogue builds: keys string,
// int, int64 or uint64; weights int64, int, float64, float32, or struct{}
// (weightless). cfg.Weightless is honoured for a weight type with a codec.
// The caller owns the graph and must close it.
func newGraph[N comparable, W any](cfg adjlist.Config) (*lpg.Graph[N, W], error) {
	keys, ok := keyCodec[N]()
	if !ok {
		return nil, fmt.Errorf("%w: key type %T", ErrNoCodec, *new(N))
	}
	weights, ok := weightCodec[W]()
	if !ok {
		return nil, fmt.Errorf("%w: weight type %T", ErrNoCodec, *new(W))
	}
	if cfg.Weightless {
		weights = nil
	}
	return lpg.New[N, W](lpg.Config{Weightless: weights == nil}, keys, weights)
}

// keyCodec returns the codec of key type N, and false when there is none.
func keyCodec[N comparable]() (codec.Codec[N], bool) {
	var c any
	switch any(*new(N)).(type) {
	case string:
		c = codec.String()
	case int:
		c = codec.Int()
	case int64:
		c = codec.Int64()
	case uint64:
		c = codec.Uint64()
	default:
		return nil, false
	}
	k, ok := c.(codec.Codec[N])
	return k, ok
}

// weightCodec returns the codec of weight type W — nil for struct{}, which
// is weightless — and false when there is none.
func weightCodec[W any]() (codec.WeightCodec[W], bool) {
	var c any
	switch any(*new(W)).(type) {
	case struct{}:
		return nil, true
	case int64:
		c = codec.Int64Weight()
	case int:
		c = codec.IntWeight()
	case float64:
		c = codec.Float64Weight()
	case float32:
		c = codec.Float32Weight()
	default:
		return nil, false
	}
	w, ok := c.(codec.WeightCodec[W])
	return w, ok
}

// closeOnError closes g when *err is non-nil, joining the close error.
func closeOnError[N comparable, W any](g *lpg.Graph[N, W], err *error) {
	if *err != nil && g != nil {
		*err = errors.Join(*err, g.Close())
	}
}
