package paged_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
)

// Close bounded by its ctx and implicit single writes retried on a fresh
// snapshot (sprint 382 decision 557; tasks 3499 NOTE 5112 and 3477 NOTE
// 5115). The engine is the in-memory paged store, whose temporary directory
// follows TMPDIR (the RAM drive in targeted runs).

// w52Open opens an in-memory int-keyed store with int64 weights.
func w52Open(t *testing.T, opts *paged.Options) *paged.Graph[int, int64] {
	t.Helper()
	g, err := paged.OpenInMemory(context.Background(), paged.Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}, opts)
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	return g
}

// TestCloseHonoursCtx proves that Close with a transaction or a reader left
// open returns, once its ctx ends, an error wrapping ErrTransactionsRemain and
// the ctx error instead of waiting; that the store is released (the open
// transaction fails on its next use, a repeated Close returns the same
// error) and no goroutine is left behind.
func TestCloseHonoursCtx(t *testing.T) {
	cases := []struct {
		name string
		open func(t *testing.T, g *paged.Graph[int, int64]) (cleanup func())
	}{
		{"unended explicit transaction", func(t *testing.T, g *paged.Graph[int, int64]) func() {
			ctx := context.Background()
			tx, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// A new key: a write that changes nothing leaves the transaction nothing to commit (rmp #4223).
			if _, created, err := tx.CreateKeyedNode(ctx, 3, nil, nil); err != nil || !created {
				t.Fatalf("created %t, %v", created, err)
			}
			return func() {
				if err := tx.Commit(ctx); err == nil {
					t.Error("Commit after Close succeeded")
				}
				_ = tx.Rollback(ctx) // the transaction has ended; only releases it
			}
		}},
		{"unended reader", func(t *testing.T, g *paged.Graph[int, int64]) func() {
			s := g.BeginRead()
			return func() { g.EndRead(s) }
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer goleak.VerifyNone(t)
			g := w52Open(t, nil)
			if err := g.AddEdge(1, 2, 3); err != nil {
				t.Fatal(err)
			}
			cleanup := tc.open(t, g)
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- g.Close(ctx) }()
			var err error
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("Close did not return after its ctx ended")
			}
			if !errors.Is(err, paged.ErrTransactionsRemain) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Close = %v, want ErrTransactionsRemain and DeadlineExceeded", err)
			}
			cleanup()
			if again := g.Close(context.Background()); !errors.Is(again, paged.ErrTransactionsRemain) {
				t.Fatalf("second Close = %v, want the first Close's error", again)
			}
			if _, err := g.Begin(context.Background()); !errors.Is(err, paged.ErrClosed) {
				t.Fatalf("Begin after Close = %v, want ErrClosed", err)
			}
		})
	}
}

// TestImplicitWritesRetryCommittedConflicts proves that concurrent implicit
// single writes on one hub node — each creating relationships to and from
// it, and removing some — never surface a serialization conflict a fresh
// snapshot cures: every call either succeeds or, when the hub stays
// saturated for the whole wait budget, fails with
// mvcc.ErrWaitBudgetExceeded having written nothing (task 3550). The hub's
// relationships are exactly the model built from the outcomes.
func TestImplicitWritesRetryCommittedConflicts(t *testing.T) {
	defer goleak.VerifyNone(t)
	const (
		writers = 8
		edges   = 24
		hub     = 0
	)
	g := w52Open(t, &paged.Options{SyncLatency: synclatency.ForTest(t)})
	defer func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	if err := g.AddNode(hub); err != nil {
		t.Fatal(err)
	}
	before := g.WriteCounts()
	// outcome records, per leaf, which of its three writes committed.
	type outcome struct{ out, in, removed bool }
	outcomes := make([]outcome, writers*edges)
	var wg sync.WaitGroup
	errs := make(chan error, writers*edges*3)
	var saturated atomic.Int64
	// ok reports whether a write committed; a budget refusal is counted, any
	// other error is reported.
	ok := func(err error) bool {
		switch {
		case err == nil:
			return true
		case errors.Is(err, mvcc.ErrWaitBudgetExceeded):
			saturated.Add(1)
		default:
			errs <- err
		}
		return false
	}
	for w := range writers {
		wg.Go(func() {
			for i := range edges {
				leaf := 1 + w*edges + i
				o := &outcomes[leaf-1]
				o.out = ok(g.AddEdge(hub, leaf, int64(leaf)))
				o.in = ok(g.AddEdge(leaf, hub, int64(leaf)))
				if i%3 == 0 {
					o.removed = ok(g.RemoveEdge(hub, leaf))
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("implicit write failed with neither success nor mvcc.ErrWaitBudgetExceeded: %v (serialization conflict: %v)", err, errors.Is(err, mvcc.ErrSerializationConflict))
	}
	ctx := context.Background()
	want := uint64(0)
	for leaf := 1; leaf <= writers*edges; leaf++ {
		o := outcomes[leaf-1]
		wantOut := o.out && !o.removed
		out, err := g.HasEdge(ctx, hub, leaf)
		if err != nil {
			t.Fatal(err)
		}
		in, err := g.HasEdge(ctx, leaf, hub)
		if err != nil {
			t.Fatal(err)
		}
		if out != wantOut || in != o.in {
			t.Fatalf("leaf %d: out %v in %v, want out %v in %v (outcomes %+v)", leaf, out, in, wantOut, o.in, o)
		}
		if wantOut {
			want++
		}
		if o.in {
			want++
		}
	}
	if size, err := g.Size(ctx); err != nil || size != want {
		t.Fatalf("Size = %d, %v, want %d", size, err, want)
	}
	after := g.WriteCounts()
	if after.Conflicts == before.Conflicts {
		t.Log("no attempt was refused: the run did not exercise the retry")
	}
	t.Logf("write counters before %+v after %+v; %d writes refused for the whole wait budget", before, after, saturated.Load())
}
