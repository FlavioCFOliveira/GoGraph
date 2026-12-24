package mvcc

// txwait.go — waiting for a blocking transaction to end, in the paged engine
// (sprint 382, rmp #3426, catalogue need N43; gap analysis §13.1 step 5;
// storage format v1 §15.7 step 8; 3390 C4).
//
// # Responsibility and boundaries
//
// [WaitTable] is the successor of graph/lpg/txwait.go's txWaitTable, which the
// current engine keeps using unchanged (D16a). It owns: one entry per in-flight
// bounded transaction, keyed by txid, for exactly that transaction's lifetime;
// the FIFO queue of writers parked on each entry; the hand-off of a queue to
// its first live waiter when the transaction ends; and the bounded wait for a
// blocker that has no entry (an implicit transaction, an ABORTING rollback, a
// recovery loser), which it observes through the commit-status table. It does
// not own the claim ruling ([Claimant]), the decision to wait
// ([CommitStatus.MayWait]) or the attempt loop (the engine).
//
// # Semantics carried over unchanged (graph/lpg/txwait.go, rmp #2965 round 5)
//
//   - A writer waits only after its own attempt has ended, so it holds no
//     claim, no latch and no lock while parked. The transaction it waits for
//     never waits for a waiter: it is bounded (it runs no caller code) or it is
//     a rollback, and both wait only for their own I/O and lower commits.
//     Hence no deadlock, and no wait-for graph or detector (PostgreSQL needs
//     DeadLockCheck because its waiters sleep holding locks).
//   - FIFO: a waiter enqueues under the shard lock only while the entry
//     exists; [WaitTable.Leave] removes the entry under the same lock before it
//     wakes anyone, so there is no lost wakeup, and wakes the FIRST live waiter
//     only, handing it every waiter queued behind it. That waiter enters its
//     next bounded attempt with the queue it inherited ([WaitTable.Enter]) or
//     hands it on ([WaitTable.HandOff]) once its one-operation attempt ends.
//   - A fresh writer defers to a writer holding a hand-off token — one a
//     hand-off woke, or one refused by a version committed after its
//     snapshot — for at most the adaptive defer limit
//     ([WaitTable.YieldToHandoffs], [MinBargeDefer]..[MaxBargeDefer], task
//     3553), so that writer takes its claims first. With the old fixed
//     200 µs, an attempt slower than that (about 4 ms at the median under
//     the race detector, rmp 3553 FINDING 5952) lost to the newcomers again.
//   - A woken waiter keeps its place (task 3550): when its attempt is refused
//     again — a newcomer that outlasted the deferral committed first, or
//     claimed first and is in flight — it does not hand its queue on. Its
//     attempt's entry is taken back with the queue ([WaitTable.Take]); it
//     re-runs at once against a committed refusal, keeping its hand-off
//     token, or waits for an in-flight one at the head of that writer's
//     queue ([WaitTable.WaitAhead]), and enters its next attempt with every
//     waiter it held ([WaitQueue.Concat]). Without it, a writer woken by the
//     FIFO lost to every barging newcomer and went to the back, and could
//     lose for its whole wait budget (task 3550, rmp 3532 FINDINGs 5907, 5913).
//   - Every wait is bounded by the writer's deadline and by its context; a
//     timed-out wait reports no retry and the caller returns its refusal, a
//     cancelled one returns the context's error.
//   - Released on every exit: the holder calls Leave after its commit-status
//     entry is published — COMMITTED by [CommitStatus.Commit] and the frontier
//     by [Clock.PublishCommit], or ABORTED by [CommitStatus.Abort] — on every
//     path, panic included (a deferred call registered before its first write).
//   - Bounded memory: one entry per in-flight bounded transaction and one
//     record per parked goroutine, both freed when they end.
//
// # What is new
//
// In the current engine a blocker without an entry was waited out by
// re-running the whole attempt after a backoff. Here the stamp's state is
// readable in the commit-status table, so a writer blocked by such a
// transaction waits for that state to change — a bounded spin of yields, then
// sleeps doubling from [pollMinSleep] to [pollMaxSleep] (3390 C4,
// spin-then-park) — and re-runs its attempt only once the blocker has ended.
// The outcome is the one today's loop reaches: retry once the blocker ends,
// refusal at the deadline. An explicit transaction still ACTIVE has no entry
// and is never waited for (MayWait is false for it, and Wait reports no retry
// at once).
//
// # Prior art (structure only, never code)
//
// PostgreSQL XactLockTableWait (src/backend/storage/lmgr/lmgr.c) waits on the
// writer's transaction and heap_acquire_tuplock (src/backend/access/heap/
// heapam.c) orders the waiters of one tuple; GoGraph queues on the transaction
// and hands the queue to the next owner. Read at postgres/postgres commit
// 50d6e533e4d9a0f70d798c534254007c83c0d428, as recorded in
// graph/lpg/txwait.go.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// DefaultWaitBudget bounds how long one writer keeps waiting out blockers
// and re-running before it gives up with an error wrapping
// [ErrWaitBudgetExceeded] and its last refusal; [WaitTable.Wait] applies it
// to a zero deadline. It is the current engine's direct-write budget
// (graph/lpg directWaitBudget, measured there).
const DefaultWaitBudget = time.Second

