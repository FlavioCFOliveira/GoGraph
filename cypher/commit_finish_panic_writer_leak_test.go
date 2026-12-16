package cypher_test

// commit_finish_panic_writer_leak_test.go — regression gate for rmp #2707's
// second defect, ported to the paged engine (rmp #3532): a panic inside
// ExplicitTx.Commit's finalisation, BEFORE the commit record is logged, must not
// leave the storage write transaction open.
//
// Why a leaked transaction is store-wide rather than transaction-local on the
// paged engine:
//
//   - a paged write transaction is registered with the store's writer gauge
//     (paged.Graph.WriteCounts().Writers) from BeginTx until its Commit or
//     Rollback ends it;
//   - paged.Graph.Close first waits for every reader and write transaction to
//     end, so a transaction nobody ends holds shutdown for ever (or until the
//     close context expires, with the store's final checkpoint skipped);
//   - its undo stream and its write claims stay held, so later writers of the
//     same objects are refused and the purge horizon cannot advance.
//
// cypher's commitPaged converts a panic with a recover that rolls the storage
// transaction back when the panic struck before the commit was handed to the
// storage layer. This gate proves that boundary holds.
//
// The panic is injected at a real, public extension point — a metrics.Backend,
// which the embedder supplies — on a genuine production branch of the paged
// commit: the per-transaction op cap (pagedCheckTxnOps) refusing an over-cap
// transaction, which is the first step of commitPaged, before MarkCommitting and
// before any commit record exists. The old engine's injection point (the
// NOT NULL rejection counter) has no counterpart on the paged commit path.

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// txnTooLargeCounter is the counter pagedCheckTxnOps increments when
// ExplicitTx.Commit refuses a transaction over the store's op cap. Panicking
// there lands the panic in commitPaged before the storage commit began: the
// storage transaction is open and holds its writer registration, and nothing of
// it has been logged as committed.
const txnTooLargeCounter = "store.txn.appendOnly.txnTooLarge"

// panicTestMaxTxnOps is the op cap of the store [openPanicStore] opens: above
// the two ops of [assertWriteCompletes]'s write and below the doomed
// transactions' writes.
const panicTestMaxTxnOps = 4

// panicOnceBackend is a metrics.Backend that raises exactly one panic, the first
// time it observes the named counter, and behaves as a no-op otherwise. A
// third-party backend that panics is an ordinary embedder fault; the module's own
// contract is that a panic must be contained, not that it cannot happen.
type panicOnceBackend struct {
	target string
	fired  atomic.Bool
}

func (b *panicOnceBackend) IncCounter(name string, _ uint64) {
	if name == b.target && b.fired.CompareAndSwap(false, true) {
		panic("injected metrics-backend panic for rmp #2707")
	}
}

func (b *panicOnceBackend) ObserveLatency(string, time.Duration) {}

func (b *panicOnceBackend) SetGauge(string, float64) {}

func (b *panicOnceBackend) didFire() bool { return b.fired.Load() }

// TestCommit_FinalisationPanic_DoesNotWedgeTheStore is the gate.
//
// Gate invariant: the panic is converted to cypher.ErrInternalPanic, the
// storage transaction is rolled back (the writer gauge returns to zero), a
// subsequent ordinary write completes, and the store closes. A leaked
// transaction fails (c) at once and would park (e) in paged.Graph.Close, which
// the watchdog reports as a failure rather than a hang.
//
// It installs the process-wide metrics backend, so it must NOT run in parallel.
func TestCommit_FinalisationPanic_DoesNotWedgeTheStore(t *testing.T) {
	quietLogs(t)
	o, eng, closeStore := openPanicStore(t, nil)
	ctx := context.Background()

	tx, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	// Ten nodes with a label each: 20 ops, over the cap, so the commit takes the
	// op-cap refusal branch. An explicit transaction's statements are not
	// capped; only its commit is.
	execPanicTx(t, tx, "UNWIND range(1, 10) AS i CREATE (:Wedge)")

	fired, commitErr := commitUnderPanickingBackend(tx, txnTooLargeCounter)

	// (a) The injection must have landed where the test claims. Without this the
	// gate could pass vacuously on a build where the branch moved.
	if !fired {
		t.Fatalf("the injected backend never saw %s: the commit did not take the "+
			"op-cap refusal branch, so this test proves nothing", txnTooLargeCounter)
	}
	// (b) The panic must have been CONTAINED and converted, not propagated.
	if !errors.Is(commitErr, cypher.ErrInternalPanic) {
		t.Fatalf("Commit error %v does not wrap cypher.ErrInternalPanic", commitErr)
	}
	// (c) THE GATE. The storage transaction was rolled back: no writer remains
	// registered, and none of its writes is visible.
	assertNoWriterRemains(t, o, "after a panic in ExplicitTx.Commit's finalisation")
	if got := countQ(t, ctx, eng, `MATCH (n:Wedge) RETURN count(n) AS c`); got != 0 {
		t.Fatalf("the panicked transaction's writes are visible: %d :Wedge nodes, want 0", got)
	}
	// (d) The store is still usable: a subsequent ordinary write goes through.
	assertWriteCompletes(t, eng)
	// (e) And it shuts down: Close waits for every transaction to end.
	assertCloseCompletes(t, closeStore)
}

