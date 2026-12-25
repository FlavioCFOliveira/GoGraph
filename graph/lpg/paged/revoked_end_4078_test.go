package paged_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// hookCtx4078 calls hook at the n-th question for its error.
type hookCtx4078 struct {
	context.Context //nolint:containedctx // a test wrapper that acts in the middle of a read
	n               int
	hook            func()
}

func (c *hookCtx4078) Err() error {
	if c.n--; c.n == 0 {
		c.hook()
	}
	return c.Context.Err()
}

// TestRevokedReaderNeverEndsShort_4078: a reader is revoked, and what it reads is deleted and
// purged, at every point of a read where the read looks at its context, and at the first, a middle
// and the last value that an iterator hands out. The read is then exact, or it reports
// ErrSnapshotTooOld: it never ends short without an error.
func TestRevokedReaderNeverEndsShort_4078(t *testing.T) {
	testfw.Begin(t)
	const others = 70 // iterators look at the context after 64 values or more
	type view = *paged.ReadView[int, float64]
	reads := map[string]func(ctx context.Context, g *paged.Graph[int, float64], v view, hub graph.NodeID, at func(i int)) (int, error){
		"Nodes": func(ctx context.Context, _ *paged.Graph[int, float64], v view, _ graph.NodeID, at func(int)) (n int, err error) {
			for range v.Nodes(ctx) {
				n++
				at(n)
			}
			return n - 1, v.Err()
		},
		"Neighbours": func(ctx context.Context, _ *paged.Graph[int, float64], v view, _ graph.NodeID, at func(int)) (n int, err error) {
			for range v.Neighbours(ctx, 0) {
				n++
				at(n)
			}
			return n, v.Err()
		},
		"Order": func(ctx context.Context, _ *paged.Graph[int, float64], v view, _ graph.NodeID, _ func(int)) (int, error) {
			n, err := v.Order(ctx)
			return int(n) - 1, err
		},
		"Size": func(ctx context.Context, _ *paged.Graph[int, float64], v view, _ graph.NodeID, _ func(int)) (int, error) {
			n, err := v.Size(ctx)
			return int(n), err
		},
		"HasEdge": func(ctx context.Context, _ *paged.Graph[int, float64], v view, _ graph.NodeID, _ func(int)) (int, error) {
			if ok, err := v.HasEdge(ctx, 0, 1); !ok {
				return 0, err
			}
			return others, nil
		},
		"RelsFrom": func(ctx context.Context, _ *paged.Graph[int, float64], v view, hub graph.NodeID, _ func(int)) (int, error) {
			r, err := v.RelsFrom(ctx, hub)
			return len(r), err
		},
		"NodePropertyOf": func(ctx context.Context, _ *paged.Graph[int, float64], v view, hub graph.NodeID, _ func(int)) (int, error) {
			if _, ok, err := v.NodePropertyOf(ctx, hub, "p"); !ok {
				return 0, err
			}
			return others, nil
		},
		"CursorSource": func(ctx context.Context, g *paged.Graph[int, float64], v view, hub graph.NodeID, at func(int)) (n int, err error) {
			s, err := search.NewCursorSource(search.CursorConfig[float64]{Kernel: g.Kernel(), Snapshot: v.Snapshot(),
				Revoked: func() bool { return g.Components().Horizon.SnapshotRevoked(v.Snapshot()) }})
			if err != nil {
				return 0, err
			}
			defer s.Close()
			for range s.Out(ctx, hub) {
				n++
				at(n)
			}
			return n, s.Err()
		},
	}
	for name, read := range reads {
		t.Run(name, func(t *testing.T) {
			revoked := 0
			// run revokes at the n-th question for the context's error (n > 0) or at the i-th value.
			run := func(n, i int) (hit bool) {
				g, err := paged.OpenInMemory[int, float64](t.Context(), paged.Config[int, float64]{Codec: codec.Int(), WeightCodec: codec.Float64Weight()}, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer close3959(t, g)
				update := func(f func(ctx context.Context, tx *paged.Tx[int, float64]) error) {
					if err := g.Update(t.Context(), func(tx *paged.Tx[int, float64]) error { return f(t.Context(), tx) }); err != nil {
						t.Fatal(err)
					}
				}
				var hub, writer uint64
				var ids []uint64
				update(func(ctx context.Context, tx *paged.Tx[int, float64]) (err error) {
					if hub, _, err = tx.MergeNode(ctx, 0); err != nil {
						return err
					}
					for k := 1; k <= others; k++ {
						id, _, err := tx.MergeNode(ctx, k)
						if err != nil {
							return err
						}
						ids = append(ids, id)
						if _, err := tx.CreateRel(ctx, hub, id, "R", 1, nil); err != nil {
							return err
						}
					}
					return tx.SetNodeProperty(ctx, hub, "p", value.Int64Value(1))
				})
				s := g.BeginRead()
				defer g.EndRead(s)
				g.MarkRevocable(s)
				v, ok := g.PagedView(s).(view)
				if !ok {
					t.Fatal("no paged view")
				}
				revoke := func() {
					hit = true
					update(func(ctx context.Context, tx *paged.Tx[int, float64]) (err error) {
						for _, id := range append(ids, hub) {
							if err := tx.DetachDeleteNode(ctx, id); err != nil {
								return err
							}
						}
						writer, _, err = tx.MergeNode(ctx, -1)
						return err
					})
					g.Components().Retention.SetBytes(1)
					for w := 0; g.CheckSnapshot(s) == nil; w++ {
						if w == 200_000 {
							t.Fatal("the reader is not revoked")
						}
						update(func(ctx context.Context, tx *paged.Tx[int, float64]) error {
							return tx.SetNodeProperty(ctx, writer, "p", value.Int64Value(int64(w)))
						})
					}
				}
				ctx := &hookCtx4078{Context: t.Context(), n: n, hook: revoke}
				got, err := read(ctx, g, v, graph.NodeID(hub), func(k int) {
					if k == i {
						revoke()
					}
				})
				switch {
				case errors.Is(err, mvcc.ErrSnapshotTooOld) && hit:
					revoked++
				case err != nil:
					t.Fatalf("revoked at question %d, value %d: %v", n, i, err)
				case got != others:
					t.Errorf("SHORT without an error: revoked at question %d, value %d: %d of %d", n, i, got, others)
				}
				return hit
			}
			if run(0, 0) {
				t.Fatal("an undisturbed read was revoked")
			}
			for n := 1; run(n, 0); n++ { // up to the last question of the read
				if n > 40 {
					n += n / 4
				}
			}
			for _, i := range []int{1, others / 2, others} {
				run(0, i)
			}
			if revoked == 0 {
				t.Error("no read was revoked, so nothing is proved")
			}
			t.Log(fmt.Sprint(name, ": ", revoked, " revoked reads"))
		})
	}
}