// ErrWaitBudgetExceeded reports a writer that kept being refused by other
// writers of the same objects for its whole wait budget ([DefaultWaitBudget]):
// the store is saturated on those objects (task 3550). The error wraps the
// last refusal, so errors.Is(err, [ErrSerializationConflict]) also holds and
// errors.As recovers its [Conflict]. Nothing of the refused attempts was
// committed; the caller may run its operation again later.
var ErrWaitBudgetExceeded = errors.New("mvcc: wait budget exceeded: the writer kept being refused by concurrent writers")

// MinBargeDefer and MaxBargeDefer bound how long a fresh writer defers to
// writers holding a hand-off token ([WaitTable.YieldToHandoffs]). Between
// them the limit adapts (task 3553): it is the [BargeDeferPercentile]th
// percentile of the last [BargeDeferSamples] durations of attempts run while
// holding a token ([WaitTable.ObserveHandoff]), so newcomers defer for about
// as long as a protected attempt takes on this machine and load — 200 µs
// with no measurement or fast attempts, up to 50 ms when attempts are slow
// (the race detector, CPU saturation). The cap bounds what a newcomer pays
// behind one slow attempt. It is a priority hint, not an exclusion.
const (
	MinBargeDefer = 200 * time.Microsecond
	MaxBargeDefer = 50 * time.Millisecond
	// BargeDeferPercentile is the percentile of the observed protected
	// attempt durations the adaptive defer limit follows.
	BargeDeferPercentile = 95
	// BargeDeferSamples is how many of the most recent observations the
	// percentile is taken over: older ones age out, so the limit falls back
	// as attempts get faster.
	BargeDeferSamples = 64
)

const (
	// waitShards is the shard count of [WaitTable]: a power of two, so the
	// shard is a mask of the txid key.
	waitShards = 64
	// pollSpins is how many yields a writer spends re-reading a blocker's state
	// before it sleeps.
	pollSpins = 4
	// pollMinSleep and pollMaxSleep bound the sleeps between re-reads of a
	// blocker without an entry; the cap is the current engine's backoff cap
	// (graph/lpg directBackoff, 256 µs, measured there).
	pollMinSleep = time.Microsecond
	pollMaxSleep = 256 * time.Microsecond
)

const (
	waiterWaiting uint32 = iota
	waiterWoken
	waiterAbandoned
)

// txWaiter is one goroutine parked on a transaction's end.
type txWaiter struct {
	// ch receives exactly one wake, from the hand-off that chose this waiter.
	ch chan struct{}
	// state is waiterWaiting until a hand-off claims the waiter (waiterWoken)
	// or the waiter gives up (waiterAbandoned); exactly one of the two wins.
	state atomic.Uint32
	// next links the FIFO queue; written only under the owning shard lock or
	// by the single goroutine that holds a detached queue.
	next *txWaiter
	// inherit is the queue handed over with the wake; written by the waker
	// before the send on ch, read by this waiter after the receive.
	inherit WaitQueue
}

