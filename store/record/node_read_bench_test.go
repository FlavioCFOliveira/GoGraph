package record_test

import (
	"context"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// BenchmarkNodeRead measures the uncontended read of a resident node whose
// body is in its slot or in a dynamic run: the whole newest version
// ([record.NodeStore.Read]) and its labels ([record.Visibility.NodeLabels]).
func BenchmarkNodeRead(b *testing.B) {
	ctx := context.Background()
	g, err := paged.OpenInMemory(ctx, paged.Config[int, float64]{Codec: txn.NewIntCodec(), WeightCodec: fixedFloat{}},
		&paged.Options{PageCacheBytes: 8 << 20})
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := g.Close(ctx); err != nil {
			b.Error(err)
		}
	}()
	for _, bc := range []struct {
		name string
		n    int // bytes of the node's property
	}{{"slot", 8}, {"run", 200}} {
		var id uint64
		if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			var err error
			id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: value.StringValue(strings.Repeat("a", bc.n))}})
			return err
		}); err != nil {
			b.Fatal(err)
		}
		c := g.Components()
		b.Run(bc.name+"/node", func(b *testing.B) {
			buf := new(record.NodeBuffer)
			b.ReportAllocs()
			for b.Loop() {
				if _, err := c.Nodes.Read(ctx, id, buf); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(bc.name+"/labels", func(b *testing.B) {
			s := g.BeginRead()
			defer g.EndRead(s)
			snap := g.PagedView(s).(*paged.ReadView[int, float64]).Snapshot()
			buf := new(record.VisBuffer)
			b.ReportAllocs()
			for b.Loop() {
				if _, ok, err := c.Vis.NodeLabels(ctx, id, snap, buf); err != nil || !ok {
					b.Fatal(ok, err)
				}
			}
		})
	}
}
