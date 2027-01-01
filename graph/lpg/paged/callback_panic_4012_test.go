package paged_test

// callback_panic_4012_test.go — rmp #4012: a panic in the host's callback of
// Graph.Update rolls the transaction back and goes on to the host unchanged. On
// the old code the transaction stayed open: its undo stream, its admission slot,
// its snapshot and its claims were held for ever, so a later writer of the same
// node was refused and Close waited until its context ended.

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestUpdateCallbackPanicRollsBack(t *testing.T) {
	type tx = paged.Tx[int, float64]
	type graph = paged.Graph[int, float64]
	boom := errors.New("host callback")
	for _, c := range []struct {
		name string
		// run makes fn the callback of one implicit write of g.
		run func(ctx context.Context, g *graph, id uint64, end func()) error
	}{
		{"Update", func(ctx context.Context, g *graph, id uint64, end func()) error {
			return g.Update(ctx, func(x *tx) error {
				if err := x.SetNodeProperty(ctx, id, "p", value.Int64Value(1)); err != nil {
					return err
				}
				end()
				return nil
			})
		}},
		{"WriteImplicit", func(ctx context.Context, g *graph, id uint64, end func()) error {
			return g.WriteImplicit(ctx, func(w paged.BackendWriter[int, float64]) error {
				if _, err := w.MergeNode(ctx, 7); err != nil {
					return err
				}
				end()
				return nil
			})
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := context.Background()
			const streams = 2
			g, err := paged.OpenInMemory[int, float64](ctx, paged.Config[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()}, &paged.Options{Streams: streams})
			if err != nil {
				t.Fatal(err)
			}
			var id uint64
			if err := g.Update(ctx, func(x *tx) (err error) { id, _, err = x.MergeNode(ctx, 1); return err }); err != nil {
				t.Fatal(err)
			}
			// One round more than there are streams and slots: each lost one of both.
			for range streams + 1 {
				wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				func() {
					defer func() {
						if r := recover(); r != any(boom) {
							t.Errorf("the host recovered %v, want its own panic value", r)
						}
					}()
					err := c.run(wctx, g, id, func() { panic(boom) })
					t.Errorf("the write returned %v, want a panic", err)
				}()
				cancel()
			}
			// A callback that ends its goroutine (runtime.Goexit, as a failed test
			// does) leaves nothing open either.
			done := make(chan struct{})
			go func() {
				defer close(done)
				wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				_ = c.run(wctx, g, id, runtime.Goexit)
			}()
			<-done
			comp := g.Components()
			if n, s := comp.Horizon.Active(), comp.Status.Stats().StreamsHeld; n != 0 || s != 0 {
				t.Errorf("after the panics: %d snapshots and %d undo streams held, want none", n, s)
			}
			wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := c.run(wctx, g, id, func() {}); err != nil {
				t.Errorf("a new writer of the same item: %v", err)
			}
			if err := g.Close(wctx); err != nil {
				t.Errorf("Close: %v", err)
			}
		})
	}
}
