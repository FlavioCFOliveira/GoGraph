package paged

import (
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// WeightCodec returns the codec the graph encodes and decodes edge weights
// with — the [Config.WeightCodec] it was built with, which matches the
// store's weight encoding — or nil for a weightless store. It is safe for
// concurrent use; the codec's own contract is the caller's to honour.
func (g *Graph[N, W]) WeightCodec() codec.WeightCodec[W] { return g.wcodec }

// WeightEncoding returns the store's weight encoding, fixed when the store
// was created: none, codec bytes, or a fixed width (with or without the
// adjacency copy). Readers that decode weights outside the graph's own read
// paths use it with [Graph.WeightCodec]. It is safe for concurrent use.
func (g *Graph[N, W]) WeightEncoding() pagefile.WeightEncoding { return g.weight }
