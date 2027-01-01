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

// BenchmarkDenseHubInFlight_4037 adds relationships to a dense hub under versions versions of
// its record that another transaction in flight has written. An operation is one relationship;
// a transaction adds batch.
func BenchmarkDenseHubInFlight_4037(b *testing.B) {
	for _, versions := range []int{0, 100, 1000} {
		for _, batch := range []int{1, 100} {
			b.Run(fmt.Sprintf("versions=%d/batch=%d", versions, batch), func(b *testing.B) {
				w, leaf, stop := benchHub4033(b)
				defer stop()
				x, err := w.g.Begin(w.ctx)
				if err != nil {
					b.Fatal(err)
				}
				for v := range versions {
					x.NextStatement() // the writes of one statement share a version
					if err := w.touch(x, v); err != nil {
						b.Fatal(err)
					}
				}
				b.ReportAllocs()
				b.ResetTimer()
				for done := 0; done < b.N; {
					tx, err := w.g.Begin(w.ctx)
					if err != nil {
						b.Fatal(err)
					}
					for range min(batch, b.N-done) {
						if _, err := tx.CreateRel(w.ctx, w.hub, leaf, "T", 1, nil); err != nil {
							b.Fatal(err)
						}
						done++
					}
					if err := tx.Rollback(w.ctx); err != nil {
						b.Fatal(err)
					}
				}
				b.StopTimer()
				if err := x.Rollback(w.ctx); err != nil {
					b.Fatal(err)
				}
			})
		}
	}
}

// BenchmarkDenseHubOldSnapshot_4033 adds relationships to a dense hub in a transaction whose
// snapshot is versions node versions old. With busy, the record of the hub also changes before
// each of them. An operation is one relationship; a transaction adds 500.
func BenchmarkDenseHubOldSnapshot_4033(b *testing.B) {
	for _, versions := range []int{0, 1, 10, 100, 1000} {
		for _, busy := range []bool{false, true} {
			b.Run(fmt.Sprintf("versions=%d/busy=%t", versions, busy), func(b *testing.B) {
				w, leaf, stop := benchHub4033(b)
				defer stop()
				ctx := w.ctx
				must := func(err error) {
					if err != nil {
						b.Fatal(err)
					}
				}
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

// benchHub4033 opens a store with a dense hub and a dense leaf that no benchmark changes.
func benchHub4033(b *testing.B) (w *hub4033, leaf uint64, stop func()) {
	b.Helper()
	ctx := b.Context()
	o, err := store.OpenPagedCtx(ctx, filepath.Join(b.TempDir(), "s"),
		store.Options[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight(), WeightCopy: record.WeightCopyOn},
		&paged.Options{NoSync: true, PageCacheBytes: 64 << 20, Streams: 8, WeightCopy: record.WeightCopyOn})
	if err != nil {
		b.Fatal(err)
	}
	w = &hub4033{ctx: ctx, g: o.Paged(), next: 1000}
	if err := w.g.Update(ctx, func(tx tx4033) (err error) {
		if w.hub, _, err = tx.CreateKeyedNode(ctx, hubKey4033, nil, nil); err != nil {
			return err
		}
		if leaf, _, err = tx.CreateKeyedNode(ctx, leafKey4033, nil, nil); err != nil {
			return err
		}
		if err := w.add(tx, "T", 300); err != nil {
			return err
		}
		for range 300 {
			if _, err := tx.CreateRel(ctx, w.hub, leaf, "T", 1, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatal(err)
	}
	return w, leaf, func() {
		if err := o.Close(); err != nil {
			b.Error(err)
		}
	}
}
