package cypher_test

// runintx_ctx_contention_test.go — task #1301 / rmp #2174 at the engine boundary,
// restated for the mechanism that can actually block a write.
//
// # Why these tests changed — rmp #2306, rmp #3566
//
// They first held the store's capacity-one semaphore, retired by rmp #2306, and
// then a store quiesce (txn.Store.RunUnderCommitLock). On the paged engine a
// Cypher write does not pass the txn.Store admission gate at all: it runs through
// paged.Graph.UpdateTS, and nothing in production quiesces a paged store through
// that gate, so the quiesce no longer blocks the write it was meant to block.
//
// The property worth gating survives and is gated below: whenever a write CAN
// block, it must honour the caller's deadline. The paged engine's write-admission
// gate (graph/lpg/paged/admission.go, decisions D613/D617/D618) is what blocks a
// write at this seam: at most the admission limit of write transactions live at
// once, an explicit one holding its slot from its first write until it ends. The
// store below has one undo stream, so the limit is one, and an open explicit
// transaction that has written holds the only slot.

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// newWALStoreEngineWithStore opens a paged store with a single undo stream —
// an admission limit of one write transaction — and returns the engine over it
// and the store's transactional handle.
func newWALStoreEngineWithStore(t *testing.T) (*cypher.Engine, *txn.Store[string, float64]) {
	t.Helper()
	opts := portDOptions()
	opts.SyncLatency = synclatency.ForTest(t)
	o, err := store.OpenPagedCtx(context.Background(), filepath.Join(t.TempDir(), "store"), opts,
		&paged.Options{Streams: 1})
	if err != nil {
		t.Fatalf("store.OpenPagedCtx: %v", err)
	}
	eng := cypher.NewEngineWithOpened(o)
	portDCloser(t, o, eng)
	return eng, o.Store()
}

// holdAdmission opens an explicit transaction that writes, so it holds the
// store's only admission slot, and returns once it does. The returned release
// rolls the transaction back, freeing the slot; it is idempotent and also
// registered as cleanup, so the store's Close never waits on it.
func holdAdmission(t *testing.T, eng *cypher.Engine) (release func()) {
	t.Helper()
	tx, err := eng.BeginTx(context.Background())
	if err != nil {
		t.Fatalf("BeginTx: %v", err)
	}
	released := false
	release = func() {
		if released {
			return
		}
		released = true
		if err := tx.Rollback(); err != nil {
			t.Errorf("holder rollback: %v", err)
		}
	}
	t.Cleanup(release)
	res, err := tx.Exec("CREATE (:Holder)", nil)
	if err != nil {
		t.Fatalf("holder write: %v", err)
	}
	if err := drainExec(t, res); err != nil {
		t.Fatalf("holder write drain: %v", err)
	}
	return release
}

// TestRunInTx_HonoursDeadlineUnderQuiesce is the task #1301 / rmp #2174
// acceptance criterion: with every admission slot held, Engine.RunInTx called
// with a 50 ms-deadline context must return a deadline error within roughly that
// deadline rather than blocking for the holder's full tenure, and must write
// nothing.
//
// The pre-fix defect it guards against is unchanged in kind: an acquire that
// ignores the caller's context blocks for the holder's tenure, measured at ten
// minutes against a 200 ms deadline before rmp #2174. Only the holder changed,
// from a writer to a quiesce and now to the paged admission gate.
func TestRunInTx_HonoursDeadlineUnderQuiesce(t *testing.T) {
	t.Parallel()
	eng, _ := newWALStoreEngineWithStore(t)

	release := holdAdmission(t, eng)

	const deadline = 50 * time.Millisecond
	const watchdog = 5 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()

	type result struct {
		res *cypher.Result
		err error
		dt  time.Duration
	}
	done := make(chan result, 1)
	go func() {
		start := time.Now()
		res, err := eng.RunInTx(ctx, "CREATE (:N {v: 1})", nil)
		done <- result{res: res, err: err, dt: time.Since(start)}
	}()

	select {
	case r := <-done:
		if r.err == nil {
			_ = r.res.Close()
			t.Fatal("RunInTx committed a write while every admission slot was held: " +
				"the write-admission bound (D617) was bypassed.")
		}
		if !errors.Is(r.err, context.DeadlineExceeded) {
			t.Fatalf("RunInTx err = %v, want context.DeadlineExceeded", r.err)
		}
		if r.res != nil {
			t.Fatal("RunInTx returned a non-nil Result alongside an error")
		}
		if r.dt >= watchdog {
			t.Fatalf("RunInTx returned after %v, want ~%v (deadline)", r.dt, deadline)
		}
	case <-time.After(watchdog):
		release() // let the parked write finish so the goroutine ends
		<-done
		t.Fatalf("RunInTx blocked for more than %v while the admission slot was held; the "+
			"engine write path is not context-aware (task #1301, rmp #2174)", watchdog)
	}

	release()
	if n := countLabel3566(t, eng, "N"); n != 0 {
		t.Fatalf("the timed-out RunInTx left %d :N nodes, want 0", n)
	}
}

