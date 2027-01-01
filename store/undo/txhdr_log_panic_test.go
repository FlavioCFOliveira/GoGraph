package undo_test

// txhdr_log_panic_test.go — a panic while a TXHDR state change is latched and
// not yet logged must not wedge the store (sprint 382 D653, FINDING 5847 open
// item 1). The COMMIT record is logged under the TXHDR page's exclusive latch
// and the active-transaction shard lock (3390 C6); the WAL append it runs
// calls the store's metrics backend. A panic there used to leave both held,
// so Close's checkpoint waited on the latch for ever.

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

const txHdrPanicValue = "injected TXHDR logging panic (D653)"

// TestTxHdrLogPanicReleasesLatches injects a panic into the logging of a
// COMMIT record, after the TXHDR change is applied under its latch and before
// the record is appended. The panic must reach the caller, the undo store and
// the graph must fail-stop with their sentinels, and Close must complete
// within a bound.
func TestTxHdrLogPanicReleasesLatches(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g, err := paged.OpenInMemory(ctx, ffConfig(), &paged.Options{PageCacheBytes: 4 << 20, Streams: 4})
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = closeWithin(g, ffWait) // best effort after a failed gate; the failure is already reported
		}
	})
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		_, _, err := tx.MergeNode(ctx, "a")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var armed, fired atomic.Bool
	undo.SetTxHdrLogFault(g.Components().Undo, func(typ wal.RecordType) {
		if typ == wal.RecCommit && armed.Load() && fired.CompareAndSwap(false, true) {
			panic(txHdrPanicValue)
		}
	})

	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tx.MergeNode(ctx, "b"); err != nil {
		t.Fatal(err)
	}
	armed.Store(true)
	recovered := func() (r any) {
		defer func() { r = recover() }()
		_ = tx.Commit(ctx) // a panic is the expected outcome; an error is asserted through r == nil
		return nil
	}()
	armed.Store(false)

	if !fired.Load() {
		t.Fatal("the TXHDR logging fault never fired: the commit did not log its COMMIT record")
	}
	if recovered != txHdrPanicValue {
		t.Fatalf("Commit raised %v, want the injected panic re-raised to the caller", recovered)
	}
	undoErr := g.Components().Undo.Err()
	uerr := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		_, _, err := tx.MergeNode(ctx, "c")
		return err
	})
	if !errors.Is(uerr, pagefile.ErrStoreUnavailable) {
		t.Fatalf("write after the panicked commit: %v, want an error wrapping pagefile.ErrStoreUnavailable", uerr)
	}
	// Close's checkpoint latches every dirty page, the TXHDR page among
	// them: a latch left held parks it until its context ends.
	closed = true
	if err := closeWithin(g, txHdrCloseBound); errors.Is(err, errWedged) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Close after the panicked commit: %v", err)
	}
	if !errors.Is(undoErr, undo.ErrFailed) {
		t.Fatalf("undo store error %v, want it wrapping undo.ErrFailed", undoErr)
	}
}

// txHdrCloseBound bounds Close after the panic.
const txHdrCloseBound = 10 * time.Second

// errWedged is closeWithin's report of a Close that did not end.
var errWedged = errors.New("close did not end within the bound: the store is wedged")

// closeWithin closes g, giving up after d: a wedged Close does not honour its
// context, so it runs on its own goroutine.
func closeWithin(g *ffGraph, d time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- g.Close(ctx) }()
	select {
	case err := <-done:
		return err
	case <-time.After(d + time.Second):
		return errWedged
	}
}
