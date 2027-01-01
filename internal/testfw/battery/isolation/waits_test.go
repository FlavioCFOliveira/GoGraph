package isolation_test

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// waitSlack is the scheduling allowance on top of mvcc.DefaultWaitBudget for
// a bounded wait measured under the race detector on a loaded host.
const waitSlack = 4 * time.Second

// newCS returns a commit-status table of n streams, closed when the test ends.
func newCS(t *testing.T, n int) *mvcc.CommitStatus {
	t.Helper()
	cs, err := mvcc.NewCommitStatus(mvcc.CommitStatusConfig{Streams: n, AcquireWait: 5 * time.Millisecond, CommitSlotWait: time.Millisecond})
	if err != nil {
		t.Fatalf("NewCommitStatus: %v", err)
	}
	t.Cleanup(cs.Close)
	return cs
}

// blocker is one state of the transaction a refused writer waits on, with the
// outcome mvcc.WaitTable.Wait documents for it.
type blocker struct {
	name string
	// setup returns the head stamp to wait on; end, when non-nil, ends the
	// blocker while the waiter is parked.
	setup func(t *testing.T, cs *mvcc.CommitStatus, wt *mvcc.WaitTable) (head uint64, end func())
	// waits reports that Wait must not return before end runs; retry is the
	// documented result.
	waits, retry bool
}

// blockers lists every row of the Wait documentation.
func blockers(ts *atomic.Uint64) []blocker {
	begin := func(t *testing.T, cs *mvcc.CommitStatus, flags uint64) uint64 {
		t.Helper()
		txid, _, err := cs.Begin(context.Background(), flags)
		if err != nil {
			t.Fatalf("CommitStatus.Begin: %v", err)
		}
		return txid
	}
	commit := func(t *testing.T, cs *mvcc.CommitStatus, txid uint64) {
		t.Helper()
		if err := cs.Commit(txid, ts.Add(1)); err != nil {
			t.Fatalf("CommitStatus.Commit: %v", err)
		}
		if err := cs.Release(txid); err != nil {
			t.Fatalf("CommitStatus.Release: %v", err)
		}
	}
	abort := func(t *testing.T, cs *mvcc.CommitStatus, txid uint64) {
		t.Helper()
		if err := cs.Abort(txid, ts.Load()); err != nil {
			t.Fatalf("CommitStatus.Abort: %v", err)
		}
	}
	return []blocker{
		{name: "bounded with an entry, until it leaves", waits: true, retry: true,
			setup: func(t *testing.T, cs *mvcc.CommitStatus, wt *mvcc.WaitTable) (uint64, func()) {
				tx := begin(t, cs, mvcc.BoundedTxBit)
				wt.Enter(tx, mvcc.WaitQueue{})
				return tx, func() { commit(t, cs, tx); wt.Leave(tx) }
			}},
		{name: "implicit without an entry, until it commits", waits: true, retry: true,
			setup: func(t *testing.T, cs *mvcc.CommitStatus, _ *mvcc.WaitTable) (uint64, func()) {
				tx := begin(t, cs, mvcc.ImplicitTxBit)
				return tx, func() { commit(t, cs, tx) }
			}},
		{name: "rollback running, until it ends", waits: true, retry: true,
			setup: func(t *testing.T, cs *mvcc.CommitStatus, _ *mvcc.WaitTable) (uint64, func()) {
				tx := begin(t, cs, 0)
				if err := cs.MarkAborting(tx); err != nil {
					t.Fatal(err)
				}
				return tx, func() { abort(t, cs, tx) }
			}},
		{name: "explicit in flight, refused at once", waits: false, retry: false,
			setup: func(t *testing.T, cs *mvcc.CommitStatus, _ *mvcc.WaitTable) (uint64, func()) {
				return begin(t, cs, 0), nil
			}},
		{name: "committed, retry at once", waits: false, retry: true,
			setup: func(t *testing.T, cs *mvcc.CommitStatus, _ *mvcc.WaitTable) (uint64, func()) {
				tx := begin(t, cs, mvcc.BoundedTxBit)
				commit(t, cs, tx)
				return tx, nil
			}},
		{name: "aborted, retry at once", waits: false, retry: true,
			setup: func(t *testing.T, cs *mvcc.CommitStatus, _ *mvcc.WaitTable) (uint64, func()) {
				tx := begin(t, cs, mvcc.ImplicitTxBit)
				if err := cs.MarkAborting(tx); err != nil {
					t.Fatal(err)
				}
				abort(t, cs, tx)
				return tx, nil
			}},
		{name: "commit timestamp, retry at once", waits: false, retry: true,
			setup: func(*testing.T, *mvcc.CommitStatus, *mvcc.WaitTable) (uint64, func()) {
				return ts.Add(1), nil
			}},
		{name: "AbortedTS, retry at once", waits: false, retry: true,
			setup: func(*testing.T, *mvcc.CommitStatus, *mvcc.WaitTable) (uint64, func()) {
				return mvcc.AbortedTS, nil
			}},
	}
}

