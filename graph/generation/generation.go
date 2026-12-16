// Package generation publishes immutable graph snapshots
// (typically [csr.CSR] views) under a refcount-protected pointer so
// readers can observe a consistent generation while a new one is
// being prepared in the background.
//
// The pattern is the read-mostly equivalent of an MVCC snapshot:
// every reader Acquires the current generation, uses it, and
// Releases it; a publisher prepares the next generation in a fresh
// allocation and atomically swaps the pointer. Old generations are
// reclaimed only after every outstanding reader has Released them.
//
// # How a generation relates to an MVCC snapshot (rmp #2311)
//
// They answer different questions and neither replaces the other.
//
// An [lpg.Snapshot] is an INSTANT: a commit timestamp a reader resolves each object
// against, so the reader observes exactly the transactions committed at or before it.
// Visibility is decided per record, at read time, by [mvcc.Visible]. That is the
// module's isolation mechanism and its only one.
//
// A generation is a PUBLISHED ARTEFACT: one immutable derived structure — typically a
// CSR built for whole-graph analytics — held alive by refcount while readers use it.
// It decides nothing about visibility; it is a cached result whose contents were fixed
// when it was built.
//
// The two are related by exactly one rule: A GENERATION IS ONLY MEANINGFUL AS OF THE
// INSTANT IT WAS BUILT AT. Build it from a source no writer changes while the build
// runs — for example an [github.com/FlavioCFOliveira/GoGraph/graph/adjlist.AdjList]
// built and then left alone — and it describes that graph for as long as it is
// held. Build it from a source writers change during the build and it describes no
// instant at all.
//
// # Projection-only role
//
// This package holds analytics projections only: immutable structures derived from
// a graph, typically a CSR. It is not storage and not a snapshot mechanism of the
// engine. The graph of record is the paged store behind
// [github.com/FlavioCFOliveira/GoGraph/graph/lpg.Graph], whose reads resolve
// against MVCC snapshots and never go through a generation. Nothing in the engine
// uses this package; its callers are internal/sim (the generation-swap scenario)
// and the benchmarks under bench/. It is a utility a consumer may use to cache a
// derived structure, and the rule above is the contract for doing so safely. It
// never decides what is visible.
//
// # Generations over a store that reuses ids (sprint 382 task 3436, D5b)
//
// The paged engine reuses a dense node id once every snapshot that saw its
// previous life has ended — once the id is below the purge horizon
// ([mvcc.Horizon]). A generation outlives the snapshot it was built from and
// its holders are not readers the horizon knows, so a holder that resolved an
// id of an old generation against the store after the id was reused would meet
// the id's NEW life. A publisher built with [NewPinned] closes that gap: each of
// its generations holds a reader slot in the store's horizon at the start
// timestamp of the snapshot it was built from, from its publication until it
// is superseded (or the publisher closed) AND its last holder has released it.
// No id a generation can name is reused while anyone can read it.
package generation

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// ErrDrainTimeout is returned by [Publisher.PublishWithDrain] when
// the old generation still has outstanding readers after the
// configured timeout.
var ErrDrainTimeout = errors.New("generation: drain timeout")

// ErrClosed is returned by Publish when the Publisher has been closed.
var ErrClosed = errors.New("generation: publisher closed")

// ErrPinMismatch is returned when a pinned publisher ([NewPinned]) is asked to
// publish without the build snapshot's start timestamp (Publish,
// PublishWithDrain), or an unpinned one with it (PublishPinned,
// PublishWithDrainPinned).
var ErrPinMismatch = errors.New("generation: pinned and unpinned publication mixed")

// Generation wraps an immutable [csr.CSR] snapshot with a refcount.
// Generation is safe for concurrent use; Acquire/Release on the
// same generation can run from any number of goroutines.
type Generation[W any] struct {
	csr *csr.CSR[W]
	// horizon is the reclamation horizon this generation holds slot in, nil
	// for an unpinned generation. The slot is left exactly once (left), when
	// the generation is retired and its refcount is zero.
	horizon *mvcc.Horizon
	slot    int
	retired atomic.Bool
	left    atomic.Bool
	// drainCond signals on the refcount-reaches-zero edge so that
	// PublishWithDrain can sleep instead of busy-polling.
	drainCond *sync.Cond
	refcount  atomic.Int64
	drainMu   sync.Mutex
}

