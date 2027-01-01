package mvcc

// await.go — waiting for the visible frontier to reach a known instant (rmp #2328).
//
// # The problem this exists for, measured
//
// The frontier is CONTIGUOUS: a commit at ts=100 stays invisible while any earlier
// allocated timestamp is still in flight. So a transaction that commits at 100 and
// returns success to its caller has NOT necessarily made 100 visible, and the
// caller's next snapshot can start below its own commit. Two symptoms were measured
// at the sprint-334 head, with 12 writers on DISJOINT keys — no contention by
// construction:
//
//   - 9 of 660 read-backs after an acknowledged commit did not see it;
//   - 6 of 6 write-write conflicts had a start timestamp strictly below the
//     committing goroutine's OWN previous commit timestamp. Zero conflicts at 1, 2
//     and 4 writers; 3 at 8; 25 at 12. That rate tracks the number of concurrent
//     writers, which is the frontier-lag signature, not a per-object contention one.
//
// # Where the wait goes
//
// PostgreSQL and Memgraph both make a commit visible BEFORE Commit returns —
// ProcArrayEndTransaction runs inside CommitTransaction, and Memgraph marks the
// transaction committed under the engine lock before returning. So does this engine:
// every commit is acknowledged only once [Clock.AwaitVisible] has returned for it
// (graph/lpg/paged: Tx.CommitTS and Graph.UpdateTS). The committer has ended its
// transaction by then and holds nothing. So a snapshot begun after an acknowledgement
// holds that commit, whoever begins it, and a reader never waits.
//
// It was not always so. rmp #2328 put the wait on the session that had committed, for its
// next snapshot, because a committer that waits for every EARLIER commit in flight can
// form a convoy (rmp #2302, #2193). Automatic writes wait since sprint decision D577, and
// explicit transactions since rmp #4148: a DELETE over another connection had missed what
// its client had been told is committed. Nobody holds a lock while waiting, and the
// commits waited for are those of the fsync under way, so the cost is at most about one
// more fsync of a group.
//
//   - the snapshot is still taken at a contiguous frontier point, so it can never
//     observe a state no serial order produced — which a snapshot pinned ABOVE the
//     frontier could.
//
// # The mechanism costs nothing when nobody is waiting (rmp #4226)
//
// The waiters are in a heap, the lowest floor first, and [visibleWaiters.lowest] holds that
// floor. A publication reads it after it has moved the frontier, and goes on when the frontier
// has not come to it: it takes no lock, allocates nothing and wakes nobody. Otherwise it wakes
// the waiters whose floor the frontier has reached, each once, and nobody else. So a commit that
// nobody waits for pays one atomic load.
//
// It was a channel that each publication closed and replaced while anybody waited: 0.6 of the
// commits of 8 writers did so for 0.15 waits.
//
// # No wake-up is lost
//
// A waiter puts its floor into the heap and THEN reads the frontier; a publication moves the
// frontier and THEN reads lowest. Go's atomics are sequentially consistent, so at least one of the
// two sees the other. When the waiter sees the frontier at its floor it leaves by itself. Otherwise
// the publication that brings the frontier to its floor reads lowest after the waiter
// stored it. lowest changes only under the mutex, together with the heap, and is never above the floor
// of a waiter in it; so that publication, or another that is at the mutex before it, takes the waiter
// out and sends to its channel. The channel has room for one word and a waiter is taken out once: the
// send never blocks.

import (
	"container/heap"
	"context"
	"runtime"
	"sync"
	"sync/atomic"
)

// visibleWaiter is one caller of [Clock.AwaitVisible] that waits.
type visibleWaiter struct {
	floor uint64
	at    int // its place in the heap, -1 once it has been taken out
	woken chan struct{}
}

// waiterHeap is a heap of waiters, the lowest floor first. It implements heap.Interface.
type waiterHeap []*visibleWaiter

func (h waiterHeap) Len() int           { return len(h) }
func (h waiterHeap) Less(i, j int) bool { return h[i].floor < h[j].floor }
func (h waiterHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].at, h[j].at = i, j
}

// Push implements heap.Interface.
func (h *waiterHeap) Push(x any) {
	w, _ := x.(*visibleWaiter) // only waiters are pushed
	w.at = len(*h)
	*h = append(*h, w)
}

// Pop implements heap.Interface.
func (h *waiterHeap) Pop() any {
	old := *h
	w := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	w.at = -1
	return w
}