// TestWaitTableTruthTable draws rows of the mvcc.WaitTable.Wait documentation
// at random: a waiter parks exactly when its blocker runs no caller code
// before it ends (bounded, implicit, rolling back), returns at once otherwise,
// and reports retry as documented; a deadline that passes reports neither
// retry nor an error, and a zero deadline is mvcc.DefaultWaitBudget.
func TestWaitTableTruthTable(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	var ts atomic.Uint64
	rows := blockers(&ts)
	for i := range testfw.AtLeast(r, 24) {
		row := rows[r.IntN(len(rows))]
		cs := newCS(t, 4)
		var wt mvcc.WaitTable
		head, end := row.setup(t, cs, &wt)
		type result struct {
			q            mvcc.WaitQueue
			retry, woken bool
			err          error
		}
		done := make(chan result, 1)
		start := time.Now()
		go func() {
			q, retry, woken, err := wt.Wait(context.Background(), cs, head, time.Now().Add(30*time.Second))
			done <- result{q, retry, woken, err}
		}()
		if row.waits {
			select {
			case res := <-done:
				t.Fatalf("row %d %q: Wait returned %+v while the blocker was in flight", i, row.name, res)
			case <-time.After(time.Duration(testfw.IntBetween(r, 2, 10)) * time.Millisecond):
			}
			end()
		}
		var res result
		select {
		case res = <-done:
		case <-time.After(mvcc.DefaultWaitBudget + waitSlack):
			t.Fatalf("row %d %q: Wait did not return within %v after the blocker ended", i, row.name, mvcc.DefaultWaitBudget+waitSlack)
		}
		if res.retry != row.retry || res.err != nil {
			t.Fatalf("row %d %q: Wait = retry %t err %v, want retry %t", i, row.name, res.retry, res.err, row.retry)
		}
		if !row.waits && time.Since(start) > waitSlack {
			t.Fatalf("row %d %q: Wait took %v for a blocker it must not wait on", i, row.name, time.Since(start))
		}
		if res.woken {
			wt.HandoffDone()
			wt.HandOff(res.q)
		}
		if n := wt.Handoffs(); n != 0 {
			t.Fatalf("row %d %q: %d hand-off tokens owed after the row", i, row.name, n)
		}
	}

	t.Run("deadline", func(t *testing.T) {
		testfw.Begin(t)
		cs := newCS(t, 2)
		var wt mvcc.WaitTable
		tx, _, err := cs.Begin(context.Background(), mvcc.BoundedTxBit)
		if err != nil {
			t.Fatal(err)
		}
		wt.Enter(tx, mvcc.WaitQueue{})
		d := time.Duration(testfw.IntBetween(r, 1, 20)) * time.Millisecond
		start := time.Now()
		q, retry, woken, err := wt.Wait(context.Background(), cs, tx, time.Now().Add(d))
		if el := time.Since(start); retry || woken || err != nil || !q.Empty() || el < d || el > d+waitSlack {
			t.Fatalf("Wait past a %v deadline = retry %t woken %t err %v after %v", d, retry, woken, err, el)
		}
		wt.Leave(tx)
	})
	t.Run("zero deadline is the wait budget", func(t *testing.T) {
		testfw.Begin(t)
		cs := newCS(t, 2)
		var wt mvcc.WaitTable
		tx, _, err := cs.Begin(context.Background(), mvcc.ImplicitTxBit)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		_, retry, _, err := wt.Wait(context.Background(), cs, tx, time.Time{})
		if el := time.Since(start); retry || err != nil || el < mvcc.DefaultWaitBudget || el > mvcc.DefaultWaitBudget+waitSlack {
			t.Fatalf("Wait with a zero deadline = retry %t err %v after %v, want no retry after %v", retry, err, el, mvcc.DefaultWaitBudget)
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		testfw.Begin(t)
		cs := newCS(t, 2)
		var wt mvcc.WaitTable
		tx, _, err := cs.Begin(context.Background(), mvcc.ImplicitTxBit)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(testfw.IntBetween(r, 1, 10))*time.Millisecond)
		defer cancel()
		if _, retry, _, err := wt.Wait(ctx, cs, tx, time.Now().Add(30*time.Second)); retry || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("cancelled Wait = retry %t err %v, want context.DeadlineExceeded", retry, err)
		}
	})
}

