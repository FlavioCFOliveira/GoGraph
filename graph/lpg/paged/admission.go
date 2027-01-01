package paged

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// Write admission (task 3522, decisions D613, D617, D618).
//
// Every write transaction holds a slot of the graph's [admission] gate: a
// bounded transaction ([Graph.Update]) from before its Tx is taken, an
// explicit one ([Graph.Begin]) from its first write; both until they end. A
// read-only explicit transaction never takes one. So the write transactions
// alive at once — and the working memory of their statements (record
// buffers, cursors) — are bounded by [admissionLimit] whatever the number of
// writing goroutines.
const (
	// writerMemoryEstimate is the working memory one in-flight write
	// statement is assumed to hold: 256 KiB, the measured ≈235 KB per write
	// statement of the internal/largerthanram writer phase (task 3522
	// FINDING 5599: 62.6 MB live in 256 admitted Cypher write statements —
	// kernel node cursors of 72 KB, visibility node buffers, chain-store and
	// B-tree scratch) rounded up.
	writerMemoryEstimate int64 = 256 << 10
	// writerBudgetShareDiv sets the share of the shared memory budget
	// (memtrack.Budget.Shared) the in-flight write statements may hold:
	// 1/16. Measured on the same suite (32 MiB cache, 80 MiB budget, 48 MiB
	// shared, bound 144 MiB): 16 writers admitted kept the process footprint
	// at 132 MiB, 64 reached 186 MiB (TEST 5598). The share leaves the rest of
	// the shared budget, and the GC's headroom over the live heap, to query
	// memory, the WAL buffer and RAM metadata. 48 MiB / 16 / 256 KiB = 12.
	writerBudgetShareDiv = 16
)

// admissionLimit returns the number of write transactions admitted at once
// (D617): min(streams, max(1, shared/writerBudgetShareDiv/
// writerMemoryEstimate)), or streams when the store has no memory budget
// (shared == 0: tracking only).
func admissionLimit(streams int, shared int64) int {
	if shared <= 0 {
		return streams
	}
	n := shared / writerBudgetShareDiv / writerMemoryEstimate
	return int(min(int64(streams), max(1, n)))
}

// DefaultAdmissionWait is how long a writer waits for a slot of the write admission
// while no write transaction ends. The wait starts again whenever one ends, so writers
// that queue because the store is busy are served in their turn however long the queue
// is; only transactions that all stay open, such as those of silent clients, use the
// bound up. It is the bound of a Cypher statement's memory admission as well
// (cypher.EngineOptions.MemoryAdmissionWait).
const DefaultAdmissionWait = 5 * time.Second

// ErrNoWriteSlot is returned to a write transaction, or the first write of an explicit
// one, that found every slot of the write admission held and saw no write transaction
// end for [DefaultAdmissionWait]. Nothing was written. It is transient: a retry succeeds
// once one of the transactions that hold the slots ends.
var ErrNoWriteSlot = errors.New("paged: no write slot available: every slot is held by a write transaction that stays open")

// Metrics of the write-admission gate (task 3522), published by the store's
// metrics publisher ([Components.Publisher]) and once more by
// [Components.Close] after every transaction has ended, so that the in-use and
// waiting gauges read zero after Close:
//
//   - paged.admission.capacity (gauge): the admission limit;
//   - paged.admission.in_use (gauge): the slots held;
//   - paged.admission.waiting (gauge): the writers queued for a slot;
//   - paged.admission.blocked (counter): acquisitions that had to queue,
//     counted when they queue;
//   - paged.admission.wait (latency): the time a queued acquisition waited,
//     whether it ended admitted, refused or by its context;
//   - paged.admission.refused (counter): writers refused with [ErrNoWriteSlot].
const (
	metricAdmissionCapacity = "paged.admission.capacity"
	metricAdmissionInUse    = "paged.admission.in_use"
	metricAdmissionWaiting  = "paged.admission.waiting"
	metricAdmissionBlocked  = "paged.admission.blocked"
	metricAdmissionWait     = "paged.admission.wait"
	metricAdmissionRefused  = "paged.admission.refused"
)

// admission is the write-admission gate: at most its limit of slots are held
// at once. A writer past the limit waits for a slot in arrival order (first
// in, first out), bounded by its context, for as long as slots are given back:
// saturation is backpressure. Once none has been given back for wait, every writer
// that has waited that long is refused with [ErrNoWriteSlot] (rmp #4013): idle
// explicit transactions held every slot, and the other writers waited without an
// error. A goroutine that holds a slot and waits for another (two write transactions
// of its own open at once) is bounded in the same way; it holds no lock while it
// waits.
//
// The waiting queue holds one entry per blocked caller goroutine; its length
// is the caller's own concurrency and costs one small element per waiter.
//
// Safe for concurrent use. Without a waiter, acquire and release are one atomic operation each
// (rmp #4250): every write transaction does both, so a lock here is one that all writers share.
//
// No slot is lost between the two ways. A writer that queues raises waiting and then looks for a free slot; a
// release adds its slot and then reads waiting. Atomics are sequentially consistent, so one of
// them sees the other, and whichever does hands the free slots to the oldest waiters under mu.
type admission struct {
	limit int
	ended <-chan struct{} // closed when the store stops waiting for its transactions; nil for never
	wait  time.Duration   // the longest wait while no slot is given back
	// slots holds the number of free slots in its low half, and above it how many were given
	// back so far, modulo 2^32: the progress a waiter looks at.
	slots   atomic.Uint64
	waiting atomic.Int64 // len(waiters); raised before the waiter looks for a free slot

	mu      sync.Mutex
	waiters list.List // of chan struct{}, oldest first; guarded by mu
	// refused reports that a writer has been refused, and refusedAt is back when the last one was:
	// writers are refused now while no slot has been given back since. Both guarded by mu.
	refused   bool
	refusedAt uint32
}

