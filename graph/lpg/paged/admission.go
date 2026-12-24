package paged

import (
	"container/list"
	"context"
	"sync"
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
//     whether it ended admitted or by its context.
const (
	metricAdmissionCapacity = "paged.admission.capacity"
	metricAdmissionInUse    = "paged.admission.in_use"
	metricAdmissionWaiting  = "paged.admission.waiting"
	metricAdmissionBlocked  = "paged.admission.blocked"
	metricAdmissionWait     = "paged.admission.wait"
)

// admission is the write-admission gate: at most its limit of slots are held
// at once. A writer past the limit waits for a slot in arrival order (first
// in, first out), bounded only by its context: saturation is backpressure,
// never an error. A goroutine that holds a slot and waits for another (two
// write transactions of its own open at once) waits until a slot frees or
// its context ends; it holds no lock while it waits.
//
// The waiting queue holds one entry per blocked caller goroutine; its length
// is the caller's own concurrency and costs one small element per waiter.
//
// Safe for concurrent use. Acquire and release take one short mutex hold.
type admission struct {
	limit   int
	ended   <-chan struct{} // closed when the store stops waiting for its transactions; nil for never
	mu      sync.Mutex
	free    int
	waiters list.List // of chan struct{}, oldest first
}

// newAdmission returns a gate of n slots, n ≥ 1.
func newAdmission(n int) *admission {
	n = max(n, 1)
	return &admission{limit: n, free: n}
}

// held returns the number of slots held now.
func (a *admission) held() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.limit - a.free
}

// acquire takes a slot, waiting in arrival order while none is free. It
// returns ctx's error, holding no slot, when ctx ends first, and [ErrClosed] when
// Close gives up waiting for the transactions that hold the slots.
func (a *admission) acquire(ctx context.Context) error {
	a.mu.Lock()
	if a.free > 0 && a.waiters.Len() == 0 {
		a.free--
		a.mu.Unlock()
		return nil
	}
	ready := make(chan struct{})
	elem := a.waiters.PushBack(ready)
	a.mu.Unlock()
	metrics.IncCounter(metricAdmissionBlocked, 1)
	start := time.Now()
	defer func() { metrics.ObserveLatency(metricAdmissionWait, time.Since(start)) }()

	var err error
	select {
	case <-ready:
		return nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-a.ended:
		err = ErrClosed
	}
	a.mu.Lock()
	select {
	case <-ready:
		// Granted while the wait ended: hand the slot on.
		a.mu.Unlock()
		a.release()
	default:
		a.waiters.Remove(elem)
		a.mu.Unlock()
	}
	return err
}

// publish sets the gate's gauges.
func (a *admission) publish() {
	a.mu.Lock()
	inUse, waiting := a.limit-a.free, a.waiters.Len()
	a.mu.Unlock()
	metrics.SetGauge(metricAdmissionCapacity, float64(a.limit))
	metrics.SetGauge(metricAdmissionInUse, float64(inUse))
	metrics.SetGauge(metricAdmissionWaiting, float64(waiting))
}

// release returns a slot: the oldest waiter takes it, else it becomes free.
func (a *admission) release() {
	a.mu.Lock()
	if front := a.waiters.Front(); front != nil {
		a.waiters.Remove(front)
		ready, _ := front.Value.(chan struct{}) // only chan struct{} is queued
		close(ready)
	} else {
		a.free++
	}
	a.mu.Unlock()
}