// CSR returns the underlying snapshot. The pointer is valid only
// while at least one Acquire is outstanding on g.
func (g *Generation[W]) CSR() *csr.CSR[W] { return g.csr }

// Refcount returns the current refcount. Intended for observability;
// callers must not infer correctness from it because the value can
// race with concurrent Acquire / Release.
func (g *Generation[W]) Refcount() int64 { return g.refcount.Load() }

// Publisher owns the current generation and serialises publication
// of new ones. It is safe for concurrent reads (Acquire/Release) from
// any number of goroutines, and for any number of concurrent
// publishers (Publish/PublishWithDrain): publishMu serialises the
// load-prev/store-next swap so every superseded generation is observed
// as exactly one publisher's predecessor and is therefore drained on.
// The read path (Acquire/Release/Current/CSR) never takes publishMu
// and stays fully lock-free.
type Publisher[W any] struct {
	current atomic.Pointer[Generation[W]]

	// onDrain, when non-nil, is invoked with the predecessor each
	// PublishWithDrain captured, immediately after that predecessor's
	// drain completes. It is a white-box test seam for verifying the
	// single-publisher contract and is nil (zero cost) in production.
	onDrain func(prev *Generation[W])

	// publishMu serialises publishers so the prev/next swap is atomic
	// with respect to other publishers. It is never taken on the read
	// path. Off the read hot path, this costs readers nothing.
	publishMu sync.Mutex
	closed    atomic.Bool

	// horizon is the reclamation horizon every generation of a pinned
	// publisher ([NewPinned]) holds a slot in; nil for an unpinned one.
	horizon *mvcc.Horizon
}

// newGeneration constructs a Generation with its sync.Cond wired up. With h
// non-nil it enters a reader slot in h at startTS for the generation's life.
func newGeneration[W any](c *csr.CSR[W], h *mvcc.Horizon, startTS uint64) *Generation[W] {
	g := &Generation[W]{csr: c, horizon: h}
	if h != nil {
		g.slot = h.Enter(startTS)
	}
	g.drainCond = sync.NewCond(&g.drainMu)
	return g
}

// retire marks g superseded (or its publisher closed): no new holder can
// acquire it, and its horizon slot is left once its refcount is zero. The
// store of retired before the refcount load pairs with the decrement before
// the retired load in [releaseRef], so one of the two leaves the slot.
func retire[W any](g *Generation[W]) {
	if g == nil {
		return
	}
	g.retired.Store(true)
	if g.refcount.Load() == 0 {
		leaveHorizon(g)
	}
}

// leaveHorizon releases g's horizon slot, exactly once.
func leaveHorizon[W any](g *Generation[W]) {
	if g.horizon != nil && g.left.CompareAndSwap(false, true) {
		g.horizon.Leave(g.slot)
	}
}

// New returns a Publisher seeded with the given CSR as generation 0.
func New[W any](initial *csr.CSR[W]) *Publisher[W] {
	p := &Publisher[W]{}
	p.current.Store(newGeneration(initial, nil, 0))
	return p
}

// NewPinned returns a Publisher seeded with initial as generation 0, whose
// every generation holds a reader slot in h — the reclamation horizon of the
// store its CSRs were built from — at the start timestamp of its build
// snapshot, so no id a held generation names is purged and reused (D5b). It
// publishes only through [Publisher.PublishPinned] and
// [Publisher.PublishWithDrainPinned].
//
// The caller must still hold the build snapshot (startTS) when it publishes,
// so the horizon has not advanced past it.
func NewPinned[W any](initial *csr.CSR[W], h *mvcc.Horizon, startTS uint64) *Publisher[W] {
	p := &Publisher[W]{horizon: h}
	p.current.Store(newGeneration(initial, h, startTS))
	return p
}