// A slot given back is one more free and one more given back.
const slotBack = 1<<32 | 1

// free returns the number of free slots.
func (a *admission) free() int { return int(uint32(a.slots.Load())) }

// back returns how many slots were given back, modulo 2^32.
func (a *admission) back() uint32 { return uint32(a.slots.Load() >> 32) }

// take takes a free slot, if there is one.
func (a *admission) take() bool {
	for {
		s := a.slots.Load()
		if uint32(s) == 0 {
			return false
		}
		if a.slots.CompareAndSwap(s, s-1) {
			return true
		}
	}
}

// newAdmission returns a gate of n slots, n ≥ 1.
func newAdmission(n int) *admission {
	n = max(n, 1)
	a := &admission{limit: n, wait: DefaultAdmissionWait}
	a.slots.Store(uint64(n))
	return a
}

// held returns the number of slots held now.
func (a *admission) held() int { return a.limit - a.free() }

// refusing reports whether writers are refused now: every slot is held, and none has
// been given back since the last refusal.
func (a *admission) refusing() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.refused && a.free() == 0 && a.refusedAt == a.back()
}

// acquire takes a slot, waiting in arrival order while none is free. It
// returns ctx's error, holding no slot, when ctx ends first, [ErrClosed] when
// Close gives up waiting for the transactions that hold the slots, and
// [ErrNoWriteSlot] once no slot has been given back for a.wait.
func (a *admission) acquire(ctx context.Context) error {
	if a.tryAcquire() {
		return nil
	}
	// The host's code, run before the writer is queued: a panic of either leaves
	// no waiter behind that a slot would be handed to (rmp #3969).
	metrics.IncCounter(metricAdmissionBlocked, 1)
	done := ctx.Done()
	start := time.Now()
	err := a.queue(ctx, done)
	told := false
	defer func() {
		if !told && err == nil { // the host's code did not return: nobody holds the slot
			a.release()
		}
	}()
	metrics.ObserveLatency(metricAdmissionWait, time.Since(start))
	told = true
	if errors.Is(err, ErrNoWriteSlot) {
		metrics.IncCounter(metricAdmissionRefused, 1)
	}
	return err
}

// tryAcquire takes a free slot when nobody waits for one.
func (a *admission) tryAcquire() bool { return a.waiting.Load() == 0 && a.take() }

// grantLocked gives the free slots to the oldest waiters. The caller holds mu.
func (a *admission) grantLocked() {
	for front := a.waiters.Front(); front != nil && a.take(); front = a.waiters.Front() {
		a.waiters.Remove(front)
		a.waiting.Add(-1)
		ready, _ := front.Value.(chan struct{}) // only chan struct{} is queued
		close(ready)
	}
}

// queue is acquire past its first attempt. done is ctx's Done channel.
func (a *admission) queue(ctx context.Context, done <-chan struct{}) error {
	ready := make(chan struct{})
	a.mu.Lock()
	a.waiting.Add(1)
	elem := a.waiters.PushBack(ready)
	a.grantLocked()
	seen := a.back()
	a.mu.Unlock()

	timer := time.NewTimer(a.wait)
	defer timer.Stop()
	for {
		select {
		case <-ready:
			return nil
		case <-done:
			if a.giveUp(elem, ready) {
				a.release() // granted while ctx ended: hand the slot on
			}
			return ctx.Err()
		case <-a.ended:
			if a.giveUp(elem, ready) {
				a.release()
			}
			return ErrClosed
		case <-timer.C:
		}
		if b := a.back(); b != seen {
			// Transactions end: this writer's turn comes.
			seen = b
			timer.Reset(a.wait)
			continue
		}
		if a.giveUp(elem, ready) {
			return nil // granted at the last moment
		}
		a.mu.Lock()
		a.refused, a.refusedAt = true, a.back()
		a.mu.Unlock()
		return fmt.Errorf("%w: %d slots, and none was given back for %v", ErrNoWriteSlot, a.limit, a.wait)
	}
}

// giveUp takes the waiter elem out of the queue and reports false, or reports true when
// it was granted a slot already, through ready.
func (a *admission) giveUp(elem *list.Element, ready <-chan struct{}) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	select {
	case <-ready:
		return true
	default:
		a.waiters.Remove(elem)
		a.waiting.Add(-1)
		return false
	}
}

// publish sets the gate's gauges.
func (a *admission) publish() {
	a.mu.Lock()
	inUse, waiting := a.limit-a.free(), a.waiters.Len()
	a.mu.Unlock()
	metrics.SetGauge(metricAdmissionCapacity, float64(a.limit))
	metrics.SetGauge(metricAdmissionInUse, float64(inUse))
	metrics.SetGauge(metricAdmissionWaiting, float64(waiting))
}

// release returns a slot: the oldest waiter takes it, else it becomes free.
func (a *admission) release() {
	a.slots.Add(slotBack)
	if a.waiting.Load() > 0 {
		a.mu.Lock()
		a.grantLocked()
		a.mu.Unlock()
	}
}
