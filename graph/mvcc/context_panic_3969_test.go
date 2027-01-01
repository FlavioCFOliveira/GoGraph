package mvcc

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// doneCtx is a context whose Done calls fn.
type doneCtx struct {
	context.Context //nolint:containedctx // it is a context
	fn              func()
}

func (c doneCtx) Done() <-chan struct{} { c.fn(); return nil }
func (doneCtx) Err() error              { return nil }

// TestWaitTable_ContextPanic: a waiter whose context panics leaves the queue
// (rmp #3969). When the holder ended meanwhile and its hand-off chose that waiter,
// the next one is woken in its place. Before, the hand-off went to a waiter that
// nobody ran: the writers behind it waited for their whole budget, and every new
// writer deferred to a token that nobody retired.
func TestWaitTable_ContextPanic(t *testing.T) {
	testfw.Begin(t)
	for _, chosen := range []bool{false, true} {
		name := "before the hand-off"
		if chosen {
			name = "after the hand-off"
		}
		t.Run(name, func(t *testing.T) {
			cs := newStatus(t, 2)
			var wt WaitTable
			holder := begin(t, cs, BoundedTxBit)
			wt.Enter(holder, WaitQueue{})
			second := make(chan waitResult, 1)
			ctx := doneCtx{t.Context(), func() {
				// The panicking waiter is first in the queue; another joins it.
				go func() {
					q, retry, woken, err := wt.Wait(context.Background(), cs, holder, time.Now().Add(30*time.Second))
					second <- waitResult{q: q, retry: retry, woken: woken, err: err}
				}()
				awaitQueued(t, &wt, holder, 2)
				if chosen {
					wt.Leave(holder)
				}
				panic("context panic")
			}}
			func() {
				defer func() {
					if r := recover(); r != any("context panic") {
						t.Errorf("recovered %v, want the panic of the context", r)
					}
				}()
				_, _, _, _ = wt.Wait(ctx, cs, holder, time.Now().Add(30*time.Second))
			}()
			if !chosen {
				wt.Leave(holder)
			}
			select {
			case r := <-second:
				if !r.woken || !r.retry || r.err != nil {
					t.Errorf("the next waiter: %+v, want it woken", r)
				}
				wt.HandoffDone()
				wt.HandOff(r.q)
			case <-time.After(10 * time.Second):
				t.Error("the next waiter was not woken")
			}
			if n := wt.Handoffs(); n != 0 {
				t.Errorf("%d hand-off tokens owed, want none", n)
			}
		})
	}
}
