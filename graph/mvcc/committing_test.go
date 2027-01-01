package mvcc

// committing_test.go — the committing mark of the commit-status table and the
// bounded, cycle-checked wait of a UNIQUE insert for a committing blocker
// (rmp #3532, decision D651).

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestCommitStatus_Committing: the mark leaves the entry ACTIVE for Resolve,
// is idempotent, is refused on an ended entry, and a committing entry may
// still be rolled back.
func TestCommitStatus_Committing(t *testing.T) {
	cs := newStatus(t, 4)
	tx := begin(t, cs, 0)
	if cs.Committing(tx) {
		t.Fatal("a fresh transaction reports committing")
	}
	for range 2 {
		if err := cs.MarkCommitting(tx); err != nil {
			t.Fatalf("MarkCommitting: %v", err)
		}
	}
	if !cs.Committing(tx) {
		t.Fatal("a marked transaction does not report committing")
	}
	if st, _ := cs.Resolve(tx); st != StatusActive {
		t.Fatalf("Resolve(committing) = %v, want active", st)
	}
	if err := cs.MarkAborting(tx); err != nil {
		t.Fatalf("MarkAborting(committing): %v", err)
	}
	if cs.Committing(tx) {
		t.Fatal("an aborting transaction reports committing")
	}
	if err := cs.MarkCommitting(tx); !errors.Is(err, ErrUnknownTxID) {
		t.Fatalf("MarkCommitting(aborting) = %v, want ErrUnknownTxID", err)
	}
	if err := cs.Abort(tx, 0); err != nil {
		t.Fatalf("Abort: %v", err)
	}
	if cs.Committing(tx) || cs.Committing(5) || cs.Committing(AbortedTS) {
		t.Fatal("an ended transaction or a timestamp reports committing")
	}
}

// claimantOf returns a claimant bound to a fresh txid of cs.
func claimantOf(t *testing.T, cs *CommitStatus) (*Claimant, uint64) {
	t.Helper()
	tx := begin(t, cs, 0)
	c := &Claimant{}
	c.Reset(cs, TxIDBase-1)
	c.Bind(tx)
	return c, tx
}

// TestClaimant_AwaitCommitting covers the outcomes of the wait: no wait for
// a blocker that is not committing; ended once the blocker commits or
// rolls back; ctx's error on cancellation; and a refusal, without waiting,
// of a wait that would close a cycle.
func TestClaimant_AwaitCommitting(t *testing.T) {
	ctx := context.Background()
	cs := newStatus(t, 32)

	t.Run("not committing", func(t *testing.T) {
		w, _ := claimantOf(t, cs)
		b := begin(t, cs, 0)
		if ended, err := w.AwaitCommitting(ctx, b); ended || err != nil {
			t.Fatalf("AwaitCommitting(in flight) = %v, %v, want false, nil", ended, err)
		}
	})
	t.Run("already ended", func(t *testing.T) {
		// The blocker ended between the caller's classification and the
		// wait: resolve again at once (the race FINDING 5783's test hit).
		w, _ := claimantOf(t, cs)
		b := begin(t, cs, 0)
		if err := cs.Abort(b, 0); err != nil {
			t.Fatal(err)
		}
		if ended, err := w.AwaitCommitting(ctx, b); !ended || err != nil {
			t.Fatalf("AwaitCommitting(ended) = %v, %v, want true, nil", ended, err)
		}
	})
	t.Run("rolling back", func(t *testing.T) {
		w, _ := claimantOf(t, cs)
		b := begin(t, cs, 0)
		if err := cs.MarkAborting(b); err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(20*time.Millisecond, func() { _ = cs.Abort(b, 0) }) // its rollback ends
		start := time.Now()
		if ended, err := w.AwaitCommitting(ctx, b); !ended || err != nil || time.Since(start) < 10*time.Millisecond {
			t.Fatalf("AwaitCommitting(aborting) = %v, %v after %v, want true, nil after the rollback", ended, err, time.Since(start))
		}
	})
	for _, commit := range []bool{true, false} {
		name := map[bool]string{true: "blocker commits", false: "blocker rolls back"}[commit]
		t.Run(name, func(t *testing.T) {
			w, _ := claimantOf(t, cs)
			b := begin(t, cs, 0)
			if err := cs.MarkCommitting(b); err != nil {
				t.Fatal(err)
			}
			res := make(chan bool, 1)
			go func() {
				ended, err := w.AwaitCommitting(ctx, b)
				if err != nil {
					t.Errorf("AwaitCommitting: %v", err)
				}
				res <- ended
			}()
			select {
			case <-res:
				t.Fatal("returned while the blocker is committing")
			case <-time.After(20 * time.Millisecond):
			}
			var err error
			if commit {
				err = cs.Commit(b, 7)
			} else {
				err = cs.Abort(b, 0)
			}
			if err != nil {
				t.Fatal(err)
			}
			if !<-res {
				t.Fatal("AwaitCommitting = false after the blocker ended")
			}
		})
	}
	t.Run("cancelled", func(t *testing.T) {
		w, _ := claimantOf(t, cs)
		b := begin(t, cs, 0)
		if err := cs.MarkCommitting(b); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = cs.Abort(b, 0) }() // ends the blocker
		cctx, cancel := context.WithCancel(ctx)
		time.AfterFunc(10*time.Millisecond, cancel)
		if ended, err := w.AwaitCommitting(cctx, b); ended || !errors.Is(err, context.Canceled) {
			t.Fatalf("AwaitCommitting(cancelled) = %v, %v, want false, context.Canceled", ended, err)
		}
	})
	t.Run("cycle", func(t *testing.T) {
		wa, a := claimantOf(t, cs)
		wb, b := claimantOf(t, cs)
		for _, tx := range []uint64{a, b} {
			if err := cs.MarkCommitting(tx); err != nil {
				t.Fatal(err)
			}
		}
		res := make(chan bool, 1)
		go func() {
			ended, err := wa.AwaitCommitting(ctx, b)
			if err != nil {
				t.Errorf("A waits for B: %v", err)
			}
			res <- ended
		}()
		time.Sleep(20 * time.Millisecond) // A publishes its edge and parks
		start := time.Now()
		if ended, err := wb.AwaitCommitting(ctx, a); ended || err != nil || time.Since(start) > DefaultWaitBudget/2 {
			t.Fatalf("B waits for A = %v, %v after %v, want an immediate false, nil", ended, err, time.Since(start))
		}
		if err := cs.Abort(b, 0); err != nil {
			t.Fatal(err)
		}
		if !<-res {
			t.Fatal("A did not end its wait after B rolled back")
		}
		if err := cs.Abort(a, 0); err != nil {
			t.Fatal(err)
		}
	})
}