// WaitQueue is a FIFO queue of parked writers handed from a transaction that
// ended to the waiter it woke. The zero value is empty.
//
// A WaitQueue is owned by one goroutine at a time — the one it was handed to
// — and is not safe for concurrent use; it is consumed exactly once, by
// [WaitTable.Enter] or [WaitTable.HandOff].
type WaitQueue struct{ head, tail *txWaiter }

// Empty reports whether q holds no waiter.
func (q WaitQueue) Empty() bool { return q.head == nil }

// Concat returns q followed by r, as one queue owned by the caller. q and r
// are consumed: neither may be used afterwards.
func (q WaitQueue) Concat(r WaitQueue) WaitQueue {
	switch {
	case q.head == nil:
		return r
	case r.head == nil:
		return q
	}
	q.tail.next = r.head
	return WaitQueue{head: q.head, tail: r.tail}
}

// pushFront puts w at the head of the queue.
func (q *WaitQueue) pushFront(w *txWaiter) {
	w.next = q.head
	q.head = w
	if q.tail == nil {
		q.tail = w
	}
}

// push appends w to the queue.
func (q *WaitQueue) push(w *txWaiter) {
	if q.tail == nil {
		q.head, q.tail = w, w
		return
	}
	q.tail.next = w
	q.tail = w
}

// waitShard is one shard of [WaitTable]; the pad makes the stride 64 bytes.
type waitShard struct {
	mu sync.Mutex
	m  map[uint64]WaitQueue
	_  [64 - unsafe.Sizeof(sync.Mutex{}) - unsafe.Sizeof(map[uint64]WaitQueue(nil))]byte
}

// WaitTable holds one entry per in-flight bounded transaction and the queue of
// writers waiting for it to end (see the file comment).
//
// WaitTable is safe for concurrent use by any number of goroutines. Its zero
// value is ready to use; it must not be copied after first use. Its memory is
// bounded by the in-flight bounded transactions and the parked writers.
type WaitTable struct {
	shards [waitShards]waitShard
	// handoffs counts the hand-off tokens held — waiters woken that have not
	// yet run the attempt they were woken for, and writers keeping their
	// place after a refusal ([WaitTable.HoldHandoff]); while it is non-zero
	// fresh writers defer.
	handoffs atomic.Int64
	// deferNS is the current defer limit in nanoseconds (0: MinBargeDefer);
	// one atomic load on every fresh writer's path.
	deferNS atomic.Int64
	// samples is the ring of the last protected-attempt durations, guarded by
	// sampleMu (ObserveHandoff only).
	sampleMu sync.Mutex
	samples  [BargeDeferSamples]int64
	nsamples int
	next     int
}

func (t *WaitTable) shard(key uint64) *waitShard {
	return &t.shards[key&(waitShards-1)]
}

// YieldToHandoffs defers a fresh writer — one that has not been refused —
// while a hand-off token is held, for at most [WaitTable.DeferLimit], so the
// writer holding it takes its claims first. One atomic load when no token is
// held.
func (t *WaitTable) YieldToHandoffs() {
	if t.handoffs.Load() == 0 {
		return
	}
	deadline := time.Now().Add(t.DeferLimit())
	for t.handoffs.Load() > 0 && time.Now().Before(deadline) {
		runtime.Gosched()
	}
}

// Handoffs returns the number of hand-off tokens owed now: waiters woken
// with a hand-off whose next attempt has not yet run. A token never retired
// makes every later bounded attempt yield for [WaitTable.DeferLimit]; the count
// is exported for observability and tests. Safe for concurrent use.
func (t *WaitTable) Handoffs() int64 { return t.handoffs.Load() }

// DeferLimit returns how long a fresh writer currently defers to a held
// hand-off token: the adaptive limit of [MinBargeDefer]. Safe for concurrent
// use; one atomic load.
func (t *WaitTable) DeferLimit() time.Duration {
	if ns := t.deferNS.Load(); ns > 0 {
		return time.Duration(ns)
	}
	return MinBargeDefer
}

