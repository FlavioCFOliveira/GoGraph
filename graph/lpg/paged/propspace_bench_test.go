package paged_test

// propspace_bench_test.go — write and read cost of property values around
// the out-of-line threshold (task 3524: packed chains must not slow either).

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// benchValueSizes are an inline value, values packed whole into a run, and a
// value of one whole page plus a head.
var benchValueSizes = []int{512, 1740, 4200, 20000}

func openBenchGraph(b *testing.B) *paged.Graph[string, int64] {
	b.Helper()
	g, err := paged.OpenInMemory[string, int64](b.Context(), paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{PageCacheBytes: 256 << 20, Streams: 4})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			b.Errorf("Close: %v", err)
		}
	})
	return g
}

// BenchmarkPropValueWrite commits one node with one property value of the
// given size per transaction.
func BenchmarkPropValueWrite(b *testing.B) {
	for _, size := range benchValueSizes {
		b.Run(fmt.Sprintf("size=%d", size), func(b *testing.B) {
			g := openBenchGraph(b)
			ctx := b.Context()
			props := []paged.Property{{Key: "v", Value: lpg.StringValue(spaceString(1, size))}}
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
					_, err := tx.CreateNode(ctx, nil, props)
					return err
				}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkPropValueRead reads the property value of one of 2 048 nodes per
// operation through one read view.
func BenchmarkPropValueRead(b *testing.B) {
	for _, size := range benchValueSizes {
		b.Run(fmt.Sprintf("size=%d", size), func(b *testing.B) {
			g := openBenchGraph(b)
			ctx := b.Context()
			const n = 2048
			ids := make([]uint64, 0, n)
			for lo := 0; lo < n; lo += 256 {
				ts, err := g.UpdateTS(ctx, func(tx *paged.Tx[string, int64]) error {
					for i := lo; i < lo+256; i++ {
						id, err := tx.CreateNode(ctx, nil, []paged.Property{{Key: "v", Value: lpg.StringValue(spaceString(i, size))}})
						if err != nil {
							return err
						}
						ids = append(ids, id)
					}
					return nil
				})
				if err != nil {
					b.Fatal(err)
				}
				if err := g.AwaitVisible(ctx, ts); err != nil {
					b.Fatal(err)
				}
			}
			s := g.BeginRead()
			defer g.EndRead(s)
			v, ok := g.PagedView(s).(*paged.ReadView[string, int64])
			if !ok {
				b.Fatal("no paged read view")
			}
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			i := 0
			for b.Loop() {
				val, found, err := v.NodePropertyOf(ctx, graph.NodeID(ids[i%n]), "v")
				if err != nil || !found || val.Kind() == 0 {
					b.Fatalf("read %d: %v found %v", ids[i%n], err, found)
				}
				i += 7
			}
		})
	}
}
