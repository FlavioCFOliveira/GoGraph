package mvcc

// txwait_test.go — the wait table of the paged engine (sprint 382 task 3474,
// proving task 3426 "Implement write claims and waits"): FIFO hand-off on a
// bounded transaction's end, abandoned waiters, deadlines, cancellation, and
// the commit-status poll for blockers without an entry.

import (
	"context"
	"errors"
	"testing"
	"time"
)

// queued returns the number of waiters parked on txid.
func (t *WaitTable) queued(txid uint64) int {
	key := txKey(txid)
	sh := t.shard(key)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	n := 0
	for w := sh.m[key].head; w != nil; w = w.next {
		n++
	}
	return n
}

// awaitQueued blocks until n waiters are parked on txid.
func awaitQueued(t *testing.T, wt *WaitTable, txid uint64, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for wt.queued(txid) != n {
		if time.Now().After(deadline) {
			t.Fatalf("%d waiters parked on %#x, want %d", wt.queued(txid), txid, n)
		}
		time.Sleep(50 * time.Microsecond)
	}
}

type waitResult struct {
	id      int
	q       WaitQueue
	retry   bool
	woken   bool
	err     error
	release chan struct{}
}

// TestWaitTable_FIFOHandOff: writers parked on a bounded transaction are
// woken one at a time in arrival order; Leave wakes only the first, which
// inherits the rest and hands them on once its attempt has run. An
// abandoned (cancelled) waiter is skipped by the hand-off.
func TestWaitTable_FIFOHandOff(t *testing.T) {
	t.Parallel()
	cs := newStatus(t, 2)
	var wt WaitTable
	holder := begin(t, cs, BoundedTxBit)
	wt.Enter(holder, WaitQueue{})

	const n = 4
	results := make(chan waitResult, n)
	cancelled, cancel := context.WithCancel(context.Background())
	for i := range n {
		ctx := context.Background()
		if i == 1 {
			ctx = cancelled // waiter 1 gives up before the hand-off
		}
		go func() {
			q, retry, woken, err := wt.Wait(ctx, cs, holder, time.Now().Add(10*time.Second))
			r := waitResult{id: i, q: q, retry: retry, woken: woken, err: err, release: make(chan struct{})}
			results <- r
			if woken {
				<-r.release // the attempt this waiter was woken for
				wt.HandoffDone()
				wt.HandOff(q)
			}
		}()
		awaitQueued(t, &wt, holder, i+1)
	}
	cancel()
	r := <-results
	if r.id != 1 || !errors.Is(r.err, context.Canceled) || r.retry || r.woken {
		t.Fatalf("cancelled waiter returned %+v, want id 1 with context.Canceled", r)
	}

	commit(t, cs, holder, 1)
	wt.Leave(holder)
	for _, want := range []int{0, 2, 3} {
		r := <-results
		if r.id != want || !r.retry || !r.woken || r.err != nil {
			t.Fatalf("woke %+v, want waiter %d woken with retry", r, want)
		}
		select {
		case other := <-results:
			t.Fatalf("waiter %d woke while waiter %d still held the hand-off", other.id, r.id)
		case <-time.After(5 * time.Millisecond):
		}
		if wt.handoffs.Load() != 1 {
			t.Fatalf("%d hand-offs in flight, want 1", wt.handoffs.Load())
		}
		close(r.release)
	}
	deadline := time.Now().Add(5 * time.Second)
	for wt.handoffs.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d hand-off tokens never retired", wt.handoffs.Load())
		}
		time.Sleep(50 * time.Microsecond)
	}
	if _, retry, _, err := wt.Wait(context.Background(), cs, holder, time.Time{}); !retry || err != nil {
		t.Fatalf("Wait on an ended holder = retry %v err %v, want retry at once", retry, err)
	}
}

