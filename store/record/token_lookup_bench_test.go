package record_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// BenchmarkTokenLookup measures a cached name and a cached id among n (rmp #4066).
func BenchmarkTokenLookup(b *testing.B) {
	ctx := context.Background()
	for _, n := range []int{100, 10_000} {
		g, err := paged.OpenInMemory(ctx, paged.Config[int, float64]{Codec: txn.NewIntCodec(), WeightCodec: fixedFloat{}},
			&paged.Options{PageCacheBytes: 8 << 20})
		if err != nil {
			b.Fatal(err)
		}
		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf("propertyKey%d", i)
			if _, err := g.Tokens().Create(ctx, record.TokenPropKey, names[i]); err != nil {
				b.Fatal(err)
			}
		}
		b.Run(fmt.Sprintf("name/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				if _, ok, err := g.Tokens().Lookup(ctx, record.TokenPropKey, names[i%n]); err != nil || !ok {
					b.Fatal(ok, err)
				}
				i += 7
			}
		})
		b.Run(fmt.Sprintf("id/%d", n), func(b *testing.B) {
			b.ReportAllocs()
			i := 0
			for b.Loop() {
				if _, ok, err := g.Tokens().Token(ctx, record.TokenPropKey, uint32(i%n)+record.FirstTokenID); err != nil || !ok {
					b.Fatal(ok, err)
				}
				i += 7
			}
		})
		if err := g.Close(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