// Acquire returns the current generation with its refcount
// incremented. The caller must eventually call Release on the
// returned generation to allow stale generations to be reclaimed.
func (p *Publisher[W]) Acquire() *Generation[W] {
	for {
		g := p.current.Load()
		if g == nil {
			return nil
		}
		// Increment refcount before re-checking the pointer; if the
		// publisher swapped concurrently we must retry on the new
		// generation so we never leave a stale refcount behind.
		g.refcount.Add(1)
		if g == p.current.Load() {
			return g
		}
		// The generation was superseded between the load and the
		// increment, so g may already be a publisher's prev. Roll back
		// through releaseRef so the zero-edge is signalled; a plain
		// refcount.Add(-1) here would lose the wakeup and hang a
		// concurrent PublishWithDrain waiting on g.
		releaseRef(g)
	}
}

// releaseRef decrements g's refcount and broadcasts on its drain
// condition when the count reaches zero, so a [Publisher.PublishWithDrain]
// parked on g wakes. It is the single zero-edge signalling point shared
// by Release and the Acquire rollback.
func releaseRef[W any](g *Generation[W]) {
	if g.refcount.Add(-1) != 0 {
		return
	}
	if g.drainCond != nil {
		g.drainMu.Lock()
		g.drainCond.Broadcast()
		g.drainMu.Unlock()
	}
	if g.retired.Load() {
		leaveHorizon(g)
	}
}

// Release decrements g's refcount and signals any goroutine waiting
// inside [Publisher.PublishWithDrain] for the refcount to hit zero.
func (p *Publisher[W]) Release(g *Generation[W]) {
	if g == nil {
		return
	}
	releaseRef(g)
}

// Publish atomically swaps in a fresh generation built from c and
// returns the new generation. Returns (nil, [ErrClosed]) when the
// Publisher has been closed. The previous generation is not reclaimed
// until its refcount drains to zero (which happens naturally as
// readers Release).
//
// Publish is safe for concurrent use with other Publish,
// PublishWithDrain, and Close calls: the load-prev/store-next swap is
// serialised so generations are never lost.
func (p *Publisher[W]) Publish(c *csr.CSR[W]) (*Generation[W], error) {
	if p.horizon != nil {
		return nil, ErrPinMismatch
	}
	return p.publish(c, 0)
}

// PublishPinned is [Publisher.Publish] for a pinned publisher ([NewPinned]):
// the new generation holds a horizon slot at startTS, the start timestamp of
// the snapshot c was built from, which the caller still holds. The superseded
// generation leaves its slot once its last holder releases it.
func (p *Publisher[W]) PublishPinned(c *csr.CSR[W], startTS uint64) (*Generation[W], error) {
	if p.horizon == nil {
		return nil, ErrPinMismatch
	}
	return p.publish(c, startTS)
}

// publish swaps in a generation of c (pinned at startTS on a pinned
// publisher) and retires its predecessor.
func (p *Publisher[W]) publish(c *csr.CSR[W], startTS uint64) (*Generation[W], error) {
	p.publishMu.Lock()
	defer p.publishMu.Unlock()
	// Re-check closed under publishMu so a concurrent Close cannot
	// interleave between the check and the swap and resurrect a
	// superseded generation.
	if p.closed.Load() {
		return nil, ErrClosed
	}
	next := newGeneration(c, p.horizon, startTS)
	retire(p.current.Swap(next))
	return next, nil
}

// PublishWithDrain swaps in a fresh generation and blocks until the
// previous generation's refcount reaches zero, or returns
// [ErrDrainTimeout] when the timeout elapses first. Returns
// (nil, [ErrClosed]) when the Publisher has been closed. Callers
// that need to recycle the previous generation's backing storage
// (e.g. to unmap a Tier 2 file) should prefer this variant.
//
// A timeout of zero disables the deadline; PublishWithDrain then
// blocks indefinitely.
//
// PublishWithDrain is safe for concurrent use with other publishers
// and with Close: each concurrent publisher captures a distinct
// predecessor under publishMu, so every superseded generation is
// drained on by exactly one caller and none is silently leaked.
func (p *Publisher[W]) PublishWithDrain(c *csr.CSR[W], timeout time.Duration) (*Generation[W], error) {
	if p.horizon != nil {
		return nil, ErrPinMismatch
	}
	return p.publishWithDrain(c, 0, timeout)
}