// visibleWaiters are the callers that wait for the frontier. The zero value is ready to use. The
// number of entries is that of the callers blocked at once.
type visibleWaiters struct {
	// lowest is the lowest floor in heap, 0 when it is empty: no floor is 0.
	lowest atomic.Uint64
	n      atomic.Int64 // len(heap), for [Clock.AwaitingVisible]
	mu     sync.Mutex
	heap   waiterHeap // guarded by mu
	woken  uint64     // guarded by mu: the waiters woken so far
	pool   sync.Pool  // *visibleWaiter, taken out of the heap and with an empty channel
}

// changed brings lowest and n in line with the heap. The caller holds mu.
func (v *visibleWaiters) changed() {
	low := uint64(0)
	if len(v.heap) > 0 {
		low = v.heap[0].floor
	}
	v.lowest.Store(low)
	v.n.Store(int64(len(v.heap)))
}

// add puts a waiter for floor into the heap.
func (v *visibleWaiters) add(floor uint64) *visibleWaiter {
	w, ok := v.pool.Get().(*visibleWaiter)
	if !ok {
		w = &visibleWaiter{woken: make(chan struct{}, 1)}
	}
	w.floor = floor
	v.mu.Lock()
	defer v.mu.Unlock()
	heap.Push(&v.heap, w)
	v.changed()
	return w
}

// remove ends the wait of w, which nobody waits on any more: it takes w out of the heap, unless a
// publication has done so, and then takes the word that the publication sent under the mutex.
func (v *visibleWaiters) remove(w *visibleWaiter) {
	v.mu.Lock()
	if w.at >= 0 {
		heap.Remove(&v.heap, w.at)
		v.changed()
	} else {
		<-w.woken
	}
	v.mu.Unlock()
	v.pool.Put(w)
}

// reached wakes the waiters whose floor is at or below the frontier f.
func (v *visibleWaiters) reached(f uint64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	for len(v.heap) > 0 && v.heap[0].floor <= f {
		w, _ := heap.Pop(&v.heap).(*visibleWaiter) // only waiters are in the heap
		v.woken++
		w.woken <- struct{}{} // never blocks: the channel is empty and has room for one
	}
	v.changed()
}

// wakeVisible wakes the waiters whose commits have become visible. A publication calls it after it
// has moved the frontier.
func (c *Clock) wakeVisible() {
	if low := c.waiting.lowest.Load(); low != 0 {
		if f := c.visible.Load(); f >= low {
			c.waiting.reached(f)
		}
	}
}

// AwaitVisible blocks until every commit at or below floor is visible — that is,
// until [Clock.ReadTS] would return floor or more — or until ctx finishes.
//
// It returns nil once the frontier has reached floor, and ctx's error otherwise. A
// floor of zero, or one the frontier has already passed, returns immediately without
// registering anything.
//
// # It is bounded by the transactions it waits on, not by this call
//
// The frontier advances when the in-flight commits below floor finish, and each of
// those is a transaction that is either committing or aborting — both of which
// discharge their timestamp ([Clock.PublishCommitTS], [Clock.AbandonCommitTS]). So
// the wait terminates unless a transaction never discharges its timestamp at all,
// which is the permanent-frontier-stall condition that MVCCStats.InFlightCommits
// exists to report and that no path in the module is allowed to create. A caller
// that cannot tolerate an unbounded wait passes a ctx with a deadline, which is why
// this takes one.
//
// Safe for concurrent use.
func (c *Clock) AwaitVisible(ctx context.Context, floor uint64) error {
	// The fast path, and the one that decides whether this mechanism is affordable:
	// a session whose commit is already visible — every session on a graph with one
	// writer — pays a single atomic load and never registers.
	if floor == 0 || c.visible.Load() >= floor {
		return nil
	}
	done := ctx.Done() // the caller's code: before w is in the heap, should it panic
	w := c.waiting.add(floor)
	// In the heap first, then the frontier: see "No wake-up is lost" above.
	if c.visible.Load() >= floor {
		c.waiting.remove(w)
		return nil
	}
	select {
	case <-w.woken: // taken out of the heap by the publication that reached floor
		c.waiting.pool.Put(w)
		return nil
	case <-done:
		c.waiting.remove(w)
		return ctx.Err()
	}
}

// finishingLooks is how often [Clock.AwaitFinishing] looks at the frontier before it waits as
// [Clock.AwaitVisible] does: less than a microsecond, in which a commit that is running ends. With 8 writers 1 000 to
// 4 000 looks brought no more.
const finishingLooks = 500