// TestWaitTable_Deadline: a wait whose deadline passes reports no retry and
// no error, and leaves no waiter behind.
func TestWaitTable_Deadline(t *testing.T) {
	t.Parallel()
	cs := newStatus(t, 1)
	var wt WaitTable
	holder := begin(t, cs, BoundedTxBit)
	wt.Enter(holder, WaitQueue{})
	q, retry, woken, err := wt.Wait(context.Background(), cs, holder, time.Now().Add(time.Millisecond))
	if retry || woken || err != nil || !q.Empty() {
		t.Fatalf("timed-out Wait = retry %v woken %v err %v, want false/false/nil", retry, woken, err)
	}
	wt.Leave(holder) // the abandoned waiter is dropped, nobody is woken
	if wt.handoffs.Load() != 0 {
		t.Fatal("Leave woke an abandoned waiter")
	}
}

// TestWaitTable_PollWithoutEntry: blockers that have no wait-table entry are
// observed through the commit-status table — an implicit writer until it
// commits, a rollback until it ends — while an explicit writer is refused at
// once and a corrupt stamp is an error.
func TestWaitTable_PollWithoutEntry(t *testing.T) {
	t.Parallel()
	type tc struct {
		name  string
		flags uint64
		setup func(t *testing.T, cs *CommitStatus, tx uint64)
		end   func(t *testing.T, cs *CommitStatus, tx uint64)
		retry bool
		waits bool
	}
	cases := []tc{
		{name: "implicit until commit", flags: ImplicitTxBit, retry: true, waits: true,
			end: func(t *testing.T, cs *CommitStatus, tx uint64) { commit(t, cs, tx, 1) }},
		{name: "rollback until it ends", flags: 0, retry: true, waits: true,
			setup: func(t *testing.T, cs *CommitStatus, tx uint64) {
				if err := cs.MarkAborting(tx); err != nil {
					t.Fatal(err)
				}
			},
			end: func(t *testing.T, cs *CommitStatus, tx uint64) {
				if err := cs.Abort(tx, 0); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "explicit refused at once", flags: 0, retry: false, waits: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			cs := newStatus(t, 2)
			var wt WaitTable
			tx := begin(t, cs, c.flags)
			if c.setup != nil {
				c.setup(t, cs, tx)
			}
			done := make(chan struct{})
			var retry bool
			var err error
			go func() {
				defer close(done)
				_, retry, _, err = wt.Wait(context.Background(), cs, tx, time.Now().Add(10*time.Second))
			}()
			if c.waits {
				select {
				case <-done:
					t.Fatal("Wait returned while the blocker was still in flight")
				case <-time.After(10 * time.Millisecond):
				}
				c.end(t, cs, tx)
			}
			<-done
			if retry != c.retry || err != nil {
				t.Fatalf("Wait = retry %v err %v, want retry %v", retry, err, c.retry)
			}
		})
	}
	t.Run("corrupt stamp", func(t *testing.T) {
		t.Parallel()
		cs := newStatus(t, 1)
		var wt WaitTable
		_, retry, _, err := wt.Wait(context.Background(), cs, MakeTxID(0, 9, ImplicitTxBit), time.Time{})
		if retry || !errors.Is(err, ErrInvalidStamp) {
			t.Fatalf("Wait(corrupt) = retry %v err %v, want ErrInvalidStamp", retry, err)
		}
	})
	t.Run("cancelled poll", func(t *testing.T) {
		t.Parallel()
		cs := newStatus(t, 1)
		var wt WaitTable
		tx := begin(t, cs, ImplicitTxBit)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Millisecond)
		defer cancel()
		_, retry, _, err := wt.Wait(ctx, cs, tx, time.Now().Add(10*time.Second))
		if retry || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Wait = retry %v err %v, want context.DeadlineExceeded", retry, err)
		}
	})
}

