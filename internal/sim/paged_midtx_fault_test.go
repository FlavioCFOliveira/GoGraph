package sim

import (
	"errors"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestSimPagedMidTxFaultStopsAtTheOperation poisons the WAL while a write
// transaction is open (a checkpoint whose first fsync fails) and requires the
// transaction's next write operation itself to be refused with an error
// wrapping pagefile.ErrStoreUnavailable and to stop the store at once (task
// 3511, D606): a new transaction is refused before the failed one ends, and
// every later write is refused the same way. The transaction is already a writer,
// so the operation does not pass through the undo begin: only the write
// path's own error classification can stop the store there. The store then
// recovers to the last acknowledged commit.
func TestSimPagedMidTxFaultStopsAtTheOperation(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	ctx := t.Context()
	d, w, _, _ := faultBase(t, 9, nil)
	tx, err := w.g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tx.CreateKeyedNode(ctx, "midtx-a", []string{"A"}, nil); err != nil {
		t.Fatalf("first write: %v", err)
	}
	d.ArmSyncFaultAt(1)
	if err := w.g.Components().Checkpoint.RunOnce(ctx); err == nil {
		t.Fatal("the checkpoint succeeded over a failed fsync: the test is vacuous")
	}
	_, _, err = tx.CreateKeyedNode(ctx, "midtx-b", []string{"A"}, nil)
	if err == nil {
		t.Fatal("a write after the WAL was poisoned succeeded")
	}
	if !errors.Is(err, pagefile.ErrStoreUnavailable) {
		t.Fatalf("write after the fault: %v, want it wrapping ErrStoreUnavailable", err)
	}
	t.Logf("write after the fault refused: %v", err)
	// The operation itself must have stopped the store: a new transaction is
	// refused before this one ends (its Rollback would fail-stop too).
	if other, err := w.g.Begin(ctx); !errors.Is(err, pagefile.ErrStoreUnavailable) {
		if err == nil {
			_ = other.Rollback(ctx) // releases the wrongly admitted transaction before failing
		}
		t.Fatalf("begin after the failed operation: %v, want ErrStoreUnavailable", err)
	}
	_ = tx.Rollback(ctx) // the store is stopped: the rollback is refused, the next open undoes the loser
	expectRefusedWrite(t, w.g, pagefile.ErrStoreUnavailable)
	d.CrashHost()
	closeCrashed(t, w.g)
	reopenRecovered(t, d, w) // checks the store against the model: midtx-a never committed
	w.commit(t, 2)
	closeClean(t, w.g)
}
