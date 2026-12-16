package index_test

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// seekBenchNodes is the population of the seek benchmarks: enough leaves that
// a seek descends a multi-level tree.
const seekBenchNodes = 20000

// openSeekBench builds seekBenchNodes :P nodes with distinct indexed p = i
// and returns the index and a snapshot reader over the newest state.
func openSeekBench(b *testing.B) (*index.PropIndex, func(func(*paged.ReadView[int, float64]))) {
	b.Helper()
	ctx := context.Background()
	cfg := paged.Config[int, float64]{Codec: txn.NewIntCodec(), Weightless: true}
	g, err := paged.OpenInMemory(ctx, cfg, &paged.Options{PageCacheBytes: 64 << 20})
	if err != nil {
		b.Fatalf("OpenInMemory: %v", err)
	}
	b.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			b.Errorf("Close: %v", err)
		}
	})
	_, p := createIndex(ctx, b, g, "bp", "P", "p", record.SchemaNodes, kindBTree)
	const batch = 2000
	for lo := 0; lo < seekBenchNodes; lo += batch {
		update(ctx, b, g, func(tx *paged.Tx[int, float64]) error {
			for i := lo; i < lo+batch; i++ {
				if _, err := tx.CreateNode(ctx, []string{"P"}, []paged.Property{{Key: "p", Value: iv(int64(i))}}); err != nil {
					return err
				}
			}
			return nil
		})
	}
	return p, func(fn func(*paged.ReadView[int, float64])) {
		v, err := g.View(ctx)
		if err != nil {
			b.Fatalf("View: %v", err)
		}
		defer v.Close()
		fn(v.(*paged.ReadView[int, float64]))
	}
}

// BenchmarkPropIndexSeekEqual measures one equality seek of a distinct key:
// the point lookup the index nested-loop join issues per outer row (D594).
func BenchmarkPropIndexSeekEqual(b *testing.B) {
	p, read := openSeekBench(b)
	ctx := context.Background()
	read(func(v *paged.ReadView[int, float64]) {
		s := v.Snapshot()
		i := 0
		b.ReportAllocs()
		for b.Loop() {
			c, err := p.SeekEqual(ctx, iv(int64((i*7919)%seekBenchNodes)), s)
			if err != nil {
				b.Fatal(err)
			}
			n := 0
			for c.Next() {
				n++
			}
			if err := c.Err(); err != nil || n != 1 {
				b.Fatalf("seek: %d rows, %v", n, err)
			}
			c.Close()
			i++
		}
	})
}

// BenchmarkPropIndexSeekRange100 measures a range seek returning 100 entries,
// the scan path a lazy first leaf must not slow down.
func BenchmarkPropIndexSeekRange100(b *testing.B) {
	p, read := openSeekBench(b)
	ctx := context.Background()
	read(func(v *paged.ReadView[int, float64]) {
		s := v.Snapshot()
		i := 0
		b.ReportAllocs()
		for b.Loop() {
			lo := int64((i * 7919) % (seekBenchNodes - 100))
			c, err := p.SeekRange(ctx, &index.Bound{Value: iv(lo)}, &index.Bound{Value: iv(lo + 100), Exclusive: true}, s)
			if err != nil {
				b.Fatal(err)
			}
			n := 0
			for c.Next() {
				n++
			}
			if err := c.Err(); err != nil || n != 100 {
				b.Fatalf("range: %d rows, %v", n, err)
			}
			c.Close()
			i++
		}
	})
}