// TestWaitTable_TakeAndWaitAhead (task 3550): a writer that keeps its place
// parks at the HEAD of a holder's queue (WaitAhead); Take removes the
// holder's entry and returns its queue without waking anyone; handing that
// queue on wakes the writer that waited ahead first, which inherits the
// rest. Concat keeps the order of both queues.
func TestWaitTable_TakeAndWaitAhead(t *testing.T) {
	t.Parallel()
	cs := newStatus(t, 2)
	var wt WaitTable
	holder := begin(t, cs, BoundedTxBit)
	wt.Enter(holder, WaitQueue{})

	results := make(chan waitResult, 2)
	park := func(id int, ahead bool) {
		go func() {
			wait := wt.Wait
			if ahead {
				wait = wt.WaitAhead
			}
			q, retry, woken, err := wait(context.Background(), cs, holder, time.Now().Add(10*time.Second))
			r := waitResult{id: id, q: q, retry: retry, woken: woken, err: err, release: make(chan struct{})}
			results <- r
			if woken {
				<-r.release
				wt.HandoffDone()
				wt.HandOff(q)
			}
		}()
	}
	park(0, false)
	awaitQueued(t, &wt, holder, 1)
	park(1, true) // arrives second, parks first
	awaitQueued(t, &wt, holder, 2)

	q := wt.Take(holder)
	if n := wt.queued(holder); n != 0 {
		t.Fatalf("%d waiters still listed after Take, want 0", n)
	}
	select {
	case r := <-results:
		t.Fatalf("Take woke waiter %d", r.id)
	case <-time.After(5 * time.Millisecond):
	}
	commit(t, cs, holder, 1)
	wt.HandOff(WaitQueue{}.Concat(q).Concat(WaitQueue{}))
	for _, want := range []int{1, 0} {
		r := <-results
		if r.id != want || !r.retry || !r.woken || r.err != nil {
			t.Fatalf("woke %+v, want waiter %d woken with retry", r, want)
		}
		close(r.release)
	}
}

// TestWaitTable_AdaptiveDeferLimit (task 3553): the defer limit starts at
// MinBargeDefer, follows the BargeDeferPercentile-th percentile of the last
// BargeDeferSamples protected-attempt durations — not their maximum — stays
// within MaxBargeDefer however slow the attempts, and falls back as faster
// attempts replace the slow ones. HoldHandoff takes a token HandoffDone
// retires.
func TestWaitTable_AdaptiveDeferLimit(t *testing.T) {
	t.Parallel()
	var wt WaitTable
	if got := wt.DeferLimit(); got != MinBargeDefer {
		t.Fatalf("initial DeferLimit = %v, want %v", got, MinBargeDefer)
	}
	observe := func(n int, d time.Duration) {
		for range n {
			wt.ObserveHandoff(d)
		}
	}
	steps := []struct {
		name string
		n    int
		d    time.Duration
		want time.Duration
	}{
		{"grows with slow attempts", BargeDeferSamples, 10 * time.Millisecond, 10 * time.Millisecond},
		{"a few outliers do not move the percentile", 3, time.Second, 10 * time.Millisecond},
		{"bounded by the cap", BargeDeferSamples, time.Second, MaxBargeDefer},
		{"falls back as attempts get faster", BargeDeferSamples, 50 * time.Microsecond, MinBargeDefer},
		{"tracks a middle value", BargeDeferSamples, 3 * time.Millisecond, 3 * time.Millisecond},
	}
	for _, s := range steps {
		observe(s.n, s.d)
		if got := wt.DeferLimit(); got != s.want {
			t.Fatalf("%s: DeferLimit = %v, want %v", s.name, got, s.want)
		}
	}
	wt.HoldHandoff()
	if n := wt.Handoffs(); n != 1 {
		t.Fatalf("Handoffs() = %d after HoldHandoff, want 1", n)
	}
	wt.HandoffDone()
	if n := wt.Handoffs(); n != 0 {
		t.Fatalf("Handoffs() = %d after HandoffDone, want 0", n)
	}
}