// TestEngineWaits checks the engine's waits end within mvcc.DefaultWaitBudget
// with mvcc.ErrSerializationConflict and never deadlock:
//   - a bounded writer blocked by an explicit transaction is refused, not
//     parked behind it;
//   - two explicit transactions that each want the other's key (a wait-for
//     cycle) are both refused at once;
//   - bounded writers taking two keys in opposite orders (wait-for cycles)
//     all finish, each within the budget, committed or refused.
func TestEngineWaits(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s := storetest.Open[string, int64](t, env)
	g := s.Graph()
	keys := []string{"wa", "wb", "wc"}
	ids := map[string]uint64{}
	if err := g.Update(ctx, func(tx *txT) error {
		for _, k := range keys {
			id, _, err := tx.CreateKeyedNode(ctx, k, nil, prop("n", 0))
			if err != nil {
				return err
			}
			ids[k] = id
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var seq atomic.Int64
	write := func(tx *txT, k string) error {
		return tx.SetNodeProperty(ctx, ids[k], "n", value.Int64Value(seq.Add(1)))
	}

	t.Run("bounded behind explicit", func(t *testing.T) {
		testfw.Begin(t)
		holder, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := write(holder, "wa"); err != nil {
			t.Fatal(rollback(ctx, holder, err))
		}
		start := time.Now()
		err = g.Update(ctx, func(tx *txT) error { return write(tx, "wa") })
		el := time.Since(start)
		if rerr := holder.Rollback(ctx); rerr != nil {
			t.Fatal(rerr)
		}
		if !errors.Is(err, mvcc.ErrSerializationConflict) || el > mvcc.DefaultWaitBudget+waitSlack {
			t.Fatalf("Update behind an explicit holder = %v after %v, want ErrSerializationConflict within %v", err, el, mvcc.DefaultWaitBudget)
		}
		if err := g.Update(ctx, func(tx *txT) error { return write(tx, "wa") }); err != nil {
			t.Fatalf("Update after the holder rolled back: %v", err)
		}
	})

	t.Run("explicit cycle", func(t *testing.T) {
		testfw.Begin(t)
		t1, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t2, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(rollback(ctx, t1, err))
		}
		defer func() {
			if err := errors.Join(t1.Rollback(ctx), t2.Rollback(ctx)); err != nil {
				t.Errorf("rollback: %v", err)
			}
		}()
		if err := errors.Join(write(t1, "wa"), write(t2, "wb")); err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct {
			tx  *txT
			key string
		}{{t1, "wb"}, {t2, "wa"}} {
			start := time.Now()
			err := write(c.tx, c.key)
			if el := time.Since(start); !errors.Is(err, mvcc.ErrSerializationConflict) || el > mvcc.DefaultWaitBudget+waitSlack {
				t.Fatalf("write of %s held by the other explicit transaction = %v after %v, want ErrSerializationConflict at once", c.key, err, el)
			}
		}
	})

	t.Run("bounded cycles", func(t *testing.T) {
		env := testfw.Begin(t)
		var committed, refused atomic.Int64
		worker := func(ctx context.Context, gr *stress.Goroutine) error {
			for range gr.Ops {
				if gr.Stopped() {
					return nil
				}
				a, b := gr.Rand.IntN(len(keys)), gr.Rand.IntN(len(keys)-1)
				if b >= a {
					b++
				}
				start := time.Now()
				err := g.Update(ctx, func(tx *txT) error {
					if err := tx.SetNodeProperty(ctx, ids[keys[a]], "n", value.Int64Value(1)); err != nil {
						return err
					}
					runtime.Gosched()
					return tx.SetNodeProperty(ctx, ids[keys[b]], "n", value.Int64Value(2))
				})
				el := time.Since(start)
				switch {
				case err == nil:
					committed.Add(1)
				case retryable(err):
					refused.Add(1)
				case stopping(ctx, gr):
					return nil
				default:
					return fmt.Errorf("Update %s then %s: %w", keys[a], keys[b], err)
				}
				if el > mvcc.DefaultWaitBudget+waitSlack {
					return fmt.Errorf("Update %s then %s took %v, beyond the wait budget %v", keys[a], keys[b], el, mvcc.DefaultWaitBudget)
				}
			}
			return nil
		}
		stress.Run(t, env, stress.Config{Workers: []stress.Worker{worker}, Ops: testfw.AtLeast(env.Rand(), 64), Levels: stress.Levels(env)})
		if committed.Load() == 0 {
			t.Fatalf("no writer committed (%d refused)", refused.Load())
		}
		t.Logf("committed %d, refused %d", committed.Load(), refused.Load())
	})
	closeStore(ctx, t, s)
}
