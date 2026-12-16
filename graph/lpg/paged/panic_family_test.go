package paged_test

// panic_family_test.go — the remaining members of the D653 panic family
// (FINDING 5847, comment 5869) and the explicit transaction-size limit of
// D654. A panic raised by the store's metrics backend inside a store path must
// surface to the caller and never wedge the store; a library-owned goroutine
// contains it and fail-stops the store instead of crashing the process.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// writeRecovering runs fn and returns the value of the panic it raised, or
// nil.
func writeRecovering(fn func() error) (r any) {
	defer func() { r = recover() }()
	_ = fn() // a panic is the expected outcome; an error is asserted through r == nil
	return nil
}

// openPanicFamily opens an in-memory store with opts and registers a bounded
// close as cleanup; the returned function marks the close as done by the test.
func openPanicFamily(t *testing.T, opts *paged.Options) (*paged.Graph[int, int64], func()) {
	t.Helper()
	pg, err := paged.OpenInMemory(context.Background(), intConfig(), opts)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = closeBounded(pg) // best effort after a failed gate; the failure is already reported
		}
	})
	return pg, func() { closed = true }
}

// TestUndoBeginPanicReleasesTheStream: a panic raised while the first write
// of a transaction begins its undo side (the undo.pages.allocated counter,
// emitted when the stream's first undo page is linked) reaches the caller
// and gives the stream, the commit-status entry and the writer back. The
// store has one stream, so a stream left held blocks every later writer.
// Not parallel: it installs the process-wide metrics backend.
func TestUndoBeginPanicReleasesTheStream(t *testing.T) {
	ctx := context.Background()
	p := &panicOnce{}
	installPanicBackend(t, panicBackend{p: p, frame: ").ensureWriter(", names: []string{"undo.pages.allocated"}})
	pg, markClosed := openPanicFamily(t, &paged.Options{Streams: 1})

	tx, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.armed.Store(true)
	recovered := writeRecovering(func() error {
		_, _, err := tx.CreateKeyedNode(ctx, 1, nil, nil)
		return err
	})
	p.armed.Store(false)
	if !p.fired.Load() {
		t.Fatal("the injected panic never fired: the first write linked no undo page")
	}
	if recovered != commitPanicValue {
		t.Fatalf("the write raised %v, want the injected panic re-raised to the caller", recovered)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("Rollback after the panicked write: %v", err)
	}
	if w := pg.WriteCounts().Writers; w != 0 {
		t.Fatalf("WriteCounts().Writers = %d, want 0", w)
	}
	// The only stream is free again: a later write commits.
	commitKeyed(t, pg, 2)
	markClosed()
	if err := closeBounded(pg); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestRollbackWorkerPanicIsContained: a panic raised on a background rollback
// goroutine (the undo.rollback.steps counter, on a rollback handed to the pool
// by a cancelled Rollback) is contained — the process does not crash — and
// fail-stops the store with the panic in its error; Close completes. Not
// parallel: it installs the process-wide metrics backend.
func TestRollbackWorkerPanicIsContained(t *testing.T) {
	ctx := context.Background()
	p := &panicOnce{}
	installPanicBackend(t, panicBackend{p: p, frame: ").drive(", names: []string{"undo.rollback.steps"}})
	pg, markClosed := openPanicFamily(t, &paged.Options{})
	commitKeyed(t, pg, 1)
	id, _ := nodeIDOf(t, pg, 1)

	tx, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.SetNodeProperty(ctx, id, "v", value.Int64Value(1)); err != nil {
		t.Fatal(err)
	}
	p.armed.Store(true)
	cctx, cancel := context.WithCancel(ctx)
	cancel() // the rollback stops before its first step: the pool finishes it
	if err := tx.Rollback(cctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Rollback with a cancelled context: %v, want context.Canceled", err)
	}
	u := pg.Components().Undo
	deadline := time.Now().Add(commitPanicBound)
	for u.Err() == nil && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	p.armed.Store(false)
	if !p.fired.Load() {
		t.Fatal("the injected panic never fired on the rollback pool")
	}
	uerr := u.Err()
	if !errors.Is(uerr, undo.ErrFailed) || !strings.Contains(fmt.Sprint(uerr), commitPanicValue) {
		t.Fatalf("undo store error %v, want undo.ErrFailed carrying the panic", uerr)
	}
	if w := pg.WriteCounts().Writers; w != 0 {
		t.Fatalf("WriteCounts().Writers = %d, want 0", w)
	}
	if werr := updateBounded(pg, func(tx *paged.Tx[int, int64]) error {
		return tx.SetNodeProperty(ctx, id, "v", value.Int64Value(2))
	}); !errors.Is(werr, pagefile.ErrStoreUnavailable) {
		t.Fatalf("write after the contained panic: %v, want an error wrapping pagefile.ErrStoreUnavailable", werr)
	}
	markClosed()
	if err := closeBounded(pg); errors.Is(err, errCloseWedged) {
		t.Fatal(err)
	}
}

// TestUpdatePanicAfterDurableRetiresTheHandoff: an Update woken with a
// hand-off token whose commit panics after its COMMIT record is durable
// retires the token; a token left owed makes every later Update yield to a
// hand-off that never comes.
func TestUpdatePanicAfterDurableRetiresTheHandoff(t *testing.T) {
	ctx := context.Background()
	var armed atomic.Bool
	var calls atomic.Int32
	hook := func(uint64, uint64) {
		// The first armed commit is the holder's, the second the woken
		// waiter's.
		if armed.Load() && calls.Add(1) == 2 {
			panic(commitPanicValue)
		}
	}
	pg, markClosed := openPanicFamily(t, &paged.Options{CommitHooks: &commithold.Hooks{AfterDurable: hook}})
	commitKeyed(t, pg, 1)
	id, _ := nodeIDOf(t, pg, 1)

	holding, release := make(chan struct{}), make(chan struct{})
	holder := make(chan error, 1)
	go func() {
		holder <- pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			if err := tx.SetNodeProperty(ctx, id, "v", value.Int64Value(1)); err != nil {
				return err
			}
			close(holding)
			<-release
			return nil
		})
	}()
	<-holding
	waiter := make(chan any, 1)
	go func() {
		waiter <- writeRecovering(func() error {
			_, err := pg.UpdateTS(ctx, func(tx *paged.Tx[int, int64]) error {
				return tx.SetNodeProperty(ctx, id, "v", value.Int64Value(2))
			})
			return err
		})
	}()
	// Let the waiter meet the holder's write and park behind it.
	waits := pg.Components().Waits
	deadline := time.Now().Add(commitPanicBound)
	for pg.WriteCounts().Conflicts == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	armed.Store(true)
	close(release)
	if err := <-holder; err != nil {
		t.Fatalf("holder: %v", err)
	}
	var recovered any
	select {
	case recovered = <-waiter:
	case <-time.After(commitPanicBound):
		t.Fatal("the woken waiter did not end")
	}
	armed.Store(false)
	if recovered != commitPanicValue {
		t.Fatalf("UpdateTS raised %v, want the injected panic re-raised to the caller", recovered)
	}
	if n := waits.Handoffs(); n != 0 {
		t.Fatalf("WaitTable.Handoffs() = %d after the woken waiter's panicked commit, want 0", n)
	}
	markClosed()
	if err := closeBounded(pg); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestCommitTooLargeIsRefusedCleanly is the gate of D654: a transaction whose