// ObserveHandoff records d, the duration of one attempt run while holding a
// hand-off token, and recomputes the defer limit: the
// [BargeDeferPercentile]th percentile of the last [BargeDeferSamples]
// observations, clamped to [MinBargeDefer, MaxBargeDefer] (task 3553). It
// runs once per protected attempt, off the fresh writers' path. Safe for
// concurrent use.
func (t *WaitTable) ObserveHandoff(d time.Duration) {
	var sorted [BargeDeferSamples]int64
	t.sampleMu.Lock()
	t.samples[t.next] = int64(d)
	t.next = (t.next + 1) % BargeDeferSamples
	if t.nsamples < BargeDeferSamples {
		t.nsamples++
	}
	n := t.nsamples
	copy(sorted[:n], t.samples[:n])
	t.sampleMu.Unlock()
	s := sorted[:n]
	slices.Sort(s)
	p := s[(n*BargeDeferPercentile+99)/100-1] // nearest-rank percentile
	t.deferNS.Store(min(max(p, int64(MinBargeDefer)), int64(MaxBargeDefer)))
}

// HoldHandoff takes a hand-off token for a writer that keeps its place
// without having been woken: one refused by a version committed after its
// snapshot, which re-runs at once (task 3553). Fresh writers defer to it as
// to a woken waiter; it owes one [WaitTable.HandoffDone].
func (t *WaitTable) HoldHandoff() { t.handoffs.Add(1) }

// HandoffDone retires the hand-off token a woken waiter owes once its next
// attempt has run (its claims are taken, or it was refused), on every path.
func (t *WaitTable) HandoffDone() { t.handoffs.Add(-1) }

// Enter records the bounded transaction txID as in flight, carrying the queue
// its owner inherited. It must run before the transaction's first stamp
// reaches a page, and be paired with exactly one [WaitTable.Leave].
func (t *WaitTable) Enter(txID uint64, inherited WaitQueue) {
	key := txKey(txID)
	sh := t.shard(key)
	sh.mu.Lock()
	if sh.m == nil {
		sh.m = make(map[uint64]WaitQueue, 8)
	}
	sh.m[key] = inherited
	sh.mu.Unlock()
}

// Leave removes txID and wakes the first live waiter of its queue, handing it
// the rest. It runs on every exit of the transaction, after its commit-status
// entry is published COMMITTED (and the frontier with [Clock.PublishCommit])
// or ABORTED.
func (t *WaitTable) Leave(txID uint64) {
	key := txKey(txID)
	sh := t.shard(key)
	sh.mu.Lock()
	q := sh.m[key]
	delete(sh.m, key)
	sh.mu.Unlock()
	t.HandOff(q)
}

// Take removes txID's entry, as [WaitTable.Leave] does, but wakes no waiter:
// it returns the entry's queue to the caller, which owns it from then on and
// enters its next bounded attempt with it or hands it on. A writer woken by a
// hand-off whose attempt was refused takes its queue back this way, to keep
// its place ahead of the writers behind it (task 3550). It runs after the
// attempt's commit-status entry is published ABORTED, as Leave does; an
// absent entry yields an empty queue.
func (t *WaitTable) Take(txID uint64) WaitQueue {
	key := txKey(txID)
	sh := t.shard(key)
	sh.mu.Lock()
	q := sh.m[key]
	delete(sh.m, key)
	sh.mu.Unlock()
	return q
}

// HandOff wakes the first waiter of q that has not given up and hands it the
// waiters behind it; abandoned waiters are dropped. The woken waiter owes one
// [WaitTable.HandoffDone]. A writer that inherited q and will not enter a
// bounded attempt with it calls HandOff as soon as its own attempt has ended.
func (t *WaitTable) HandOff(q WaitQueue) {
	for w := q.head; w != nil; {
		next := w.next
		w.next = nil
		if w.state.CompareAndSwap(waiterWaiting, waiterWoken) {
			t.handoffs.Add(1)
			if next == nil {
				w.inherit = WaitQueue{}
			} else {
				w.inherit = WaitQueue{head: next, tail: q.tail}
			}
			w.ch <- struct{}{}
			return
		}
		w = next
	}
}

