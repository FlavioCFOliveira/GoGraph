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
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// hookCtx4078 calls hook at the n-th question for its error.
type hookCtx4078 struct {
	context.Context //nolint:containedctx // a test wrapper that acts in the middle of a read
	n               int
	hook            func()
}

func (c *hookCtx4078) Err() error {
	c.n--
	if c.n == 0 {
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
					// Not CheckSnapshot: it records the revocation on the view, which hides a missing check.
					for w := 0; g.Components().Retention.Stats().Revoked == 0; w++ {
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

// hookCodec4078 calls *hook, when it is set, before a key is encoded.
type hookCodec4078 struct {
	txn.Codec[int]
	hook *func()
}

func (c hookCodec4078) Encode(dst []byte, n int) ([]byte, error) {
	if h := *c.hook; h != nil {
		*c.hook = nil
		h()
	}
	return c.Codec.Encode(dst, n)
}

// TestRevokedIteratorHandsOutNothingWrong_4078: the reader is revoked between the first check of
// Neighbours and the lookup of its key, or after the first value of an iterator whose caller stops
// at the second. The key is then not found, or the values between are gone: the iterator reports
// ErrSnapshotTooOld and hands out nothing more.
func TestRevokedIteratorHandsOutNothingWrong_4078(t *testing.T) {
	testfw.Begin(t)
	const nodes = 11 // node 0 has a relationship to each of the others
	for _, c := range []struct {
		name   string
		lookup bool // revoke when the key is looked up, not after the first value
		gone   int  // the first node deleted; up to the last one but one
		read   func(v *paged.ReadView[int, float64], got func(key int) bool)
	}{
		{"Neighbours, at the lookup of the key", true, 0, func(v *paged.ReadView[int, float64], got func(int) bool) {
			for k := range v.Neighbours(t.Context(), 0) {
				if !got(k) {
					break
				}
			}
		}},
		{"Neighbours, after the first value", false, 2, func(v *paged.ReadView[int, float64], got func(int) bool) {
			for k := range v.Neighbours(t.Context(), 0) {
				if !got(k) {
					break
				}
			}
		}},
		{"Nodes, after the first value", false, 1, func(v *paged.ReadView[int, float64], got func(int) bool) {
			for _, k := range v.Nodes(t.Context()) {
				if !got(k) {
					break
				}
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var hook func()
			g, err := paged.OpenInMemory[int, float64](t.Context(), paged.Config[int, float64]{Codec: hookCodec4078{codec.Int(), &hook}, WeightCodec: codec.Float64Weight()}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer close3959(t, g)
			update := func(f func(ctx context.Context, tx *paged.Tx[int, float64]) error) {
				if err := g.Update(t.Context(), func(tx *paged.Tx[int, float64]) error { return f(t.Context(), tx) }); err != nil {
					t.Fatal(err)
				}
			}
			var ids [nodes]uint64
			update(func(ctx context.Context, tx *paged.Tx[int, float64]) (err error) {
				for k := range ids {
					if ids[k], _, err = tx.MergeNode(ctx, k); err != nil {
						return err
					}
					if k > 0 {
						if _, err := tx.CreateRel(ctx, ids[0], ids[k], "R", 1, nil); err != nil {
							return err
						}
					}
				}
				return nil
			})
			s := g.BeginRead()
			defer g.EndRead(s)
			g.MarkRevocable(s)
			v, ok := g.PagedView(s).(*paged.ReadView[int, float64])
			if !ok {
				t.Fatal("no paged view")
			}
			revoke := func() {
				update(func(ctx context.Context, tx *paged.Tx[int, float64]) error {
					for _, id := range ids[c.gone : nodes-1] {
						if err := tx.DetachDeleteNode(ctx, id); err != nil {
							return err
						}
					}
					return nil
				})
				ret := g.Components().Retention
				ret.SetBytes(1)
				// The deleted entities are purged once the purge has passed their transaction.
				deleted := g.Components().Clock.ReadTS()
				for w := 0; ret.Stats().Revoked == 0 || g.Components().Purger.Stats().PurgedThrough < deleted; w++ {
					if w == 200_000 {
						t.Fatal("the reader is not revoked, or purge does not go on")
					}
					update(func(ctx context.Context, tx *paged.Tx[int, float64]) error {
						return tx.SetNodeProperty(ctx, ids[nodes-1], "p", value.Int64Value(int64(w)))
					})
				}
			}
			values, first := 0, 1
			if c.lookup {
				hook, first = revoke, 0
			}
			c.read(v, func(key int) bool {
				values++
				if values == 1 && !c.lookup {
					revoke()
					return true
				}
				t.Errorf("WRONG VALUE: %d is handed out after the revocation", key)
				return false
			})
			if values != first || !errors.Is(v.Err(), mvcc.ErrSnapshotTooOld) {
				t.Errorf("%d values, want %d, and the error is %v", values, first, v.Err())
			}
		})
	}
}
