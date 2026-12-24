package pagecache

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Scan ring buffers (sprint 382 task 3403, catalogue need N20;
// docs/storage-format-v1.md §2, §16).
//
// Prior art: PostgreSQL REL_18_7 buffer access strategies (src/backend/storage/buffer/freelist.c, PostgreSQL licence):
// ring sizes BAS_BULKREAD 256 KiB, BAS_BULKWRITE 16 MiB, BAS_VACUUM 2 MiB
// (:557-606), capped at 1/8 of the buffer pool (GetAccessStrategyWithSize
// :641); a ring slot is reused only when unpinned with usage <= 1
// (GetBufferFromRing :737-788), otherwise replaced by a buffer from the normal
// strategy; a dirty bulk-read victim leaves the ring instead of being written
// (StrategyRejectBuffer :840-860), while bulk-write and vacuum rings write
// their own dirty victims; a ring access raises usage to 1 at most
// (PinBuffer, bufmgr.c:3119-3133). Re-implemented, no code copied.

// Ring sizes in bytes (docs/storage-format-v1.md §2.1; PostgreSQL REL_18_7
// freelist.c:557-606).
const (
	// ScanRingBytes is the ring of a [BulkRead] scan: 16 frames at 16 KiB.
	ScanRingBytes = 256 << 10
	// BulkWriteRingBytes is the ring of a [BulkWrite] build: 1 024 frames.
	BulkWriteRingBytes = 16 << 20
	// PurgeRingBytes is the ring of a [Vacuum] (purge) pass: 128 frames.
	PurgeRingBytes = 2 << 20
)

// Strategy is a buffer access strategy: the frame-recycling policy of a large
// sequential operation, which keeps that operation from flushing the shared
// CLOCK pool (CLOCK alone is scan-sensitive). Default access needs no
// strategy: it uses [Pager.Fault] and [Pager.NewPage] directly.
//
// Strategy is a plain value, safe for concurrent use.
type Strategy uint8

// Buffer access strategies.
const (
	// BulkRead is the strategy of large read-only scans (AllNodesScan, label
	// scans, CREATE INDEX reading its source): a ring of [ScanRingBytes]. A
	// dirty ring frame is left to the shared pool rather than written by the
	// scan.
	BulkRead Strategy = iota + 1
	// BulkWrite is the strategy of bulk import and index builds writing new
	// pages: a ring of [BulkWriteRingBytes]. The writer writes back its own
	// dirty ring frames, so it is throttled to its own write-back rate instead
	// of filling the cache with dirty pages.
	BulkWrite
	// Vacuum is the strategy of purge: a ring of [PurgeRingBytes]; dirty ring
	// frames are written back by the purge worker, as for BulkWrite.
	Vacuum
)

// String returns the strategy's name.
func (s Strategy) String() string {
	switch s {
	case BulkRead:
		return "bulk-read"
	case BulkWrite:
		return "bulk-write"
	case Vacuum:
		return "vacuum"
	default:
		return fmt.Sprintf("strategy(%d)", uint8(s))
	}
}

// Valid reports whether s is one of the defined strategies.
func (s Strategy) Valid() bool { return s >= BulkRead && s <= Vacuum }

// ringBytes returns the ring size of s in bytes.
func (s Strategy) ringBytes() int {
	switch s {
	case BulkWrite:
		return BulkWriteRingBytes
	case Vacuum:
		return PurgeRingBytes
	default:
		return ScanRingBytes
	}
}

// writesBack reports whether a ring of s writes back its own dirty frames.
func (s Strategy) writesBack() bool { return s == BulkWrite || s == Vacuum }

// RingFrames returns the number of frames a ring of strategy s holds in a cache
// of cacheFrames frames: the strategy's ring size in pages (16, 1 024, 128 at
// 16 KiB), capped at one eighth of the cache and at least 1 (PostgreSQL
// GetAccessStrategyWithSize, freelist.c:641). It returns 0 for an invalid
// strategy or an empty cache.
func RingFrames(s Strategy, cacheFrames uint32) int {
	if !s.Valid() || cacheFrames == 0 {
		return 0
	}
	n := s.ringBytes() / pagefile.PageSize
	return max(1, min(n, int(cacheFrames/8)))
}

// touchOnce raises frame f's usage counter from 0 to 1 and otherwise writes
// nothing: the access record of a ring, which never makes a page look hot to
// the shared CLOCK.
func (t *FrameTable) touchOnce(f uint32) {
	w := &t.state[f]
	s := w.Load()
	if s&usageMask == 0 {
		// A lost race means another access raised the counter already.
		w.CompareAndSwap(s, s+usageOne)
	}
}

// ringSlot is one ring element: the frame the ring last filled and the page
// it filled it with. A slot is busy while a fault or a prefetch refills it.
type ringSlot struct {
	binding Binding
	frame   uint32
	busy    bool
}

// RingConfig configures [NewRing]. It is a plain value; NewRing does not
// retain it.
type RingConfig struct {
	// Pager is the page I/O layer the ring faults through.
	Pager *Pager
	// Evictor is the Pager's frame source; the ring reclaims its frames
	// through [Evictor.Reclaim] and falls back to [Evictor.AcquireFree].
	Evictor *Evictor
	// Strategy selects the ring size and the dirty-frame policy.
	Strategy Strategy
	// Prefetcher, when non-nil, serves the ring's [Ring.Prefetch] hints.
	Prefetcher *Prefetcher
}

// Ring is a bounded frame ring owned by one large sequential operation (sprint
// 382 task 3403): a scan cursor, an index build, the bulk builder or a purge
// pass. A page the operation faults in through the ring is read into a frame
// the ring recycles from its own previous pages, so a scan over a store larger
// than the cache replaces at most [RingFrames] frames of the shared pool
// instead of all of them.
//
// Recycling: each miss advances to the next ring slot. The slot's frame is
// reused in place when it still holds the ring's page, is clean, unpinned,
// unlatched and has usage at most 1 ([Evictor.Reclaim]); a frame another
// goroutine has used since (usage above 1, or pinned) stays in the shared
// pool, and the slot takes a frame from [Evictor.AcquireFree] instead. A dirty
// slot frame is written back by the ring's own goroutine for [BulkWrite] and
// [Vacuum] ([Pager.WriteBack]: WAL before data, no latch held across the
// I/O) and then reused; for [BulkRead] it is left to the shared pool. A hit on
// a page already resident is not added to the ring, and a ring access raises
// a frame's usage counter to 1 at most.
//
// A Ring is owned by the goroutine of its operation: Fault, NewPage, Prefetch
// and Close are called by that goroutine only. The ring's internal state is
// also updated by the [Prefetcher] serving its hints, under the ring's own
// mutex, which is taken only on a miss (never on a hit) and never across I/O.
// Close does not release frames: the ring's frames stay in the shared pool and
// are evicted by CLOCK like any other.
type Ring struct {
	pager    *Pager
	ev       *Evictor
	pf       *Prefetcher
	strategy Strategy
	maxAhead uint64 // largest prefetch hint, in pages

	closed atomic.Bool

	mu    sync.Mutex
	slots []ringSlot // guarded by mu
	next  int        // guarded by mu: the slot the next miss recycles
}

// NewRing returns a ring of cfg.Strategy over cfg.Pager. It fails with an
// error wrapping [ErrInvalidConfig] for a missing Pager or Evictor, an
// Evictor that is not the Pager's frame source, a Prefetcher over another
// Pager, or an invalid strategy.
func NewRing(cfg *RingConfig) (*Ring, error) {
	switch {
	case cfg == nil:
		return nil, fmt.Errorf("%w: nil ring configuration", ErrInvalidConfig)
	case cfg.Pager == nil || cfg.Evictor == nil:
		return nil, fmt.Errorf("%w: ring needs a pager and its evictor", ErrInvalidConfig)
	case cfg.Pager.source != FrameSource(cfg.Evictor):
		return nil, fmt.Errorf("%w: ring evictor is not the pager's frame source", ErrInvalidConfig)
	case cfg.Prefetcher != nil && cfg.Prefetcher.pager != cfg.Pager:
		return nil, fmt.Errorf("%w: ring prefetcher serves another pager", ErrInvalidConfig)
	case !cfg.Strategy.Valid():
		return nil, fmt.Errorf("%w: access strategy %s", ErrInvalidConfig, cfg.Strategy)
	}
	n := RingFrames(cfg.Strategy, cfg.Pager.frames.NumFrames())
	r := &Ring{
		pager:    cfg.Pager,
		ev:       cfg.Evictor,
		pf:       cfg.Prefetcher,
		strategy: cfg.Strategy,
		maxAhead: uint64(max(1, n/2)),
		slots:    make([]ringSlot, n),
	}
	for i := range r.slots {
		r.slots[i] = ringSlot{frame: UnmappedFrame, binding: Unbound}
	}
	return r, nil
}

// Strategy returns the ring's access strategy.
func (r *Ring) Strategy() Strategy { return r.strategy }

// Len returns the number of frames the ring recycles.
func (r *Ring) Len() int { return len(r.slots) }

// Fault is [Pager.Fault] through the ring: the same contract and errors, plus
// [ErrClosed] after Close. A miss fills a frame recycled by the ring; for
// [BulkWrite] and [Vacuum] it may first write back the ring's own dirty frame
// (a WAL force and a page write, with [Pager.WriteBack]'s errors). As for
// Fault, the caller holds no data latch (§15.1).
func (r *Ring) Fault(ctx context.Context, k pagefile.FileKind, page uint64) (uint32, error) {
	if r.closed.Load() {
		return UnmappedFrame, ErrClosed
	}
	return r.pager.fault(ctx, k, page, r)
}

// NewPage is [Pager.NewPage] through the ring: the same contract and errors,
// plus [ErrClosed] after Close. A page not yet resident is bound to a frame
// recycled by the ring.
func (r *Ring) NewPage(ctx context.Context, k pagefile.FileKind, page uint64) (uint32, error) {
	if r.closed.Load() {
		return UnmappedFrame, ErrClosed
	}
	return r.pager.newPage(ctx, k, page, r)
}

// Prefetch hints that the operation will fault pages [first, first+count) of
// data file k soon (task 3404). The hint is clamped to half the ring, so that
// prefetched pages are not recycled before the operation reaches them, and is
// handed to the ring's [Prefetcher] without blocking. It reports whether the
// hint was queued; a hint is dropped (and counted) when the ring has no
// prefetcher, is closed, or the prefetch queue is full. Dropping never affects
// correctness: Fault remains the path that makes a page resident.
func (r *Ring) Prefetch(k pagefile.FileKind, first, count uint64) bool {
	if r.pf == nil || count == 0 || r.closed.Load() {
		return false
	}
	return r.pf.enqueue(prefetchRequest{ring: r, kind: k, first: first, count: min(count, r.maxAhead)})
}

// Close ends the ring: later Fault, NewPage and Prefetch calls fail or are
// dropped, and queued prefetch hints for the ring are skipped. The ring's
// frames stay in the shared pool. Close is idempotent.
func (r *Ring) Close() { r.closed.Store(true) }

// take claims the next ring slot that no refill holds and returns its index
// and previous content; slot -1 means every slot is being refilled (the
// caller then uses an untracked frame from the free list).
func (r *Ring) take() (int, uint32, Binding) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := len(r.slots)
	for range n {
		i := r.next
		r.next++
		if r.next == n {
			r.next = 0
		}
		if s := &r.slots[i]; !s.busy {
			s.busy = true
			return i, s.frame, s.binding
		}
	}
	return -1, UnmappedFrame, Unbound
}

