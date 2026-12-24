package paged_test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// BenchmarkDenseHubOldSnapshot_4033 adds relationships to a dense hub in a transaction whose
// snapshot is versions node versions old. With busy, the record of the hub also changes before
// each of them. An operation is one relationship; a transaction adds 500.
func BenchmarkDenseHubOldSnapshot_4033(b *testing.B) {
	for _, versions := range []int{0, 1, 10, 100, 1000} {
		for _, busy := range []bool{false, true} {
			b.Run(fmt.Sprintf("versions=%d/busy=%t", versions, busy), func(b *testing.B) {
				ctx := b.Context()
				o, err := store.OpenPagedCtx(ctx, filepath.Join(b.TempDir(), "s"),
					store.Options[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight(), WeightCopy: record.WeightCopyOn},
					&paged.Options{NoSync: true, PageCacheBytes: 64 << 20, Streams: 8, WeightCopy: record.WeightCopyOn})
				if err != nil {
					b.Fatal(err)
				}
				defer o.Close()
				w := &hub4033{ctx: ctx, g: o.Paged(), next: 1000}
				must := func(err error) {
					if err != nil {
						b.Fatal(err)
					}
				}
				var leaf uint64
				must(w.g.Update(ctx, func(tx tx4033) (err error) {
					if w.hub, _, err = tx.CreateKeyedNode(ctx, hubKey4033, nil, nil); err != nil {
						return err
					}
					if leaf, _, err = tx.CreateKeyedNode(ctx, leafKey4033, nil, nil); err != nil {
						return err
					}
					if err := w.add(tx, "T", 300); err != nil {
						return err
					}
					for range 300 { // the leaf is dense too, and does not change
						if _, err = tx.CreateRel(ctx, w.hub, leaf, "T", 1, nil); err != nil {
							return err
						}
					}
					return nil
				}))
				v := 0
				touch := func() {
					v++
					must(w.g.Update(ctx, func(tx tx4033) error { return w.touch(tx, v) }))
				}
				b.ReportAllocs()
				b.ResetTimer()
				for done := 0; done < b.N; {
					b.StopTimer()
					tx, err := w.g.Begin(ctx)
					must(err)
					for range versions {
						touch()
					}
					b.StartTimer()
					for range min(500, b.N-done) {
						if busy {
							b.StopTimer()
							touch()
							b.StartTimer()
						}
						_, err := tx.CreateRel(ctx, w.hub, leaf, "T", 1, nil)
						must(err)
						done++
					}
					b.StopTimer()
					must(tx.Rollback(ctx))
					b.StartTimer()
				}
			})
		}
	}
}
