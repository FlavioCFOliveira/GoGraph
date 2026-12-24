package lifecycle_test

// Close and the open/close cycle (sprint 384 task 3663): store.DB.CloseCtx is
// idempotent and safe under concurrent callers, honours its context as its
// documentation states, and 100 open/close cycles leave no goroutine or file
// handle behind (the per-test goleak check of testfw.Begin and the storetest
// handle check at every close).
//
// Layer: short.

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

const (
	// closers is the number of goroutines that close one store at once.
	closers = 8
	// openCloseCycles is the number of open/close cycles.
	openCloseCycles = 100
)

// writeNode commits one keyed node.
func writeNode(ctx context.Context, g *paged.Graph[string, int64], key string) error {
	return g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		_, _, err := tx.CreateKeyedNode(ctx, key, []string{"L"}, nil)
		return err
	})
}

// requireOrder fails t unless the open store of s holds n nodes.
func requireOrder(ctx context.Context, t *testing.T, s *storetest.Store[string, int64], n uint64) {
	t.Helper()
	got, err := s.Graph().Order(ctx)
	if err != nil || got != n {
		t.Fatalf("Order = %d (%v), want %d", got, err, n)
	}
}

// TestCloseConcurrent: closers goroutines close one store at once and all
// return nil; a later call returns nil again; a write after Close is refused;
// the store reopens with its content.
func TestCloseConcurrent(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s := storetest.Open[string, int64](t, env)
	g := s.Graph()
	if err := writeNode(ctx, g, "n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	o := s.Opened()
	start := make(chan struct{})
	errs := make([]error, closers)
	done := make(chan struct{})
	for i := range closers {
		go func() {
			defer func() { done <- struct{}{} }()
			<-start
			errs[i] = o.CloseCtx(ctx)
		}()
	}
	close(start)
	for range closers {
		<-done
	}
	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent CloseCtx %d: %v", i, err)
		}
	}
	if err := o.Close(); err != nil {
		t.Errorf("Close after the concurrent closes: %v, want nil (idempotent)", err)
	}
	if err := writeNode(ctx, g, "late"); !errors.Is(err, paged.ErrClosed) {
		t.Errorf("write after Close = %v, want paged.ErrClosed", err)
	}
	if err := s.Close(ctx); err != nil { // CloseCtx a third time, then the handle check
		t.Fatalf("storetest Close: %v", err)
	}
	if err := s.Reopen(ctx); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	requireOrder(ctx, t, s, 1)
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestCloseContext: CloseCtx with a cancelled context on an idle store, and
// with a context that expires while a reader holds the store, stops every
// goroutine (the per-test leak check) and closes every file; a second call
// returns the first call's error; an expired wait reports the context's
// error; the reopened store holds every acknowledged commit.
func TestCloseContext(t *testing.T) {
	testfw.Begin(t)
	for _, holdReader := range []bool{false, true} {
		t.Run(fmt.Sprintf("reader=%t", holdReader), func(t *testing.T) {
			env := testfw.Begin(t)
			ctx := ctxFor(t)
			s := storetest.Open[string, int64](t, env)
			g := s.Graph()
			if err := writeNode(ctx, g, "n"); err != nil {
				t.Fatalf("write: %v", err)
			}
			o := s.Opened()
			var err error
			if holdReader {
				snap := g.BeginRead()
				cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
				err = o.CloseCtx(cctx)
				cancel()
				g.EndRead(snap)
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("CloseCtx while a reader holds the store = %v, want context.DeadlineExceeded (DB.CloseCtx: the error reports the expired wait)", err)
				}
			} else {
				cctx, cancel := context.WithCancel(ctx)
				cancel()
				err = o.CloseCtx(cctx)
				if err != nil && !errors.Is(err, context.Canceled) {
					t.Fatalf("CloseCtx with a cancelled context on an idle store = %v, want nil or context.Canceled", err)
				}
			}
			if err2 := o.CloseCtx(ctx); !sameErr(err, err2) {
				t.Fatalf("second CloseCtx = %v, want the first call's %v", err2, err)
			}
			if err2 := s.Close(ctx); !sameErr(err, err2) {
				t.Fatalf("storetest Close = %v, want the first call's %v", err2, err)
			}
			for _, h := range s.Faults().OpenHandles() {
				t.Errorf("file handle leak after CloseCtx: %s; opened at:\n%s", h.Path, h.Stack)
			}
			if err := s.Reopen(ctx); err != nil {
				t.Fatalf("reopen: %v", err)
			}
			requireOrder(ctx, t, s, 1)
			if err := s.Close(ctx); err != nil {
				t.Fatalf("close: %v", err)
			}
		})
	}
}

// sameErr reports whether a and b are the same error (both nil, or equal
// values, or equal messages).
func sameErr(a, b error) bool {
	switch {
	case a == nil || b == nil:
		return a == nil && b == nil
	case errors.Is(b, a):
		return true
	}
	return a.Error() == b.Error()
}

// TestOpenCloseCycles opens and closes one store openCloseCycles times with
// one commit per cycle; every close checks its file handles, and the store
// finally holds one node per cycle.
func TestOpenCloseCycles(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s := storetest.Open[string, int64](t, env)
	for c := range openCloseCycles {
		if err := writeNode(ctx, s.Graph(), fmt.Sprintf("cycle-%d", c)); err != nil {
			t.Fatalf("cycle %d: write: %v", c, err)
		}
		if err := s.Close(ctx); err != nil {
			t.Fatalf("cycle %d: close: %v", c, err)
		}
		if err := s.Reopen(ctx); err != nil {
			t.Fatalf("cycle %d: reopen: %v", c, err)
		}
	}
	requireOrder(ctx, t, s, openCloseCycles)
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}