// PublishWithDrainPinned is [Publisher.PublishWithDrain] for a pinned
// publisher ([NewPinned]); see [Publisher.PublishPinned] for startTS.
func (p *Publisher[W]) PublishWithDrainPinned(c *csr.CSR[W], startTS uint64, timeout time.Duration) (*Generation[W], error) {
	if p.horizon == nil {
		return nil, ErrPinMismatch
	}
	return p.publishWithDrain(c, startTS, timeout)
}

// publishWithDrain swaps in a generation of c (pinned at startTS on a pinned
// publisher), retires its predecessor and waits for it to drain.
func (p *Publisher[W]) publishWithDrain(c *csr.CSR[W], startTS uint64, timeout time.Duration) (*Generation[W], error) {
	// Hold publishMu only across the load-prev/store-next swap so each
	// concurrent publisher captures a distinct predecessor and drains on
	// exactly that one. The drain wait below runs outside the lock so a
	// slow reader never serialises other publishers.
	p.publishMu.Lock()
	if p.closed.Load() {
		p.publishMu.Unlock()
		return nil, ErrClosed
	}
	next := newGeneration(c, p.horizon, startTS)
	prev := p.current.Swap(next)
	retire(prev)
	p.publishMu.Unlock()
	if prev == nil {
		return next, nil
	}
	// Wait for prev's refcount to reach zero. We use the sync.Cond
	// broadcast from Release so this path is event-driven, not a
	// busy-poll. The timeout (if any) is enforced by a single goroutine
	// that broadcasts after the deadline so the wait loop can wake and
	// check the deadline.
	timedOut := atomic.Bool{}
	var timer *time.Timer
	if timeout > 0 {
		timer = time.AfterFunc(timeout, func() {
			timedOut.Store(true)
			prev.drainMu.Lock()
			prev.drainCond.Broadcast()
			prev.drainMu.Unlock()
		})
		defer timer.Stop()
	}
	prev.drainMu.Lock()
	for prev.refcount.Load() > 0 {
		if timedOut.Load() {
			prev.drainMu.Unlock()
			return next, ErrDrainTimeout
		}
		prev.drainCond.Wait()
	}
	prev.drainMu.Unlock()
	if p.onDrain != nil {
		p.onDrain(prev)
	}
	return next, nil
}

// Close marks the Publisher as closed, waits for all outstanding
// acquisitions to drain (with a 30 s safety deadline), and returns.
// After Close returns, Acquire returns nil and Publish returns
// [ErrClosed].
//
// Close is safe to call from any goroutine. Calling Close more than
// once is safe; subsequent calls are no-ops.
func (p *Publisher[W]) Close() {
	// Take publishMu so the close transition is mutually exclusive with
	// in-flight publishers: a publisher either swaps in its generation
	// before we mark closed, or observes closed and aborts — never
	// resurrects a generation after we have swapped in nil.
	p.publishMu.Lock()
	if !p.closed.CompareAndSwap(false, true) {
		p.publishMu.Unlock()
		return // already closed
	}
	// Atomically replace the current generation with nil so that new
	// Acquire calls see a closed publisher and return nil immediately.
	prev := p.current.Swap(nil)
	retire(prev)
	p.publishMu.Unlock()
	if prev == nil {
		return
	}
	// Wait for any outstanding readers to Release.
	const drainDeadline = 30 * time.Second
	timedOut := atomic.Bool{}
	timer := time.AfterFunc(drainDeadline, func() {
		timedOut.Store(true)
		prev.drainMu.Lock()
		prev.drainCond.Broadcast()
		prev.drainMu.Unlock()
	})
	defer timer.Stop()
	prev.drainMu.Lock()
	for prev.refcount.Load() > 0 && !timedOut.Load() {
		prev.drainCond.Wait()
	}
	prev.drainMu.Unlock()
}

// Current returns the current generation without incrementing its
// refcount. Intended for introspection only; never use the returned
// pointer to access the CSR.
func (p *Publisher[W]) Current() *Generation[W] {
	return p.current.Load()
}
