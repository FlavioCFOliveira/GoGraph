package paged_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Close bounded by its ctx and implicit single writes retried on a fresh
// snapshot (sprint 382 decision 557; tasks 3499 NOTE 5112 and 3477 NOTE
// 5115). The engine is the in-memory paged store, whose temporary directory
// follows TMPDIR (the RAM drive in targeted runs).

// w52Open opens an in-memory int-keyed store with int64 weights.
func w52Open(t *testing.T, opts *paged.Options) *paged.Graph[int, int64] {
	t.Helper()
	g, err := paged.OpenInMemory(context.Background(), paged.Config[int, int64]{Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec()}, opts)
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
			if _, _, err := tx.CreateKeyedNode(ctx, 1, nil, nil); err != nil {
				t.Fatal(err)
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
// it, and removing some — never surface a serialization conflict with a
// version committed after their snapshot: every call succeeds and the hub's
// relationships are exactly the model's.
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
	var wg sync.WaitGroup
	errs := make(chan error, writers*edges*3)
	for w := range writers {
		wg.Go(func() {
			for i := range edges {
				leaf := 1 + w*edges + i
				if err := g.AddEdge(hub, leaf, int64(leaf)); err != nil {
					errs <- err
				}
				if err := g.AddEdge(leaf, hub, int64(leaf)); err != nil {
					errs <- err
				}
				if i%3 == 0 {
					if err := g.RemoveEdge(hub, leaf); err != nil {
						errs <- err
					}
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("implicit write refused: %v (serialization conflict: %v)", err, errors.Is(err, mvcc.ErrSerializationConflict))
	}
	ctx := context.Background()
	for w := range writers {
		for i := range edges {
			leaf := 1 + w*edges + i
			out, err := g.HasEdge(ctx, hub, leaf)
			if err != nil {
				t.Fatal(err)
			}
			in, err := g.HasEdge(ctx, leaf, hub)
			if err != nil {
				t.Fatal(err)
			}
			if out != (i%3 != 0) || !in {
				t.Fatalf("leaf %d: out %v in %v, want out %v in true", leaf, out, in, i%3 != 0)
			}
		}
	}
	if size, err := g.Size(ctx); err != nil || size != uint64(writers*edges*2-writers*((edges+2)/3)) {
		t.Fatalf("Size = %d, %v", size, err)
	}
	after := g.WriteCounts()
	if after.Conflicts == before.Conflicts {
		t.Log("no attempt was refused: the run did not exercise the retry")
	}
	t.Logf("write counters before %+v after %+v", before, after)
}
