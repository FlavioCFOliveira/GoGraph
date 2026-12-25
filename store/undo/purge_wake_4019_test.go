package undo_test

// The end of a reader wakes purge only when the reader held purge back, and no wake that purge needs
// is lost (rmp #4019). In these tests the worker waits an hour between passes, so that only
// a wake begins one: a lost wake is history that stays.

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

type wakeStore struct {
	t  *testing.T
	g  *paged.Graph[string, int64]
	p  *undo.Purger
	id uint64
	n  int64
}

func openWake(t *testing.T) *wakeStore {
	t.Helper()
	ctx := t.Context()
	g, err := paged.OpenInMemory[string, int64](ctx, paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{PageCacheBytes: 4 << 20, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := g.Close(cctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	w := &wakeStore{t: t, g: g, p: g.Components().Purger}
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) (err error) {
		w.id, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "p", Value: lpg.Int64Value(0)}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	undo.SetPurgeIdle(w.p, time.Hour)
	w.settle()
	return w
}

func (w *wakeStore) write() {
	w.t.Helper()
	w.n++
	if err := w.g.Update(w.t.Context(), func(tx *paged.Tx[string, int64]) error {
		return tx.SetNodeProperty(w.t.Context(), w.id, "p", lpg.Int64Value(w.n))
	}); err != nil {
		w.t.Fatal(err)
	}
}

// abort rolls a write back: its undo waits for the readers of its time too.
func (w *wakeStore) abort() {
	w.t.Helper()
	tx, err := w.g.Begin(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	if err := tx.SetNodeProperty(w.t.Context(), w.id, "p", lpg.Int64Value(-1)); err != nil {
		w.t.Fatal(err)
	}
	if err := tx.Rollback(w.t.Context()); err != nil {
		w.t.Fatal(err)
	}
}

func (w *wakeStore) reader() graph.View[string, int64] {
	w.t.Helper()
	v, err := w.g.View(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	return v
}

// settle wakes purge until a pass has begun and ended after the call, and its worker waits.
func (w *wakeStore) settle() {
	w.t.Helper()
	ended := make(chan struct{}, 1)
	undo.SetPurgePassEnd(w.p, func() {
		select {
		case ended <- struct{}{}:
		default:
		}
	})
	defer undo.SetPurgePassEnd(w.p, nil)
	for range 3 { // the first may have begun before the call
		w.p.Notify()
		select {
		case <-ended:
		case <-time.After(20 * time.Second):
			w.t.Fatalf("no pass: %v, %v", w.p.Err(), w.p.Retrying())
		}
	}
	for quiet, passes := 0, w.p.Stats().Passes; quiet < 5; quiet++ { // the worker is on its way to the wait
		time.Sleep(time.Millisecond)
		if now := w.p.Stats().Passes; now != passes {
			quiet, passes = 0, now
		}
	}
}

// purged waits until no history is left, without a wake of its own.
func (w *wakeStore) purged(what string) {
	w.t.Helper()
	newest := w.g.Components().Clock.ReadTS()
	deadline := time.Now().Add(10 * time.Second)
	for w.p.Stats().History > 0 || w.p.PurgedThrough() < newest {
		if time.Now().After(deadline) {
			w.t.Fatalf("%s: a wake was lost: %d transactions of history, purged through %d of %d (%v)", what, w.p.Stats().History, w.p.PurgedThrough(), newest, w.p.Err())
		}
		time.Sleep(100 * time.Microsecond)
	}
}

func TestReaderEndWakesPurge_4019(t *testing.T) {
	testfw.Begin(t)
	w := openWake(t)
	for name, change := range map[string]func(){
		"a commit":                w.write,
		"a rollback":              w.abort,
		"a commit, a rollback":    func() { w.write(); w.abort() },
		"many commits":            func() { w.write(); w.write(); w.write() },
		"a rollback, a commit":    func() { w.abort(); w.write() },
		"a reader between two":    func() { w.write(); w.reader().Close(); w.write() },
		"a transaction as reader": func() { w.write() },
	} {
		for _, inside := range []bool{false, true} { // the end of the pass, or after it
			var old func()
			if name == "a transaction as reader" {
				tx, err := w.g.Begin(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				old = func() { _ = tx.Rollback(context.Background()) } // it wrote nothing
			} else {
				old = w.reader().Close
			}
			if inside {
				// The reader leaves after the pass read the horizon and before it says which
				// readers it waits for.
				change()
				w.settle()
				if w.p.Stats().History == 0 {
					t.Fatalf("%s: the reader holds nothing back", name)
				}
				var once sync.Once
				undo.SetPurgePassEnd(w.p, func() { once.Do(old) })
				w.p.Notify()
			} else {
				change()
				w.settle()
				if w.p.Stats().History == 0 {
					t.Fatalf("%s: the reader holds nothing back", name)
				}
				old()
			}
			w.purged(fmt.Sprintf("%s, inside a pass %v", name, inside))
			undo.SetPurgePassEnd(w.p, nil)
		}
	}

	// Two readers: the end of the last one matters, in either order. The undo of a rollback waits
	// also for a reader that began right after it.
	for _, change := range []func(){w.write, w.abort} {
		for _, swap := range []bool{false, true} {
			a := w.reader()
			change()
			b := w.reader()
			w.settle()
			if swap {
				a, b = b, a
			}
			a.Close()
			w.settle()
			b.Close()
			w.purged("two readers")
		}
	}

	// A pass that meets a reader between its entry and the publication of its start cannot know
	// what it holds back.
	c := w.g.Components()
	slot := c.Horizon.EnterHolding()
	w.write()
	w.settle()
	start := c.Clock.ReadTS()
	c.Horizon.Publish(slot, start)
	c.Horizon.Leave(slot)
	w.p.ReaderEnded(start)
	w.purged("a reader that was about to publish its start")
}

func TestReadsAloneDoNotWakePurge_4019(t *testing.T) {
	testfw.Begin(t)
	w := openWake(t)
	w.write()
	w.purged("a commit")
	w.settle()
	passes := w.p.Stats().Passes
	for range 500 {
		v := w.reader()
		if _, err := v.HasEdge(t.Context(), "a", "b"); err != nil {
			t.Fatal(err)
		}
		v.Close()
	}
	time.Sleep(20 * time.Millisecond)
	if n := w.p.Stats().Passes - passes; n != 0 {
		t.Errorf("500 reads of a store without history woke purge for %d passes", n)
	}
	// Beside a reader that holds history, those that hold none do not wake purge either.
	old := w.reader()
	w.write()
	w.settle()
	passes = w.p.Stats().Passes
	for range 500 {
		w.reader().Close()
	}
	time.Sleep(20 * time.Millisecond)
	if n := w.p.Stats().Passes - passes; n != 0 {
		t.Errorf("500 reads beside an old one woke purge for %d passes", n)
	}
	old.Close()
	w.purged("the old reader")
}

// TestReadersAndPurgeInterleaved_4019: readers that begin and end while others write and purge
// runs leave, each time the last of them ends, no history behind.
func TestReadersAndPurgeInterleaved_4019(t *testing.T) {
	env := testfw.Begin(t)
	w := openWake(t)
	const readers = 6
	var began atomic.Int64
	for round := range 40 {
		var wg sync.WaitGroup
		for range readers {
			r := env.Fork()
			wg.Go(func() {
				for range 1 + r.IntN(12) {
					v, err := w.g.View(t.Context())
					if err != nil {
						t.Error(err)
						return
					}
					began.Add(1)
					if d := r.IntN(4); d > 0 {
						time.Sleep(time.Duration(r.IntN(50*d)) * time.Microsecond)
					}
					v.Close()
				}
			})
		}
		r := env.Fork()
		for range 1 + r.IntN(6) {
			if r.IntN(4) == 0 {
				w.abort()
			} else {
				w.write()
			}
			if r.IntN(3) == 0 {
				time.Sleep(time.Duration(r.IntN(200)) * time.Microsecond)
			}
		}
		wg.Wait()
		w.purged(fmt.Sprintf("round %d, %d readers", round, began.Load()))
	}
}
