package undo_test

// The retention budget revokes a reader only for history that the reader holds (rmp #4122). The
// oldest reader when a pass ends need not be the one whose start the pass purged up to: these tests
// change the readers inside a pass, right after it read the horizon.

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// fill calls change until the live undo is twice the budget of these tests more than it was.
func (w *wakeStore) fill(change func()) {
	w.t.Helper()
	u := w.g.Components().Undo
	for i, from := 0, u.LiveUndoBytes(); u.LiveUndoBytes() <= from+2*paceBudget; i++ {
		if i > 20_000 {
			w.t.Fatalf("the live undo does not grow: %+v", u.SpaceStats())
		}
		change()
	}
}

// revocable begins a reader that the budget may revoke, and returns its check.
func (w *wakeStore) revocable() (check func() error) {
	s := w.g.BeginRead()
	w.t.Cleanup(func() { w.g.EndRead(s) })
	w.g.MarkRevocable(s)
	return func() error { return w.g.CheckSnapshot(s) }
}

// inPass runs f inside the next pass that begins after the call, between its reading of the horizon
// and the choice of the reader to revoke, and waits for f to end. It commits one write, whose page
// that pass must read.
func (w *wakeStore) inPass(f func()) {
	w.t.Helper()
	w.settle()
	var once atomic.Bool
	done := make(chan struct{})
	undo.SetPurgeLoadFault(w.p, func(uint64) error {
		if once.CompareAndSwap(false, true) {
			f()
			close(done)
		}
		return nil
	})
	defer undo.SetPurgeLoadFault(w.p, nil)
	w.write()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		w.t.Fatalf("no pass read a page: %v, %v", w.p.Err(), w.p.Retrying())
	}
}

// underBudget waits until the live undo is within the budget.
func (w *wakeStore) underBudget() {
	w.t.Helper()
	c := w.g.Components()
	for deadline := time.Now().Add(20 * time.Second); c.Retention.Over(); time.Sleep(100 * time.Microsecond) {
		if time.Now().After(deadline) {
			w.t.Fatalf("the live undo stays above the budget: %+v, %+v", c.Retention.Stats(), w.p.Stats())
		}
	}
}

func TestRetentionRevokesOnlyForHeldHistory_4122(t *testing.T) {
	testfw.Begin(t)
	// begin makes history of twice the budget and a revocable reader, and changes the readers
	// inside a pass so that the revocable one is the oldest when the pass ends. When held is set
	// the reader holds that history, else it began after it.
	for name, begin := range map[string]func(w *wakeStore, held bool) (check func() error){
		"an older reader leaves": func(w *wakeStore, held bool) (check func() error) {
			old := w.reader()
			check = w.around(held)
			w.inPass(func() { w.budget(); old.Close() })
			return check
		},
		"a reader publishes its start": func(w *wakeStore, held bool) (check func() error) {
			old := w.reader()
			check = w.around(held)
			w.settle()
			c := w.g.Components()
			slot := c.Horizon.EnterHolding()
			old.Close() // what it held stays: the start of the next one is unknown
			w.inPass(func() {
				w.budget()
				start := c.Clock.ReadTS()
				c.Horizon.Publish(slot, start)
				c.Horizon.Leave(slot)
				w.p.ReaderEnded(start)
			})
			return check
		},
		"the reader begins": func(w *wakeStore, held bool) (check func() error) {
			w.inPass(func() { check = w.around(held); w.budget() })
			return check
		},
	} {
		for _, held := range []bool{false, true} {
			sub := name + ", history before it"
			if held {
				sub = name + ", history it holds"
			}
			t.Run(sub, func(t *testing.T) {
				w := openWake(t)
				w.g.Components().Retention.SetBytes(-1)
				check := begin(w, held)
				w.underBudget() // by a purge of what nobody holds, or by the revocation
				err := check()
				if held && !errors.Is(err, mvcc.ErrSnapshotTooOld) || !held && err != nil {
					t.Fatalf("the reader holds the history: %v; its check: %v (%+v)", held, err, w.g.Components().Retention.Stats())
				}
			})
		}
	}
}

// around begins a revocable reader after history of twice the budget, or before it when held is set.
func (w *wakeStore) around(held bool) (check func() error) {
	if held {
		check = w.revocable()
		w.fill(w.write)
		return check
	}
	w.fill(w.write)
	check = w.revocable()
	w.write()
	return check
}

// budget sets the budget of these tests.
func (w *wakeStore) budget() { w.g.Components().Retention.SetBytes(paceBudget) }

// TestRetentionWaitsForRollbackEnd_4122: a transaction that is rolled back and has not yet given up
// its stream cannot be purged. Its undo is no history of a reader that began later.
func TestRetentionWaitsForRollbackEnd_4122(t *testing.T) {
	testfw.Begin(t)
	w := openWake(t)
	c := w.g.Components()
	c.Retention.SetBytes(-1)
	undo.SetPurgeReadyFault(w.p, func(txid uint64) bool {
		st, _ := c.Status.Resolve(txid)
		return st == mvcc.StatusAborted
	})
	w.fill(w.abort)
	w.write() // the reader begins after the end of the rollbacks
	check := w.revocable()
	w.write()
	w.budget()
	w.settle()
	if !c.Retention.Over() {
		t.Fatal("the budget is not exceeded: the test did not reach its condition")
	}
	undo.SetPurgeReadyFault(w.p, nil)
	w.settle()
	w.underBudget()
	if err := check(); err != nil {
		t.Fatalf("the reader was revoked for the undo of rollbacks before it: %v (%+v)", err, c.Retention.Stats())
	}
}
