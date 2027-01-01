package datasets

import (
	"context"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// ArcType is the relationship type of every relationship BuildStore writes
// for a topology store.
const ArcType = "ARC"

// BuildStore builds the dataset named name as a paged store in dir through
// store/bulk.Build; dir must be absent or empty (on error nothing remains).
// The store has string keys (txn.NewStringCodec) and float64 weights
// (txn.NewFloat64WeightCodec), so it opens with fixture.StoreOptions. An
// SNB-like row is written from its fixture records (fixture.Publish: labels
// and properties kept); every other row is its topology: one unlabelled node
// per dense id, keyed by the decimal dataset vertex id (ArcSet.ID), node i
// getting store id i+1, and one ArcType relationship per arc with its weight.
// Put dir under TMPDIR (the RAM drive).
func BuildStore(ctx context.Context, env *testfw.Env, name, dir string) error {
	d, err := lookup(name)
	if err != nil {
		return err
	}
	if d.Source == SourceSNB {
		nodes, edges, err := fixture.Records(snbSpec(&d))
		if err != nil {
			return err
		}
		return fixture.Publish(ctx, dir, nodes, edges)
	}
	a, err := Arcs(ctx, env, name)
	if err != nil {
		return err
	}
	keys, weights := txn.NewStringCodec(), txn.NewFloat64WeightCodec()
	enc, err := record.DetectWeightEncoding[float64](weights, record.WeightCopyDefault)
	if err != nil {
		return err
	}
	in := &bulk.Input{
		Nodes: func(yield func(*bulk.Node, error) bool) {
			var (
				n  bulk.Node
				kb []byte
				sb []byte
			)
			for i := range a.N {
				sb = strconv.AppendInt(sb[:0], a.ID(nodeID(i)), 10)
				var err error
				if kb, err = keys.Encode(kb[:0], string(sb)); err != nil {
					yield(nil, err)
					return
				}
				n = bulk.Node{Key: kb}
				if !yield(&n, nil) {
					return
				}
			}
		},
		Rels: func(yield func(*bulk.Rel, error) bool) {
			var (
				r  bulk.Rel
				wb []byte
			)
			for k := range a.Src {
				var err error
				if wb, err = weights.Encode(wb[:0], a.W[k]); err != nil {
					yield(nil, err)
					return
				}
				r = bulk.Rel{Type: ArcType, Weight: wb, Src: uint64(a.Src[k]) + 1, Dst: uint64(a.Dst[k]) + 1}
				if !yield(&r, nil) {
					return
				}
			}
		},
	}
	_, err = bulk.Build(ctx, dir, in, bulk.BuildOptions{Weight: enc, Codecs: pagefile.CodecNames{Key: codec.Name(keys), Weight: codec.Name(weights)}})
	return err
}
