package undo_test

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// onFailure is a metrics backend that runs f when a rollback has failed: its Tx is
// released, and RecoverLoser has not returned.
type onFailure struct{ f func() }

func (b onFailure) IncCounter(name string, _ uint64) {
	if name == "undo.rollback.failures" {
		b.f()
	}
}
func (onFailure) ObserveLatency(string, time.Duration) {}
func (onFailure) SetGauge(string, float64)             {}

// noRestore restores nothing: no rollback runs in these tests.
type noRestore struct{}

func (noRestore) Restore(context.Context, *undo.Record, *undo.CLRLogger) error { return nil }

// TestRecoverLoserReleasesOnce: a loser that the rollback pool does not take is released by
// the pool. RecoverLoser released it again; its Tx is pooled, so the second release could
// end the hold of another transaction on its undo stream (rmp #4039).
func TestRecoverLoserReleasesOnce(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g, err := paged.OpenInMemory(ctx, paged.Config[int, float64]{Codec: txn.NewIntCodec(), Weightless: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = g.Close(t.Context()) }) // the store has failed: an error is expected
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error { _, err := tx.CreateNode(ctx, nil, nil); return err }); err != nil {
		t.Fatal(err)
	}
	c := g.Components()
	newPool := func() *undo.RollbackPool {
		p, err := undo.NewRollbackPool(&undo.RollbackConfig{Store: c.Undo, Status: c.Status, Clock: c.Clock, Restorer: noRestore{}})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	page := uint64(1)
	for pagefile.IsReservedPage(pagefile.FileKindUndo, page) {
		page++
	}
	at := uint64(undo.MakePtr(page, undo.PageHeaderBytes))
	loser := wal.ATTEntry{TxID: mvcc.MakeTxID(c.Undo.Streams()-1, 1<<20, 0), TxHdrPtr: at, LastUndoPtr: at, State: wal.ATTAborting}

	t.Run("queue closed", func(t *testing.T) {
		testfw.Begin(t)
		// With one processor the other goroutine gets the released Tx next. The race
		// detector reports a second release of it.
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
		p := newPool()
		p.Close()
		stop, done := make(chan struct{}), make(chan struct{})
		go func() {
			defer close(done)
			for {
				h := undo.TakeTx(c.Undo)
				runtime.Gosched()
				if !h.Held() {
					t.Error("the Tx of another transaction was released")
				}
				h.GiveBack()
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
		for range 100 {
			if err := p.RecoverLoser(loser); !errors.Is(err, undo.ErrRollbackClosed) {
				t.Errorf("%v, want ErrRollbackClosed", err)
				break
			}
			runtime.Gosched()
		}
		close(stop)
		<-done
		if n := p.Stats().Abandoned; n != 100 {
			t.Errorf("%d rollbacks abandoned, want 100", n)
		}
	})

	t.Run("queue full", func(t *testing.T) {
		testfw.Begin(t)
		c.Purger.Close() // its worker finds the store stopped, and would put back the failure that is cleared below
		p := newPool()
		undo.FillQueue(p)
		var other *undo.HeldTx
		metrics.SetBackend(onFailure{func() { other = undo.TakeTx(c.Undo) }})
		defer metrics.SetBackend(nil)
		// The pool gives the Tx just released to the next one that asks, but not always
		// with the race detector.
		for range 20 {
			undo.ClearFailure(c.Undo)
			other = nil
			err := p.RecoverLoser(loser)
			if !errors.Is(err, undo.ErrFailed) {
				t.Fatalf("%v, want ErrFailed", err)
			}
			if other == nil {
				t.Fatalf("the failure was not counted: %v", err)
			}
			if !other.Held() {
				t.Fatal("the Tx of another transaction was released")
			}
			other.GiveBack()
		}
	})
}