// Wait blocks the caller until the transaction head ([Conflict.HeadTS] of the
// refusal) ends, deadline passes, or ctx is done; a zero deadline means
// [DefaultWaitBudget] from now. The caller must hold no claim, latch or lock:
// its refused attempt has ended.
//
// It reports retry — true when head ended, or had already ended, so the
// caller runs its attempt again — the queue the caller inherited, which it
// must enter with its next bounded attempt or hand on with
// [WaitTable.HandOff], and woken, true when a hand-off woke it, in which case
// it owes one [WaitTable.HandoffDone] once its next attempt has run.
//
//   - head has an entry: the caller parks on its FIFO queue.
//   - head has no entry and is ACTIVE as an implicit or bounded transaction,
//     or is ABORTING: the caller re-reads its state in status, spinning
//     briefly and then sleeping with a doubling backoff, until it ends.
//   - head is an explicit transaction still ACTIVE: no retry, at once.
//   - head is committed, forgotten, aborted, [AbortedTS] or a commit
//     timestamp: retry, at once. A version being withdrawn ([AbortedTS]) is
//     re-tested by the next attempt, which the caller paces with
//     [WaitTable.Backoff].
//
// A deadline that passes reports no retry and no error. When ctx is done
// first Wait returns ctx's error and owes nothing: if a hand-off chose the
// caller at the same moment it retires that token and hands the inherited
// queue on itself. A stamp naming a txid never minted returns an error
// wrapping [ErrInvalidStamp].
func (t *WaitTable) Wait(ctx context.Context, status *CommitStatus, head uint64, deadline time.Time) (inherited WaitQueue, retry, woken bool, err error) {
	return t.wait(ctx, status, head, deadline, false)
}

// WaitAhead is [WaitTable.Wait] for a writer that holds its place ahead of
// a queue — one woken by a hand-off whose attempt was refused by an
// in-flight writer (task 3550): it parks at the HEAD of head's queue rather
// than at its tail, so it is the next writer head's end wakes.
func (t *WaitTable) WaitAhead(ctx context.Context, status *CommitStatus, head uint64, deadline time.Time) (inherited WaitQueue, retry, woken bool, err error) {
	return t.wait(ctx, status, head, deadline, true)
}

// wait is [WaitTable.Wait] (ahead false) and [WaitTable.WaitAhead].
func (t *WaitTable) wait(ctx context.Context, status *CommitStatus, head uint64, deadline time.Time, ahead bool) (inherited WaitQueue, retry, woken bool, err error) {
	if err := ctx.Err(); err != nil {
		return WaitQueue{}, false, false, err
	}
	if head < TxIDBase || head == AbortedTS {
		return WaitQueue{}, true, false, nil
	}
	if deadline.IsZero() {
		deadline = time.Now().Add(DefaultWaitBudget)
	}
	key := txKey(head)
	sh := t.shard(key)
	sh.mu.Lock()
	q, inFlight := sh.m[key]
	if !inFlight {
		sh.mu.Unlock()
		retry, err := t.poll(ctx, status, head, deadline)
		return WaitQueue{}, retry, false, err
	}
	w := &txWaiter{ch: make(chan struct{}, 1)}
	if ahead {
		q.pushFront(w)
	} else {
		q.push(w)
	}
	sh.m[key] = q
	sh.mu.Unlock()
	return t.park(ctx, w, deadline)
}

// abandon withdraws w, which its goroutine no longer waits on: a panic of the
// context or of the metrics backend. A hand-off that chose w already is passed
// on, so that no waiter behind it is stranded (rmp #3969).
func (t *WaitTable) abandon(w *txWaiter) {
	if w.state.CompareAndSwap(waiterWaiting, waiterAbandoned) {
		return
	}
	<-w.ch
	t.HandoffDone()
	t.HandOff(w.inherit)
}