// put ends the refill of slot i, recording frame f filled with page b
// ([UnmappedFrame] and [Unbound] for an empty slot). A slot of -1 is ignored.
func (r *Ring) put(i int, f uint32, b Binding) {
	if i < 0 {
		return
	}
	r.mu.Lock()
	r.slots[i] = ringSlot{frame: f, binding: b}
	r.mu.Unlock()
}

// acquire returns a FREE frame, exclusively latched, for a miss through the
// ring and the slot it fills ([FrameSource] contract). It reclaims the slot's
// previous frame when that frame is still the ring's own, writing it back
// first for a write-back strategy; otherwise it takes a frame from the
// evictor. On error the slot keeps its previous content.
func (r *Ring) acquire(ctx context.Context) (uint32, int, error) {
	i, f, b := r.take()
	taken := false
	defer func() {
		if !taken { // an error, or a panic of ctx
			r.put(i, f, b)
		}
	}()
	if f != UnmappedFrame {
		if r.ev.Reclaim(f, b) {
			taken = true
			return f, i, nil
		}
		if r.strategy.writesBack() && r.ownDirty(f, b) {
			if err := r.pager.WriteBack(ctx, f); err != nil {
				return UnmappedFrame, -1, err
			}
			r.pager.stats.ringWriteBacks.Add(1)
			if r.ev.Reclaim(f, b) {
				r.pager.stats.ringDirtyReclaims.Add(1)
				taken = true
				return f, i, nil
			}
		}
	}
	nf, err := r.ev.AcquireFree(ctx)
	if err != nil {
		return UnmappedFrame, -1, err
	}
	taken = true
	return nf, i, nil
}

// tryAcquire is acquire for prefetch: it never writes back and never waits.
// It reports false, leaving the slot unchanged, when neither the slot's frame
// nor a free frame is available at once, or when the ring is closed.
func (r *Ring) tryAcquire() (uint32, int, bool) {
	if r.closed.Load() {
		return UnmappedFrame, -1, false
	}
	i, f, b := r.take()
	if f != UnmappedFrame && r.ev.Reclaim(f, b) {
		return f, i, true
	}
	nf, ok := r.ev.TryAcquireFree()
	if !ok {
		r.put(i, f, b)
		return UnmappedFrame, -1, false
	}
	return nf, i, true
}

// ownDirty reports whether frame f still holds the ring's page b and is a
// dirty, unpinned, BOUND frame that only the ring has used (usage at most 1):
// the victim a write-back strategy writes itself.
func (r *Ring) ownDirty(f uint32, b Binding) bool {
	t := r.pager.frames
	if t.Binding(f) != b {
		return false
	}
	s := t.State(f)
	return s.FrameState() == FrameBound && s.Dirty() && s.Pins() == 0 && s.Usage() <= 1
}