// openPanicStore opens a fresh paged store with the op cap
// [panicTestMaxTxnOps] and the paged options popts (nil for none), and the
// engine over it. The returned function closes both, once; it is also
// registered as cleanup.
func openPanicStore(t *testing.T, popts *paged.Options) (*store.Opened[string, float64], *cypher.Engine, func()) {
	t.Helper()
	opts := portDOptions()
	opts.MaxTxnOps = panicTestMaxTxnOps
	o, err := store.OpenPagedCtx(context.Background(), filepath.Join(t.TempDir(), "store"), opts, popts)
	if err != nil {
		t.Fatalf("store.OpenPagedCtx: %v", err)
	}
	eng := cypher.NewEngineWithOpened(o)
	return o, eng, portDCloser(t, o, eng)
}

// execPanicTx runs q in tx and drains it, failing t on any error.
func execPanicTx(t *testing.T, tx *cypher.ExplicitTx, q string) {
	t.Helper()
	res, err := tx.Exec(q, nil)
	if err != nil {
		t.Fatalf("Exec %q: %v", q, err)
	}
	for res.Next() { // intentional full drain
	}
	if err := res.Err(); err != nil {
		t.Fatalf("drain %q: %v", q, err)
	}
	if err := res.Close(); err != nil {
		t.Fatalf("close %q: %v", q, err)
	}
}

// commitUnderPanickingBackend installs a backend that panics on counter for
// the duration of tx.Commit and restores the default immediately afterwards, so
// no other test — and no later step of this one — can observe the injected
// fault. It reports whether the injection actually fired.
func commitUnderPanickingBackend(tx *cypher.ExplicitTx, counter string) (fired bool, err error) {
	backend := &panicOnceBackend{target: counter}
	cmetrics.SetBackend(backend)
	defer cmetrics.SetBackend(nil)
	err = tx.Commit()
	return backend.didFire(), err
}

// assertNoWriterRemains fails t when the paged store o still counts an open
// write transaction: the test opened no other, so one left is the panicked
// transaction, never ended.
func assertNoWriterRemains(t *testing.T, o *store.Opened[string, float64], when string) {
	t.Helper()
	if w := o.Paged().WriteCounts().Writers; w != 0 {
		t.Fatalf("%d write transaction(s) still registered %s: the storage transaction was never ended", w, when)
	}
}

// assertCloseCompletes runs closeStore under a watchdog. paged.Graph.Close
// waits for every transaction to end, so it returns only when none was leaked.
func assertCloseCompletes(t *testing.T, closeStore func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		closeStore()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("closing the store did not complete within 10s: a write transaction was left open")
	}
}

// assertWriteCompletes runs one ordinary autocommit write under a watchdog.
func assertWriteCompletes(t *testing.T, eng *cypher.Engine) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		res, err := eng.RunInTx(context.Background(), "CREATE (:AfterWedge) RETURN 1", nil)
		if err != nil {
			done <- err
			return
		}
		for res.Next() {
			_ = res.Record()
		}
		if rerr := res.Err(); rerr != nil {
			done <- rerr
			return
		}
		done <- res.Close()
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("subsequent write failed: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("subsequent write did not complete within 10s: the store is still wedged")
	}
}

// assertQuiesceCompletes runs a no-op RunUnderCommitLock under a watchdog. It is
// the direct observation of txn.Store.inflight reaching zero: the quiesce closes
// the admission gate and then blocks in drainInflight until the count is zero, so
// it returns if and only if every admitted writer has been deregistered.
func assertQuiesceCompletes(t *testing.T, store *txn.Store[string, float64], when string) {
	t.Helper()
	done := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		done <- store.RunUnderCommitLock(func() error { return nil })
	}()

	select {
	case err := <-done:
		wg.Wait()
		if err != nil {
			t.Fatalf("RunUnderCommitLock %s: %v", when, err)
		}
	case <-time.After(10 * time.Second):
		// Deliberately NOT waiting on wg here: the goroutine is parked in an
		// uncancellable sync.Cond wait and will never finish. Failing is the
		// point; goleak additionally reports the parked goroutine.
		t.Fatalf("RunUnderCommitLock did not complete within 10s %s: the store's writer registration leaked, "+
			"so drainInflight waits for ever and the checkpointer and DB.Close are wedged permanently "+
			"(rmp #2707, ACID Durability/liveness)", when)
	}
}
