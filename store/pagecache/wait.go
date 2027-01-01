package pagecache

import (
	"context"
	"sync"
	"unsafe"
)

// waitShards is the number of shards of the wait table, a power of two. A frame
// parks on shard f & (waitShards-1); the shard mutex is taken only on the park
// and wake slow paths, never by an uncontended latch operation.
const waitShards = 256

// waitTableBytes is the fixed RAM of one wait table, charged with the frame
// metadata.
const waitTableBytes = int64(waitShards) * int64(unsafe.Sizeof(waitShard{}))

// waitMode is what a parked goroutine waits for.
type waitMode uint8

const (
	waitShared    waitMode = iota // the shared latch
	waitExclusive                 // the exclusive latch (sets X_PENDING)
	waitUnlocked                  // the exclusive latch to be released
)

// blocked reports whether a goroutine waiting in mode m must still wait on the
// state word s.
func (m waitMode) blocked(s uint64) bool {
	switch m {
	case waitShared:
		return sharedBlocked(s)
	case waitExclusive:
		return exclusiveBlocked(s)
	default:
		return s&bitX != 0
	}
}

// waiter is one parked goroutine. ready has a buffer of one: a waker removes the
// waiter from its shard's queue and sends one token under the shard mutex, so
// the send never blocks and a waiter that was removed always finds its token.
type waiter struct {
	frame      uint32
	mode       waitMode
	ready      chan struct{}
	prev, next *waiter
}

// waitShard is one FIFO queue of parked goroutines, padded so neighbouring
// shards do not share a cache line (128 bytes covers the Apple M4 line, the
// largest measured in 3390 FINDING 4214).
type waitShard struct {
	mu         sync.Mutex
	head, tail *waiter // guarded by mu
	_          [128 - unsafe.Sizeof(sync.Mutex{}) - 2*unsafe.Sizeof((*waiter)(nil))]byte
}

// waitTable is the sharded wait table of a FrameTable (3390 C4). Waiter records
// are recycled through pool, so a park allocates nothing once warm.
type waitTable struct {
	shards [waitShards]waitShard
	pool   sync.Pool
}

func (wt *waitTable) init() {
	wt.pool.New = func() any { return &waiter{ready: make(chan struct{}, 1)} }
}

func (wt *waitTable) get(f uint32, m waitMode) *waiter {
	w, ok := wt.pool.Get().(*waiter)
	if !ok {
		w = &waiter{ready: make(chan struct{}, 1)}
	}
	w.frame, w.mode = f, m
	return w
}

// put recycles w. w is unlinked and its token, if any, has been consumed.
func (wt *waitTable) put(w *waiter) {
	w.prev, w.next = nil, nil
	wt.pool.Put(w)
}

func (sh *waitShard) pushLocked(w *waiter) {
	w.prev, w.next = sh.tail, nil
	if sh.tail != nil {
		sh.tail.next = w
	} else {
		sh.head = w
	}
	sh.tail = w
}

func (sh *waitShard) unlinkLocked(w *waiter) {
	if w.prev != nil {
		w.prev.next = w.next
	} else {
		sh.head = w.next
	}
	if w.next != nil {
		w.next.prev = w.prev
	} else {
		sh.tail = w.prev
	}
	w.prev, w.next = nil, nil
}

// removeLocked unlinks w if it is still queued and reports whether it was.
func (sh *waitShard) removeLocked(w *waiter) bool {
	for q := sh.head; q != nil; q = q.next {
		if q == w {
			sh.unlinkLocked(w)
			return true
		}
	}
	return false
}

// wakeAll wakes every goroutine parked on frame f, in FIFO order. Each re-checks
// the state word and parks again if it must still wait.
func (wt *waitTable) wakeAll(f uint32) {
	sh := &wt.shards[f&(waitShards-1)]
	sh.mu.Lock()
	for q := sh.head; q != nil; {
		next := q.next
		if q.frame == f {
			sh.unlinkLocked(q)
			q.ready <- struct{}{}
		}
		q = next
	}
	sh.mu.Unlock()
}

// park blocks the caller until frame f's state may let mode m proceed, or ctx
// ends. It returns nil to make the caller retry its CAS (a wake-up is a hint,
// never a grant) and ctx's error otherwise. With want other than anyBinding it
// returns errRebound, without parking, once f stops holding want
// ([FrameTable.Holds]); [FrameTable.Bind] wakes parked waiters so they see a
// rebinding.
//
// Lost wake-ups are excluded by ordering: under the shard mutex the waiter sets
// WAITERS (and X_PENDING for a writer) with a CAS on a state that still blocks
// it, then enqueues. A releaser changes the state with its own CAS first and,
// if that CAS saw WAITERS, wakes under the same mutex. Either the waiter's CAS
// sees the release and it does not park, or the releaser's CAS sees WAITERS and
// finds the waiter queued.
func (t *FrameTable) park(ctx context.Context, f uint32, m waitMode, want Binding) error {
	word := &t.state[f]
	sh := &t.waits.shards[f&(waitShards-1)]
	if err := ctx.Err(); err != nil {
		// A writer woken earlier may have left its X_PENDING set; giving up
		// must not strand shared acquirers behind it.
		if m == waitExclusive {
			sh.mu.Lock()
			t.dropPendingLocked(sh, f)
			sh.mu.Unlock()
		}
		return err
	}
	set := bitWaiters
	if m == waitExclusive {
		set |= bitXPending
	}
	// Taken before the waiter is queued: Done is the caller's code, and a panic
	// in it must not leave a waiter behind (rmp #3969).
	done := ctx.Done()
	w := t.waits.get(f, m)

	sh.mu.Lock()
	for {
		s := word.Load()
		if !m.blocked(s) {
			sh.mu.Unlock()
			t.waits.put(w)
			return nil
		}
		if s&set == set || word.CompareAndSwap(s, s|set) {
			break
		}
	}
	// WAITERS is set: a Bind after this check finds it and wakes the queue,
	// which this waiter joins before it releases the shard mutex.
	if want != anyBinding && !t.Holds(f, want) {
		if m == waitExclusive {
			t.dropPendingLocked(sh, f)
		}
		sh.mu.Unlock()
		t.waits.put(w)
		return errRebound
	}
	sh.pushLocked(w)
	sh.mu.Unlock()

	select {
	case <-w.ready:
		t.waits.put(w)
		return nil
	case <-done:
	}

	sh.mu.Lock()
	if !sh.removeLocked(w) {
		// Woken between ctx.Done and the lock: the token is in the buffer.
		<-w.ready
	}
	if m == waitExclusive {
		t.dropPendingLocked(sh, f)
	}
	sh.mu.Unlock()
	t.waits.put(w)
	return ctx.Err()
}

// dropPendingLocked runs, under the shard mutex, when an exclusive waiter of
// frame f gives up. If no other exclusive waiter of f remains, X_PENDING (and
// WAITERS) are cleared and every waiter of f is woken: shared acquirers held
// back only by X_PENDING would otherwise wait for a release that may never come.
func (t *FrameTable) dropPendingLocked(sh *waitShard, f uint32) {
	for q := sh.head; q != nil; q = q.next {
		if q.frame == f && q.mode == waitExclusive {
			return
		}
	}
	word := &t.state[f]
	for {
		s := word.Load()
		if s&(bitXPending|bitWaiters) == 0 {
			break
		}
		if word.CompareAndSwap(s, s&^(bitXPending|bitWaiters)) {
			break
		}
	}
	for q := sh.head; q != nil; {
		next := q.next
		if q.frame == f {
			sh.unlinkLocked(q)
			q.ready <- struct{}{}
		}
		q = next
	}
}