// TestRunInTx_AcquiresAfterQuiesceEnds is the liveness companion: once the
// holder ends, a RunInTx with a generous deadline that was parked on the
// admission gate must be admitted and commit. This confirms the slot is
// genuinely handed on and that a parked admission left nothing behind.
func TestRunInTx_AcquiresAfterQuiesceEnds(t *testing.T) {
	t.Parallel()
	eng, _ := newWALStoreEngineWithStore(t)

	release := holdAdmission(t, eng)

	type result struct {
		res *cypher.Result
		err error
	}
	done := make(chan result, 1)
	go func() {
		// A generous deadline: long enough to outlast the short hold below, so
		// the admission should succeed rather than time out.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		res, err := eng.RunInTx(ctx, "CREATE (:N {v: 1})", nil)
		done <- result{res: res, err: err}
	}()

	// Keep the slot held briefly so RunInTx is genuinely parked, then free it.
	time.Sleep(50 * time.Millisecond)
	select {
	case r := <-done:
		if r.res != nil {
			_ = r.res.Close()
		}
		t.Fatalf("RunInTx returned (err = %v) while the only admission slot was held", r.err)
	default:
	}
	release()

	select {
	case r := <-done:
		if r.err != nil {
			t.Fatalf("RunInTx err = %v after the holder ended, want nil", r.err)
		}
		for r.res.Next() { // drain the (empty) result set
		}
		if err := r.res.Err(); err != nil {
			t.Fatalf("Result.Err: %v", err)
		}
		if err := r.res.Close(); err != nil {
			t.Fatalf("Result.Close: %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("RunInTx was never admitted after the holder ended; the admission slot " +
			"was not handed on")
	}
	if n := countLabel3566(t, eng, "N"); n != 1 {
		t.Fatalf("after the admitted RunInTx: %d :N nodes, want 1", n)
	}
}

// countLabel3566 returns the number of nodes labelled label in a fresh
// autocommit read.
func countLabel3566(t *testing.T, eng *cypher.Engine, label string) int64 {
	t.Helper()
	res, err := eng.Run(context.Background(), "MATCH (n:"+label+") RETURN count(n) AS c", nil)
	if err != nil {
		t.Fatalf("count %s: %v", label, err)
	}
	defer func() { _ = res.Close() }()
	if !res.Next() {
		t.Fatalf("count %s: no row (err %v)", label, res.Err())
	}
	c, ok := res.Record()["c"].(expr.IntegerValue)
	if !ok {
		t.Fatalf("count %s: %v", label, res.Record()["c"])
	}
	return int64(c)
}

// TestRunInTx_CommitsWhileAnotherTransactionIsOpen is the assertion that replaces
// the deleted exclusion test, and it states the contract rmp #2306 delivers: an
// open, uncommitted store transaction does NOT block an engine write.
//
// The old test held exactly this situation and called a successful RunInTx
// "exclusion broken". It is now the required outcome — concurrency control is the
// version chain and the conflict predicate, not a lock — so the same scenario is
// kept with its verdict inverted, which is the clearest possible record of what
// changed.
func TestRunInTx_CommitsWhileAnotherTransactionIsOpen(t *testing.T) {
	t.Parallel()
	eng, store := newWALStoreEngineWithStore(t)

	// An open, uncommitted transaction on a DISJOINT key, so nothing the engine
	// writes can legitimately conflict with it.
	other := store.Begin()
	if err := other.AddNode("held-by-other"); err != nil {
		t.Fatalf("AddNode on the open transaction: %v", err)
	}
	defer func() { _ = other.Rollback() }()

	const watchdog = 5 * time.Second
	done := make(chan error, 1)
	go func() {
		res, err := eng.RunInTx(context.Background(), "CREATE (:N {v: 1})", nil)
		if err != nil {
			done <- err
			return
		}
		for res.Next() { // drain the (empty) result set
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
			t.Fatalf("RunInTx failed while another transaction was open: %v.\n"+
				"An open transaction on a disjoint key must neither block nor conflict "+
				"with an engine write.", err)
		}
	case <-time.After(watchdog):
		t.Fatalf("RunInTx did not complete within %v while another transaction was open. "+
			"Something is serialising writers: rmp #2306 retired the store's "+
			"capacity-one semaphore, so an open transaction must not block a write.", watchdog)
	}
}