// COMMIT record does not fit half of the WAL buffer is refused with
// paged.ErrTxTooLarge (wrapping wal.ErrCreditsTooLarge), rolled back with
// nothing visible, and the store stays usable.
func TestCommitTooLargeIsRefusedCleanly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pg, markClosed := openPanicFamily(t, &paged.Options{WALBufferBytes: wal.MinBufferBytes})
	commitKeyed(t, pg, 1)

	tx, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tx.CreateKeyedNode(ctx, 2, []string{"L"}, nil); err != nil {
		t.Fatal(err)
	}
	// One 32-byte count delta per dense degree: past half of the 4 MiB
	// buffer, less the record credit (graph.go, ErrTxTooLarge).
	for i := range uint64(wal.MinBufferBytes/2/32 + 1) {
		tx.AddDegree(1<<40+i, 1, record.DirOut, 1)
	}
	cerr := tx.Commit(ctx)
	if !errors.Is(cerr, paged.ErrTxTooLarge) || !errors.Is(cerr, wal.ErrCreditsTooLarge) {
		t.Fatalf("Commit = %v, want paged.ErrTxTooLarge wrapping wal.ErrCreditsTooLarge", cerr)
	}
	if errors.Is(cerr, pagefile.ErrStoreUnavailable) {
		t.Fatalf("Commit = %v: the refusal fail-stopped the store", cerr)
	}
	if w := pg.WriteCounts().Writers; w != 0 {
		t.Fatalf("WriteCounts().Writers = %d after the refused commit, want 0", w)
	}
	if keyVisible(t, pg, 2) {
		t.Fatal("the refused transaction's node is visible")
	}
	if n := nodesLabelled(t, pg, "L"); n != 1 {
		t.Fatalf("count of :L = %d, want 1 (the refused delta not applied)", n)
	}
	commitKeyed(t, pg, 3)
	markClosed()
	if err := closeBounded(pg); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