// parkDone counts the wait of the queued w and returns ctx's Done channel. Both
// calls run code of the host: a panic of either abandons w and goes on.
func (t *WaitTable) parkDone(ctx context.Context, w *txWaiter) <-chan struct{} {
	returned := false
	defer func() {
		if !returned {
			t.abandon(w)
		}
	}()
	metrics.IncCounter("lpg.mvcc.commit_waits", 1)
	done := ctx.Done()
	returned = true
	return done
}

// park waits for w's wake, deadline or ctx (see [WaitTable.Wait]).
func (t *WaitTable) park(ctx context.Context, w *txWaiter, deadline time.Time) (WaitQueue, bool, bool, error) {
	d := time.Until(deadline)
	if d <= 0 {
		d = time.Nanosecond
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	done := t.parkDone(ctx, w)
	cancelled := false
	select {
	case <-w.ch:
		return w.inherit, true, true, nil
	case <-timer.C:
	case <-done:
		cancelled = true
	}
	if w.state.CompareAndSwap(waiterWaiting, waiterAbandoned) {
		if cancelled {
			metrics.IncCounter("lpg.mvcc.commit_wait_cancels", 1)
			return WaitQueue{}, false, false, ctx.Err()
		}
		metrics.IncCounter("lpg.mvcc.commit_wait_timeouts", 1)
		return WaitQueue{}, false, false, nil
	}
	// A hand-off chose this waiter as the timer fired or ctx finished; its
	// send is imminent. Take it and the queue that came with it — dropping the
	// queue would strand every waiter behind this one until its deadline.
	<-w.ch
	if cancelled {
		t.HandoffDone()
		t.HandOff(w.inherit)
		metrics.IncCounter("lpg.mvcc.commit_wait_cancels", 1)
		return WaitQueue{}, false, false, ctx.Err()
	}
	return w.inherit, true, true, nil
}

// poll waits for a blocker without an entry by re-reading its commit-status
// state (see [WaitTable.Wait]). It reports retry once the blocker has ended.
func (t *WaitTable) poll(ctx context.Context, status *CommitStatus, head uint64, deadline time.Time) (bool, error) {
	counted := false
	var timer *time.Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	sleep := pollMinSleep
	for i := 0; ; i++ {
		switch st, _ := status.Resolve(head); st {
		case StatusActive:
			if !IsImplicitTx(head) && !IsBoundedTx(head) {
				return false, nil // explicit: refused at once, never parked
			}
		case StatusAborting:
		case StatusInvalid:
			return false, fmt.Errorf("%w: %#x", ErrInvalidStamp, head)
		default:
			return true, nil
		}
		if !counted {
			counted = true
			metrics.IncCounter("lpg.mvcc.commit_waits", 1)
		}
		now := time.Now()
		if !now.Before(deadline) {
			metrics.IncCounter("lpg.mvcc.commit_wait_timeouts", 1)
			return false, nil
		}
		if i < pollSpins {
			runtime.Gosched()
			if err := ctx.Err(); err != nil {
				metrics.IncCounter("lpg.mvcc.commit_wait_cancels", 1)
				return false, err
			}
			continue
		}
		d := min(sleep, deadline.Sub(now))
		if timer == nil {
			timer = time.NewTimer(d)
		} else {
			timer.Reset(d)
		}
		select {
		case <-ctx.Done():
			metrics.IncCounter("lpg.mvcc.commit_wait_cancels", 1)
			return false, ctx.Err()
		case <-timer.C:
		}
		sleep = min(2*sleep, pollMaxSleep)
	}
}

// Backoff paces attempt+1 of a writer whose refusal it may wait out but that
// has nothing to wait on ([AbortedTS]: a version being withdrawn): a yield for
// the first four attempts, then a sleep doubling from 1 µs to at most 256 µs —
// the current engine's directBackoff, measured there. It returns ctx's error
// when ctx finishes first.
func (t *WaitTable) Backoff(ctx context.Context, attempt int) error {
	if attempt < 4 {
		runtime.Gosched()
		return ctx.Err()
	}
	timer := time.NewTimer(pollMinSleep << min(attempt-4, 8))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