// AwaitFinishing is [Clock.AwaitVisible] for a caller that knows that every commit below floor is already
// finishing: between its timestamp and its publication it waits for no device and for no other
// goroutine. That is so in an in-memory graph, which has no fsync (rmp #4250).
//
// Such a commit ends sooner than a waiter is entered in the heap: nine of ten waiters found the frontier at their floor
// as soon as they stood there, and had taken the mutex, which publications take too, for nothing. So the caller first
// looks at the frontier for a moment, on its own processor. It does not where there is one processor,
// since the commit it waits for could not run meanwhile. When the frontier does not come, because the owner of a commit has lost
// its processor, the caller sleeps like any other.
//
// Safe for concurrent use.
func (c *Clock) AwaitFinishing(ctx context.Context, floor uint64) error {
	if c.visible.Load() >= floor || c.comesSoon(floor, runtime.GOMAXPROCS(0)) {
		return nil
	}
	return c.AwaitVisible(ctx, floor)
}

// comesSoon looks at the frontier up to [finishingLooks] times, and reports whether it reached floor. With one
// processor it does not look.
func (c *Clock) comesSoon(floor uint64, procs int) bool {
	if procs == 1 {
		return false
	}
	for range finishingLooks {
		if c.visible.Load() >= floor {
			return true
		}
	}
	return false
}

// AwaitQuiescent blocks until no allocated commit timestamp remains unpublished —
// until [Clock.InFlightCommits] would report zero — or until ctx finishes.
//
// # What it is for: the durability/visibility boundary (rmp #2349)
//
// Committing is two steps, and this module deliberately does NOT hold one lock
// across both: a timestamp is allocated, the WAL record carrying it is fsynced, and
// only afterwards is the timestamp published. Between the fsync and the publish a
// transaction is DURABLE BUT INVISIBLE, and any observer that reads a durability
// position and a visibility position at that moment gets two numbers describing
// DIFFERENT sets of transactions.
//
// A checkpoint is exactly such an observer, and for it the disagreement is
// unrecoverable: it takes the durable WAL offset as the prefix its image folds, and
// the image itself at a visible instant. A transaction inside the window is below
// the offset and absent from the image, so truncating that prefix discards the only
// record of an acknowledged commit.
//
// This is the wait that closes the window, and it is PostgreSQL's answer to the same
// problem. A backend there raises DELAY_CHKPT_START before inserting its commit
// record and clears it after updating pg_xact (src/backend/access/transam/xact.c,
// commit b5978350, lines 1469-1471 and 1577-1582), and CreateCheckPoint spins until
// no backend is inside that window (src/backend/access/transam/xlog.c:7695-7712)
// before it moves on. Its own comment names the cause — "xact.c does commit record
// XLOG insertion and clog update as two separate steps protected by different
// locks, but again that seems best on grounds of minimizing lock contention"
// (xlog.c:7684-7687) — and states the trade-off it chose: "it seems better to make
// checkpoint take a bit longer than to hold off insertions longer than necessary".
// That is the trade-off taken here too, which is why the wait is on the OBSERVER
// and the commit path pays nothing.
//
// Memgraph reaches the same property by the other route, and the contrast is why it
// was not copied: InMemoryStorage::CreateTransaction loads the start timestamp and
// the last durable timestamp under ONE acquisition of engine_lock_
// (src/storage/v2/inmemory/storage.cpp:2833-2844, commit b3ac3cdc), so its snapshot
// reads a mutually consistent pair by construction. That works because its commit
// publishes durability and visibility under the same engine lock — which is the
// convoy rmp #2302 and rmp #2193 removed here to make writes scale.
//
// # Termination
//
// It terminates once allocation stops, since every allocated timestamp is discharged
// by [Clock.PublishCommitTS] or [Clock.AbandonCommitTS]. A caller that observes it
// while allocation continues may loop indefinitely by design — that is the caller's
// to bound, and it is why this takes a context. The intended caller holds an
// admission gate closed, so no new timestamp can be allocated while it waits.
//
// Safe for concurrent use.
func (c *Clock) AwaitQuiescent(ctx context.Context) error {
	for {
		// Read the allocation counter FIRST. Waiting for a floor read after the
		// frontier would let an allocation that lands between the two escape the
		// wait, which is the whole failure this closes.
		allocated := c.commit.Load()
		if c.visible.Load() >= allocated {
			return nil
		}
		if err := c.AwaitVisible(ctx, allocated); err != nil {
			return err
		}
	}
}

// AwaitingVisible reports how many callers are currently blocked in
// [Clock.AwaitVisible].
//
// It is the observable form of the cost this mechanism moves onto the read side: a
// value that is persistently non-zero says sessions are waiting on the frontier
// rather than reading, which is the condition an operator would otherwise have to
// infer from latency alone.
//
// Safe for concurrent use.
func (c *Clock) AwaitingVisible() int64 { return c.waiting.n.Load() }
