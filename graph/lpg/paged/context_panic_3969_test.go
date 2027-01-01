package paged_test

// context_panic_3969_test.go — rmp #3969: a method of the caller's context that
// panics inside a write leaves no page latch, stripe or frame held. The caller
// recovers and rolls back, as a server that contains a panic of one request does;
// then another writer changes the same items. On the old code the latch of the
// data page or of the index leaf stayed held (90 of the points below): the
// rollback, the next writer and Close waited for it.
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

var errCtxPanic = errors.New("context panic")

// panickingCtx is an [expiringCtx] whose methods panic at the look that would
// have ended it.
type panickingCtx struct{ *expiringCtx }

func (c panickingCtx) boom() {
	if c.look() {
		panic(errCtxPanic)
	}
}
func (c panickingCtx) Done() <-chan struct{} { c.boom(); return c.done }
func (c panickingCtx) Err() error            { c.boom(); return nil }

// heldLatches returns the number of frames that are latched, once the background
// goroutines have had time to release theirs.
func heldLatches(g *paged.Graph[int, float64]) int {
	fr := g.Components().Frames
	n := 0
	for range 200 {
		n = 0
		for f := range fr.NumFrames() {
			if st := fr.State(f); st.Exclusive() || st.Shared() > 0 {
				n++
			}
		}
		if n == 0 {
			return 0
		}
		time.Sleep(time.Millisecond)
	}
	return n
}

func TestContextPanicLeavesNoLatch(t *testing.T) {
	const bound = 2 * time.Second // reached only on a leak
	unique := write3968{name: "unique property", do: func(ctx context.Context, s *store3968, x *paged.Tx[int, float64]) error {
		return x.SetNodeProperty(ctx, s.id[1], "u", value.Int64Value(1))
	}}
	for _, w := range append(writes3968(), unique) {
		t.Run(w.name, func(t *testing.T) {
			testfw.Begin(t)
			s := openStore3968(t, w.dense)
			defer func() {
				if !t.Failed() {
					s.check()
					return
				}
				// A latch is held for ever: only a bounded close returns.
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_ = s.o.CloseCtx(ctx) // the test already failed
				s.o = nil
			}()
			if _, err := s.g.CreateConstraint(t.Context(), paged.ConstraintSpec{Name: "uq", Token: "L", PropKey: "u", Entity: record.SchemaNodes, Kind: index.ConstraintUnique}); err != nil {
				t.Fatal(err)
			}
			before := s.state()
			for n := 0; ; n += 1 + n/40 { // every point of the first 40, then ever fewer
				tx := s.begin()
				var werr error
				panicked := func() (r any) {
					defer func() { r = recover() }()
					werr = w.do(panickingCtx{expireAfter(t.Context(), n)}, s, tx)
					return nil
				}()
				if panicked == nil && werr != nil {
					t.Fatalf("look %d: %v", n, werr)
				}
				if panicked != nil && panicked != any(errCtxPanic) {
					t.Fatalf("look %d: panic %v, want the one of the context", n, panicked)
				}
				ctx, cancel := context.WithTimeout(context.Background(), bound)
				if err := tx.Rollback(ctx); err != nil {
					t.Fatalf("look %d: rollback: %v", n, err)
				}
				if held := heldLatches(s.g); held != 0 {
					t.Fatalf("look %d: %d page latches still held", n, held)
				}
				if after := s.state(); after != before {
					t.Fatalf("look %d: the store changed\nbefore:\n%s\nafter:\n%s", n, before, after)
				}
				// Another writer of the same items, rolled back so that every look
				// starts from the same store.
				undo := errors.New("undo")
				err := s.g.Update(ctx, func(x *paged.Tx[int, float64]) error {
					for _, k := range []int{1, 2, 5, 7, 8} {
						if err := x.SetNodeProperty(ctx, s.id[k], "u", value.Int64Value(int64(k))); err != nil {
							return fmt.Errorf("node %d: %w", k, err)
						}
					}
					if _, err := x.CreateNode(ctx, []string{"L", "M"}, []paged.Property{{Key: "p", Value: value.Int64Value(1)}}); err != nil {
						return err
					}
					return undo
				})
				cancel()
				if !errors.Is(err, undo) {
					t.Fatalf("look %d: the next writer: %v", n, err)
				}
				if panicked == nil {
					if n == 0 {
						t.Error("the write never looked at its context")
					}
					break
				}
			}
		})
	}
}
