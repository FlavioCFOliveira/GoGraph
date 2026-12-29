package pagecache

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"math/rand/v2"
	"runtime"
	"runtime/pprof"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// CLOCK eviction (sprint 382 task 3402, catalogue need N19; 3390 C1, C8, C13;
// docs/storage-format-v1.md §15.1, §16, §17).
//
// Prior art (insight only where the licence forbids copying): Neo4j 5.26.35
// Muninn — saturating usage counter MAX_USAGE_COUNT 4 whose increment skips
// the write when saturated (PageList.java:58, 294-300), a background evictor
// keeping keepFree pages (5 %, at least min(pages/2, 30), at most 100 000;
// MuninnPageCache.java:132, 538-546), cooperative eviction by faulting
// threads ending in a typed live-lock error after bounded laps (:134-137,
// 904-1003); GPLv3, re-implemented from the description. PostgreSQL REL_18_7
// clock sweep (freelist.c ClockSweepTick :108, StrategyGetBuffer :196) and
// ring reuse at usage <= 1 (GetBufferFromRing, freelist.c:760). Kùzu v0.11.3
// eviction batches of 64 and a typed reserve() failure (buffer_manager.cpp
// :260-400, MIT).

// ErrCacheExhausted reports that no frame could be freed for a fault: after
// bounded CLOCK laps every frame was pinned, latched or dirty, and the
// background evictor and write-back made no progress (storage format
// §17; Bolt Neo.TransientError.Request.ResourceExhaustion, task 3393). It is
// transient: the caller may retry once pins are released or dirty pages are
// written back. When pages cannot be written because the device is full, the error
// also wraps that of the last write (pagefile.ErrDiskFull, rmp #4045).
var ErrCacheExhausted = errors.New("pagecache: no frame available; every frame is pinned, latched or dirty")

const (
	// usageOne is one unit of the CLOCK usage counter in the state word.
	usageOne = uint64(1) << usageShift

	boundState    = uint64(FrameBound) << frameStateShift
	freeState     = uint64(FrameFree) << frameStateShift
	evictingState = uint64(FrameEvicting) << frameStateShift

	// sweepBatch is the number of consecutive frames a sweeper claims from the
	// clock hand with one atomic add (Kùzu eviction batches of 64), so that
	// concurrent sweepers do not contend on the hand per frame.
	sweepBatch = 64

	// cooperativeLaps bounds the frames a faulting goroutine examines before it
	// waits for the background evictor: UsageMax+1 laps age any unpinned,
	// unlatched frame from saturation to zero by this sweeper alone.
	cooperativeLaps = UsageMax + 1

	// evictorLaps bounds the frames one background pass examines.
	evictorLaps = UsageMax + 1

	// maxIdleRounds bounds how many times in a row a faulting goroutine is woken
	// although no frame was written back or evicted since the last time, before
	// it returns ErrCacheExhausted. A round in which one was does not count: a
	// completion wakes every waiting fault and frees one frame, so with more
	// waiters than rounds most would give up while write-back advances (rmp
	// #3905: 3021 of 5120 faults of 128 writers, each after about 4 ms, with
	// about 260 write-backs in flight).
	maxIdleRounds = 16

	// DefaultWriteBackWorkers is the default number of background write-back
	// goroutines: half of [DefaultMaxConcurrentIO], so that background writes
	// never hold every I/O slot against faults (UNMEASURED; 3390 C13 caps the
	// pool at 8 until a larger pool is measured to pay).
	DefaultWriteBackWorkers = DefaultMaxConcurrentIO / 2

	// MaxWriteBackWorkers is the largest accepted write-back pool (3390 C13).
	MaxWriteBackWorkers = 8

	// refillGap is how far above the reserve a background pass refills the
	// free list (task 3581): the evictor is woken when the free count falls
	// below the reserve (low watermark) and refills to the reserve plus
	// refillGap (high watermark), so one wake serves about refillGap faults
	// instead of one (Linux kswapd low/high watermarks, mm/page_alloc.c
	// __setup_per_zone_wmarks; PostgreSQL bgwriter, which a backend wakes only
	// from hibernation, StrategyGetBuffer in freelist.c). One sweep batch keeps
	// a wake below 1/32 of the faults while idling at most 64 frames.
	refillGap = sweepBatch

	// keepFreePercent, keepFreeFloor and keepFreeCap derive the default
	// eviction reserve (Neo4j keepFree insight, MuninnPageCache.java:538-546).
	keepFreePercent = 5
	keepFreeFloor   = 30
	keepFreeCap     = 100_000
)

// Touch records an access to frame f for CLOCK: it increments the frame's
// usage counter unless it is already at [UsageMax], in which case it writes
// nothing (3390 C1: a hot frame's read path stops writing metadata once
// saturated; Neo4j PageList.java:294-300). It takes no latch and may be called
// by any goroutine that has located f; a touch that lands on a frame being
// evicted is harmless.
func (t *FrameTable) Touch(f uint32) {
	w := &t.state[f]
	for {
		s := w.Load()
		if s&usageMask >= uint64(UsageMax)<<usageShift {
			return
		}
		if w.CompareAndSwap(s, s+usageOne) {
			return
		}
	}
}

// DefaultEvictionReserve returns the default number of free frames the
// background evictor keeps for a cache of numFrames frames: 5 % of the frames,
// at least min(numFrames/2, 30), at most 100 000, and at least 1 (Neo4j
// keepFree insight; UNMEASURED for GoGraph).
func DefaultEvictionReserve(numFrames uint32) int {
	n := int64(numFrames)
	r := max(min(n/2, keepFreeFloor), min(n*keepFreePercent/100, keepFreeCap))
	return int(max(r, 1))
}

// EvictorConfig configures [NewEvictor]. It is a plain value; NewEvictor does
// not retain it.
type EvictorConfig struct {
	// Frames is the frame metadata the evictor manages.
	Frames *FrameTable
	// Pages is the page table from which evicted pages are unmapped.
	Pages *PageTable
	// Reserve is the number of free frames the background evictor keeps
	// (EvictionReserve); 0 selects [DefaultEvictionReserve]. It must not
	// exceed max(1, NumFrames/2). The evictor is woken when the free count
	// falls below Reserve and refills to Reserve plus one sweep batch (64
	// frames), at most max(Reserve, NumFrames/2).
	Reserve int
	// WriteBackWorkers is the number of background write-back goroutines; 0
	// selects [DefaultWriteBackWorkers]. At most [MaxWriteBackWorkers].
	WriteBackWorkers int
	// Acct, when non-nil, is charged for the evictor's RAM metadata (free-list
	// links, 4 bytes per frame; the write-back queue bitmap, 1 bit per frame).
	Acct *memtrack.Account
	// Label names the store in its goroutines' pprof labels ("store"), so
	// the goroutines of two stores in one process are told apart; empty
	// selects "paged".
	Label string
}

// EvictorStats is a snapshot of an [Evictor]'s counters, for the page-cache
// metrics (task 3407). It is a plain value. Counters are cumulative since
// NewEvictor; FreeFrames and Goroutines are instantaneous.
type EvictorStats struct {
	// FreeFrames is the approximate number of frames on the free list.
	FreeFrames int64
	// Reserve is the number of free frames the background evictor keeps.
	Reserve int
	// Evictions counts clean frames detached by the background evictor and
	// the write-back workers.
	Evictions uint64
	// DirtyEvictions counts the frames among Evictions that were dirty when
	// the evictor chose them and were detached after their write-back.
	DirtyEvictions uint64
	// CooperativeEvictions counts clean frames detached by faulting goroutines.
	CooperativeEvictions uint64
	// Reclaims counts frames reclaimed in place through [Evictor.Reclaim].
	Reclaims uint64
	// WriteBacks counts dirty frames written back by the write-back workers.
	WriteBacks uint64
	// WriteBackErrors counts failed background write-backs.
	WriteBackErrors uint64
	// Exhausted counts [ErrCacheExhausted] results.
	Exhausted uint64
	// BlockedAcquires counts AcquireFree calls that found the free list empty
	// and had to sweep or wait.
	BlockedAcquires uint64
	// Passes counts background evictor passes.
	Passes uint64
	// WriteBacksInFlight is the number of dirty frames queued or being
	// written back.
	WriteBacksInFlight int64
	// Goroutines is the number of evictor and write-back goroutines running.
	Goroutines int64
}

// evictorCounters are the slow-path counters of an Evictor, kept off the
// cache lines of the clock hand and the free list.
type evictorCounters struct {
	_           [128]byte
	evictions   atomic.Uint64
	dirtyEvict  atomic.Uint64
	blocked     atomic.Uint64
	cooperative atomic.Uint64
	reclaims    atomic.Uint64
	writeBacks  atomic.Uint64
	wbErrors    atomic.Uint64
	exhausted   atomic.Uint64
	passes      atomic.Uint64
	goroutines  atomic.Int64
	_           [128]byte
}

// paddedHand is the CLOCK hand: a frame counter advanced by sweepBatch per
// claim, on its own cache line.
type paddedHand struct {
	_ [128]byte
	v atomic.Uint64
	_ [128 - unsafe.Sizeof(atomic.Uint64{})]byte
}

// progress is a broadcast of "a frame may have become available": waiters
// take the current channel, signal closes it. It is used on slow paths only.
type progress struct {
	mu sync.Mutex
	ch chan struct{} // guarded by mu; nil when nobody waits
}

func (p *progress) wait() <-chan struct{} {
	p.mu.Lock()
	if p.ch == nil {
		p.ch = make(chan struct{})
	}
	c := p.ch
	p.mu.Unlock()
	return c
}

func (p *progress) signal() {
	p.mu.Lock()
	if p.ch != nil {
		close(p.ch)
		p.ch = nil
	}
	p.mu.Unlock()
}

// Evictor is the page cache's CLOCK evictor and its [FrameSource] (sprint 382
// task 3402): a striped lock-free free list of FREE frames; one background
// evictor goroutine that keeps Reserve frames free, woken below Reserve and
// refilling to a high watermark above it (task 3581); a bounded pool of
// write-back goroutines that write dirty victims through [Pager.WriteBack]
// (WAL-before-data); and cooperative eviction of clean frames by faulting
// goroutines, ending in [ErrCacheExhausted] after bounded laps and waits.
//
// CLOCK: each frame carries a usage counter (state-word bits 51-53) raised by
// [FrameTable.Touch] up to [UsageMax]. A sweep skips latched and pinned frames
// without ageing them, decrements a non-zero counter (one CAS, so it writes
// only when the value changes), and takes a clean, unpinned, unlatched frame
// at zero: under its exclusive latch it detaches the binding, unmaps the page
// table entry and marks the frame FREE. A dirty frame at zero is never taken by
// a faulter (3390 C8): only the background evictor queues it for write-back,
// after which it is clean and evictable. No latch is held across I/O.
//
// Frame memory is never released by eviction: frames are reused in place
// (3384 DECISION 4206).
//
// Pins: a pin taken by [FrameTable.Pin] holds a frame against eviction only
// if the pinner then confirms the frame's binding (the store/undo pattern):
// the evictor detaches the binding before it checks the pin count by CAS, so a
// pin taken after that check sees the frame unbound. Such a pinner unpins at
// once, so a frame handed out by AcquireFree may briefly carry a stray pin.
//
// Life cycle: NewEvictor seeds the free list with every FREE frame. AcquireFree
// works from then on (cooperatively only). [Evictor.Start] binds the Pager and
// starts the goroutines, labelled gograph=pagecache-evictor and
// gograph=pagecache-writeback, each with store=<EvictorConfig.Label>;
// [Evictor.Close] stops them and waits for them to
// exit. The store stops the evictor before it closes the WAL (§15.8).
//
// Evictor is safe for concurrent use by any number of goroutines, except that
// Start and Close are called once each by the store's owner goroutine (Close is
// idempotent and may follow a failed or missing Start). The fast path of
// AcquireFree is one CAS on a randomly chosen free-list stripe.
type Evictor struct {
	frames *FrameTable
	pages  *PageTable
	n      uint64 // frame count
	batch  uint64 // frames per hand claim

	reserve   int64
	lowWater  int64 // free count below which the evictor is woken: the reserve
	highWater int64 // free count a background pass refills to (task 3581)
	stripeLow int64 // per-stripe pre-filter: ceil(lowWater/stripes)
	writers   int
	label     string // pprof "store" label

	free freeList
	hand paddedHand

	wanted   atomic.Bool   // a pass is requested and not yet started
	wake     chan struct{} // level signal to the evictor goroutine, buffer 1
	waiters  atomic.Int32  // faulting goroutines waiting for progress
	stalled  atomic.Bool   // the last pass freed nothing and nothing is in flight
	inflight atomic.Int64  // dirty frames queued or being written back
	queued   []atomic.Uint64
	queue    chan uint32 // bounded write-back queue
	progress progress
	pause    writePause // of the write-back on a full device

	stats evictorCounters

	mu      sync.Mutex // serialises Start and Close
	pager   *Pager     // set by Start before started is published
	started atomic.Bool
	closed  atomic.Bool
	done    chan struct{} // closed by Close
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	acct      *memtrack.Account
	acctBytes int64
}

// NewEvictor returns the evictor of cfg.Frames, with every frame in state FREE
// on its free list. Its RAM metadata is reserved through cfg.Acct before it is
// allocated. It fails with an error wrapping [ErrInvalidConfig] for a missing
// table, a Reserve or WriteBackWorkers out of range, or with the budget's error.
func NewEvictor(cfg *EvictorConfig) (*Evictor, error) {
	switch {
	case cfg == nil:
		return nil, fmt.Errorf("%w: nil evictor configuration", ErrInvalidConfig)
	case cfg.Frames == nil || cfg.Pages == nil:
		return nil, fmt.Errorf("%w: evictor needs a frame table and a page table", ErrInvalidConfig)
	}
	n := cfg.Frames.NumFrames()
	reserve := cfg.Reserve
	if reserve == 0 {
		reserve = DefaultEvictionReserve(n)
	}
	if maxReserve := max(1, int64(n)/2); reserve < 0 || int64(reserve) > maxReserve {
		return nil, fmt.Errorf("%w: eviction reserve %d not in [1, %d]", ErrInvalidConfig, cfg.Reserve, maxReserve)
	}
	writers := cfg.WriteBackWorkers
	if writers == 0 {
		writers = DefaultWriteBackWorkers
	}
	if writers < 0 || writers > MaxWriteBackWorkers {
		return nil, fmt.Errorf("%w: write-back workers %d not in [1, %d]",
			ErrInvalidConfig, cfg.WriteBackWorkers, MaxWriteBackWorkers)
	}

	// Stripes: the next power of two at or above GOMAXPROCS, at most
	// maxFreeStripes, and no more than the frames.
	procs := uint(max(runtime.GOMAXPROCS(0), 1))
	stripes := 1 << bits.Len(procs-1)
	stripes = min(stripes, maxFreeStripes)
	for stripes > 1 && uint64(stripes) > uint64(n) {
		stripes >>= 1
	}
	bitmapWords := (int64(n) + 63) / 64
	need := freeListBytes(n, stripes) + bitmapWords*8
	if cfg.Acct != nil {
		if err := cfg.Acct.Reserve(need); err != nil {
			return nil, fmt.Errorf("pagecache: evictor metadata for %d frames: %w", n, err)
		}
	}
	e := &Evictor{
		frames:    cfg.Frames,
		pages:     cfg.Pages,
		n:         uint64(n),
		batch:     min(sweepBatch, uint64(n)),
		reserve:   int64(reserve),
		lowWater:  int64(reserve),
		highWater: min(int64(reserve)+refillGap, max(int64(reserve), int64(n)/2)),
		stripeLow: (int64(reserve) + int64(stripes) - 1) / int64(stripes),
		writers:   writers,
		label:     storeLabel(cfg.Label),
		wake:      make(chan struct{}, 1),
		queued:    make([]atomic.Uint64, bitmapWords),
		queue:     make(chan uint32, writers*sweepBatch),
		done:      make(chan struct{}),
		acct:      cfg.Acct,
		acctBytes: need,
	}
	e.free.init(n, stripes)
	// Seed in descending order so that pops hand out low frame indexes first.
	for f := n; f > 0; f-- {
		if e.frames.State(f-1).FrameState() == FrameFree {
			e.free.push(f-1, f-1)
		}
	}
	return e, nil
}

// Reserve returns the number of free frames the background evictor keeps.
func (e *Evictor) Reserve() int { return int(e.reserve) }

// Stats returns a snapshot of the evictor's counters.
func (e *Evictor) Stats() EvictorStats {
	return EvictorStats{
		FreeFrames:           e.free.len(),
		Reserve:              int(e.reserve),
		Evictions:            e.stats.evictions.Load(),
		DirtyEvictions:       e.stats.dirtyEvict.Load(),
		BlockedAcquires:      e.stats.blocked.Load(),
		CooperativeEvictions: e.stats.cooperative.Load(),
		Reclaims:             e.stats.reclaims.Load(),
		WriteBacks:           e.stats.writeBacks.Load(),
		WriteBackErrors:      e.stats.wbErrors.Load(),
		Exhausted:            e.stats.exhausted.Load(),
		Passes:               e.stats.passes.Load(),
		WriteBacksInFlight:   max(e.inflight.Load(), 0),
		Goroutines:           e.stats.goroutines.Load(),
	}
}

// Start binds the evictor to p, whose WriteBack writes dirty victims, and
// starts the background evictor and write-back goroutines. p must manage the
// evictor's frame table. Start fails with [ErrClosed] after Close and with an
// error wrapping [ErrInvalidConfig] when called twice or with a foreign Pager.
func (e *Evictor) Start(p *Pager) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.closed.Load():
		return ErrClosed
	case e.started.Load():
		return fmt.Errorf("%w: evictor already started", ErrInvalidConfig)
	case p == nil || p.frames != e.frames:
		return fmt.Errorf("%w: evictor started with a Pager over another frame table", ErrInvalidConfig)
	}
	ctx, cancel := context.WithCancel(context.Background())
	e.pager, e.cancel = p, cancel
	e.wg.Add(1 + e.writers)
	go pprof.Do(ctx, pprof.Labels("gograph", "pagecache-evictor", "store", e.label), e.run)
	for i := range e.writers {
		go pprof.Do(ctx, pprof.Labels("gograph", "pagecache-writeback", "worker", strconv.Itoa(i), "store", e.label), e.writeBackLoop)
	}
	e.started.Store(true)
	if e.free.len() < e.lowWater {
		e.wakeEvictor()
	}
	return nil
}

// Close stops the evictor and write-back goroutines and waits for them to
// exit; a write-back already copying its page completes first. Waiting
// AcquireFree calls return [ErrClosed]. It then returns the evictor's budget
// reservation. Close is idempotent. The store calls it after it has stopped
// every writer and before it closes the WAL (§15.8).
func (e *Evictor) Close() {
	e.mu.Lock()
	if e.closed.Swap(true) {
		e.mu.Unlock()
		return
	}
	close(e.done)
	if e.cancel != nil {
		e.cancel()
	}
	e.mu.Unlock()
	e.wg.Wait()
	if e.acct != nil && e.acctBytes > 0 {
		e.acct.Release(e.acctBytes)
		e.acctBytes = 0
	}
}

// AcquireFree returns a FREE, unbound, clean frame whose exclusive latch the
// caller now holds ([FrameSource]). It pops the free list; when the list is
// empty it wakes the background evictor and sweeps cooperatively, taking clean
// frames only; then it waits, honouring ctx, for evictor or write-back
// progress. It gives up when a pass begun after it started to wait found no
// frame to evict or write back, or after maxIdleRounds wake-ups in a row
// without progress; while frames are written back it keeps waiting, since each
// frame it loses serves another fault. While the device has no space for the dirty
// pages it gives up after two of their writes in a row have failed since it came,
// at most about two times writePauseMax. It fails with ctx's error, [ErrClosed]
// after Close, the Pager's fail-stop error when the Pager has failed, or an
// error wrapping [ErrCacheExhausted], and with it the error of the device when
// that is why no frame is free.
func (e *Evictor) AcquireFree(ctx context.Context) (uint32, error) {
	if e.closed.Load() {
		return UnmappedFrame, ErrClosed
	}
	if f, ok, err := e.popLatched(ctx); ok || err != nil {
		return f, err
	}
	e.stats.blocked.Add(1)
	e.wakeEvictor()
	if f, ok, err := e.sweep(ctx, cooperativeLaps*e.n); ok || err != nil {
		return f, err
	}
	if e.started.Load() {
		done := e.completed()
		seen := e.pause.attempts.Load()
		for round, idle := 0, 0; idle < maxIdleRounds; round++ {
			f, ok, err := e.awaitProgress(ctx, round)
			if ok || err != nil {
				return f, err
			}
			if f, ok, err := e.sweep(ctx, e.n); ok || err != nil {
				return f, err
			}
			if e.pause.failedSince(seen) != nil {
				break
			}
			idle++
			if now := e.completed(); now != done {
				done, idle = now, 0
			}
		}
		if err := e.pager.Err(); err != nil {
			return UnmappedFrame, err
		}
	}
	e.stats.exhausted.Add(1)
	return UnmappedFrame, e.exhaustedErr()
}

// exhaustedErr returns the error of a fault that finds no frame, with the cause when the
// dirty pages cannot be written for lack of space.
func (e *Evictor) exhaustedErr() error {
	if cause := e.pause.cause(); cause != nil {
		return fmt.Errorf("%w (%d frames): no space to write the dirty ones: %w", ErrCacheExhausted, e.n, cause)
	}
	return fmt.Errorf("%w (%d frames)", ErrCacheExhausted, e.n)
}

// completed counts the frames written back or evicted in the background: the
// progress a waiting fault looks at. Each is counted before its signal.
func (e *Evictor) completed() uint64 {
	return e.stats.writeBacks.Load() + e.stats.evictions.Load()
}

// awaitProgress registers as a waiter, retries the free list, and otherwise
// wakes the evictor and waits for its next progress signal. ok reports a
// frame; (false, nil) means sweep and retry. After the first round, a stalled
// evictor (its last pass freed nothing and no write-back is in flight) ends
// the wait with ErrCacheExhausted, or the Pager's fail-stop error.
func (e *Evictor) awaitProgress(ctx context.Context, round int) (uint32, bool, error) {
	e.waiters.Add(1)
	defer e.waiters.Add(-1)
	ch := e.progress.wait()
	if f, ok, err := e.popLatched(ctx); ok || err != nil {
		return f, ok, err
	}
	if round > 0 && e.stalled.Load() && e.inflight.Load() <= 0 {
		// The evictor's latest pass, which this waiter requested, found every
		// frame pinned or latched and had no write-back in flight.
		e.stats.exhausted.Add(1)
		if err := e.pager.Err(); err != nil {
			return UnmappedFrame, false, err
		}
		return UnmappedFrame, false, e.exhaustedErr()
	}
	e.wakeEvictor()
	select {
	case <-ch:
		return UnmappedFrame, false, nil
	case <-ctx.Done():
		err := ctx.Err()
		if cause := e.pause.cause(); cause != nil && errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("%w while no page frame is free: no space to write the dirty ones: %w", err, cause)
		}
		return UnmappedFrame, false, err
	case <-e.done:
		return UnmappedFrame, false, ErrClosed
	}
}

// TryAcquireFree pops a FREE frame and takes its exclusive latch without
// sweeping or waiting: the acquisition of advisory work such as sequential
// prefetch (task 3404), which is dropped when no frame is free. It wakes the
// background evictor when the free list runs low or empty. The frame has the
// contract of [Evictor.AcquireFree].
func (e *Evictor) TryAcquireFree() (uint32, bool) {
	if e.closed.Load() {
		return UnmappedFrame, false
	}
	start := rand.Uint32() //nolint:gosec // G404: stripe choice for load spreading, not security.
	for {
		f, left, ok := e.free.pop(start)
		if !ok {
			e.wakeEvictor()
			return UnmappedFrame, false
		}
		e.wakeIfLow(left)
		if !e.frames.ExclusiveTryAcquire(f) {
			e.free.push(start, f)
			return UnmappedFrame, false
		}
		if e.isFreeFrame(f) {
			return f, true
		}
		e.frames.ExclusiveRelease(f)
	}
}

// ReleaseFree returns frame f, obtained from AcquireFree, TryAcquireFree or
// Reclaim and not used, to the free list ([FrameSource]). The caller has
// released its latch; f is FREE, unbound and clean.
func (e *Evictor) ReleaseFree(f uint32) {
	e.free.push(rand.Uint32(), f) //nolint:gosec // G404: stripe choice for load spreading, not security.
	e.signalProgress()
}

// Reclaim evicts frame f in place for its caller, without the free list: the
// reuse step of a scan ring (task 3403; PostgreSQL GetBufferFromRing reuses a
// ring buffer only at usage <= 1, freelist.c:760, REL_18_7). It succeeds only
// if f still holds page b, is BOUND, clean, unpinned, not latched, and its
// usage counter is at most 1 (only the ring's own access). On success the
// caller holds f's exclusive latch and f is FREE, unbound and clean, exactly as
// from AcquireFree; on failure nothing changed and the ring takes a frame from
// AcquireFree instead.
func (e *Evictor) Reclaim(f uint32, b Binding) bool {
	if uint64(f) >= e.n || b == Unbound || e.closed.Load() {
		return false
	}
	s := e.frames.state[f].Load()
	if s&(bitX|sharedMask|pinMask|bitDirty) != 0 || s&frameStateMask != boundState || s&usageMask > usageOne {
		return false
	}
	if !e.detach(f, b, 1) {
		return false
	}
	e.stats.reclaims.Add(1)
	return true
}

// popLatched pops a frame from the free list and takes its exclusive latch,
// waiting (ctx-aware) for a transient holder: a stale NewPage or write-back
// that looked the frame up before it was evicted and releases it at once. It
// reports false when the free list is empty.
func (e *Evictor) popLatched(ctx context.Context) (uint32, bool, error) {
	start := rand.Uint32() //nolint:gosec // G404: stripe choice for load spreading, not security.
	for {
		f, left, ok := e.free.pop(start)
		if !ok {
			return UnmappedFrame, false, nil
		}
		e.wakeIfLow(left)
		if err := e.latchPopped(ctx, start, f); err != nil {
			return UnmappedFrame, false, err
		}
		if e.isFreeFrame(f) {
			return f, true, nil
		}
		// Not a free frame: a ReleaseFree caller broke its contract. The
		// frame leaves the free list; a sweep finds it again once it is bound.
		e.frames.ExclusiveRelease(f)
	}
}

// latchPopped takes the exclusive latch of frame f, popped from the free list at
// stripe start. On an error, or a panic of ctx, f goes back to the list.
func (e *Evictor) latchPopped(ctx context.Context, start, f uint32) error {
	latched := false
	defer func() {
		if !latched {
			e.free.push(start, f)
		}
	}()
	err := e.frames.ExclusiveAcquire(ctx, f)
	latched = err == nil
	return err
}

// isFreeFrame reports whether f, exclusively latched by the caller, is FREE,
// unbound and clean.
func (e *Evictor) isFreeFrame(f uint32) bool {
	s := e.frames.state[f].Load()
	return s&frameStateMask == freeState && s&bitDirty == 0 && e.frames.Binding(f) == Unbound
}

// wakeIfLow wakes the evictor when a pop left its stripe with left frames and
// the free list as a whole is below the low watermark (task 3581). The stripe
// test is a pre-filter that keeps the fast path at one comparison while the
// list is well stocked; the global sum then decides, so a stripe that is
// short while the others are full does not wake the evictor. A wake missed
// because the popped stripe was above the pre-filter is made up by a later
// pop from a shorter stripe, and at worst by AcquireFree or TryAcquireFree,
// which wake on an empty list.
func (e *Evictor) wakeIfLow(left int64) {
	if left < e.stripeLow && e.free.len() < e.lowWater {
		e.wakeEvictor()
	}
}

// wakeEvictor raises the evictor's level signal. The wanted flag is set by
// one CAS, so a crowd of faulters does not contend on the channel (3390
// FINDING 4225). Before Start there is no evictor to wake.
func (e *Evictor) wakeEvictor() {
	if !e.started.Load() || e.wanted.Load() || !e.wanted.CompareAndSwap(false, true) {
		return
	}
	select {
	case e.wake <- struct{}{}:
	default:
	}
}

// signalProgress wakes waiting faulters, if any.
func (e *Evictor) signalProgress() {
	if e.waiters.Load() > 0 {
		e.progress.signal()
	}
}

// tick claims the next e.batch frames of the clock and returns the first
// position (to be taken modulo e.n).
func (e *Evictor) tick() uint64 { return e.hand.v.Add(e.batch) - e.batch }

// sweepResult is the outcome of examining one frame.
type sweepResult uint8

const (
	sweepSkip    sweepResult = iota // latched, pinned, not bound, or aged
	sweepEvicted                    // detached: exclusive latch held, FREE, unbound
	sweepDirty                      // usage zero, dirty, unlatched, unpinned
)

// sweepFrame applies one CLOCK step to frame f. It skips latched, pinned and
// unbound frames without ageing them, decrements a non-zero usage counter with
// a single CAS (a lost race leaves the ageing to the next lap), reports a
// dirty frame at zero, and detaches a clean frame at zero.
func (e *Evictor) sweepFrame(f uint32) sweepResult {
	w := &e.frames.state[f]
	s := w.Load()
	if s&(bitX|sharedMask|pinMask) != 0 || s&frameStateMask != boundState {
		return sweepSkip
	}
	if s&usageMask != 0 {
		w.CompareAndSwap(s, s-usageOne)
		return sweepSkip
	}
	if s&bitDirty != 0 {
		return sweepDirty
	}
	if e.detach(f, Unbound, 0) {
		return sweepEvicted
	}
	return sweepSkip
}

// detach evicts frame f if, under its exclusive latch (try-acquired), it is
// BOUND (to want, unless want is Unbound), clean, unpinned and has a usage
// counter at most maxUsage. On success the caller holds the latch and f is
// FREE, unbound, with usage zero, and its page-table entry is removed; on
// failure nothing changed except a version bump.
//
// The binding is cleared before the CAS that checks the pin count, so a
// goroutine that pins f after that CAS and then reads the binding sees it
// unbound (see [Evictor]). DIRTY cannot change meanwhile: only an exclusive
// holder sets it.
func (e *Evictor) detach(f uint32, want Binding, maxUsage uint64) bool {
	if !e.frames.ExclusiveTryAcquire(f) {
		return false
	}
	b := e.frames.Binding(f)
	if b == Unbound || (want != Unbound && b != want) {
		e.frames.ExclusiveRelease(f)
		return false
	}
	e.frames.Bind(f, Unbound)
	w := &e.frames.state[f]
	for {
		s := w.Load()
		if s&(pinMask|bitDirty) != 0 || s&frameStateMask != boundState || s&usageMask > maxUsage<<usageShift {
			e.frames.Bind(f, b)
			e.frames.ExclusiveRelease(f)
			return false
		}
		if w.CompareAndSwap(s, s&^frameStateMask|evictingState) {
			break
		}
	}
	e.pages.Unbind(b.File(), b.Page(), f)
	for {
		s := w.Load()
		if w.CompareAndSwap(s, s&^(frameStateMask|usageMask)|freeState) {
			return true
		}
	}
}

// sweep is cooperative eviction by a faulting goroutine: it advances the
// shared clock until it detaches a clean frame or has examined limit frames.
// It never takes a dirty frame (3390 C8). It honours ctx between batches.
func (e *Evictor) sweep(ctx context.Context, limit uint64) (uint32, bool, error) {
	for examined := uint64(0); examined < limit; examined += e.batch {
		if err := ctx.Err(); err != nil {
			return UnmappedFrame, false, err
		}
		start := e.tick()
		for i := range e.batch {
			f := uint32((start + i) % e.n) //nolint:gosec // G115: the remainder is below the frame count.
			if e.sweepFrame(f) == sweepEvicted {
				e.stats.cooperative.Add(1)
				return f, true, nil
			}
		}
	}
	return UnmappedFrame, false, nil
}

// run is the background evictor goroutine: it parks until woken (level
// signal) and then runs one pass. A pass that leaves dirty frames alone because
// the write-back pauses is repeated when the pause ends.
func (e *Evictor) run(ctx context.Context) {
	defer e.wg.Done()
	e.stats.goroutines.Add(1)
	defer e.stats.goroutines.Add(-1)
	var paused <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.wake:
		case <-paused:
		}
		e.wanted.Store(false)
		paused = nil
		if e.pass(ctx) {
			paused = time.After(e.pause.remaining())
		}
	}
}

// pass sweeps the clock until the free list holds highWater frames (Reserve
// plus refillGap, task 3581), evictorLaps laps were examined, or the
// write-back queue is full. Clean victims go to the
// free list; dirty victims to the write-back queue. It ends by publishing
// whether it stalled and signalling waiting faulters. While the write-back
// pauses, or once the Pager has failed, it queues nothing; held reports that it left dirty frames for that
// reason and that frames are still wanted.
func (e *Evictor) pass(ctx context.Context) (held bool) {
	e.stats.passes.Add(1)
	if e.pager.Err() != nil {
		// No page is written any more: a write-back of each dirty frame would fail and ask
		// for the next pass, without end. Who waits for a frame gets the error.
		e.signalProgress()
		return false
	}
	freed := false
	paused := e.pause.remaining() > 0
	limit := evictorLaps * e.n
	for examined := uint64(0); examined < limit && e.free.len() < e.highWater; examined += e.batch {
		if ctx.Err() != nil {
			return false
		}
		start := e.tick()
		full := false
		batchFreed := uint64(0)
		for i := range e.batch {
			f := uint32((start + i) % e.n) //nolint:gosec // G115: the remainder is below the frame count.
			switch e.sweepFrame(f) {
			case sweepEvicted:
				e.frames.ExclusiveRelease(f)
				// Stripe f: consecutive frames spread evenly over the
				// stripes, so no stripe sits below the wake pre-filter
				// while the list as a whole is stocked.
				e.free.push(f, f)
				batchFreed++
			case sweepDirty:
				if paused {
					held = true
				} else if !full && !e.schedule(f) {
					full = true
				}
			}
		}
		if batchFreed > 0 {
			freed = true
			e.stats.evictions.Add(batchFreed)
			e.signalProgress()
		}
		if full {
			// The write-back workers wake the evictor as they complete.
			break
		}
	}
	inflight := e.inflight.Load()
	held = held && e.free.len() < e.highWater
	e.stalled.Store(!freed && !held && inflight <= 0 && e.free.len() == 0)
	if !freed && held {
		// The write after the pause signals its outcome: that is what a waiter waits for.
		return true
	}
	if !freed && inflight > 0 {
		// Nothing to report yet: the write-backs in flight signal as they
		// complete. A signal now would only spend one of a waiter's idle
		// rounds (maxIdleRounds), and a crowd of such empty passes would end
		// a fault with ErrCacheExhausted while its frames are being written
		// back. A waiter registered before this pass also receives every
		// completion signal, so it cannot miss the progress.
		return held
	}
	e.signalProgress()
	return held
}

// schedule queues dirty frame f for write-back unless it is already queued. It
// reports false when the bounded queue is full.
func (e *Evictor) schedule(f uint32) bool {
	word, bit := &e.queued[f>>6], uint64(1)<<(f&63)
	if word.Or(bit)&bit != 0 {
		return true
	}
	e.inflight.Add(1)
	select {
	case e.queue <- f:
		return true
	default:
		e.inflight.Add(-1)
		word.And(^bit)
		return false
	}
}

// writeBackLoop is one write-back goroutine.
func (e *Evictor) writeBackLoop(ctx context.Context) {
	defer e.wg.Done()
	e.stats.goroutines.Add(1)
	defer e.stats.goroutines.Add(-1)
	for {
		select {
		case <-ctx.Done():
			return
		case f := <-e.queue:
			if !e.writeBackContained(ctx, f) {
				return
			}
		}
	}
}

// errWriteBackPanic is the cause of the fail-stop a panic on a write-back
// goroutine raises ([Evictor.writeBackContained]).
var errWriteBackPanic = errors.New("pagecache: panic in a write-back worker")

// writeBackContained is [Evictor.writeBack] on a write-back goroutine, which
// the library owns, and reports whether it returned normally. A panic (the
// WAL force of a write-back calls the store's metrics backend) is recovered
// only to be reported, as CLAUDE.md allows (sprint 382 D653): it is logged and
// counted ([metrics.Contained], counter pagecache.writeback.panics), the Pager
// fail-stops with the panic in its error, frame f leaves the write-back queue
// dirty and waiting faulters are signalled, so they see the fail-stop, and the
// goroutine exits. The process does not crash. A runtime.Goexit is treated in the same way.
func (e *Evictor) writeBackContained(ctx context.Context, f uint32) (ok bool) {
	defer func() {
		if r := metrics.Ended(recover(), ok); r != nil {
			err := metrics.Contained(r, "pagecache.writeback.panics", errWriteBackPanic)
			_ = e.pager.fail(err) // reported by every later Pager call
			e.queued[f>>6].And(^(uint64(1) << (f & 63)))
			e.inflight.Add(-1)
			e.signalProgress()
		}
	}()
	e.writeBack(ctx, f)
	return true
}

// writeBack writes dirty frame f as [Pager.WriteBack] does (WAL before data, no
// latch across I/O), then detaches it if it is still clean, unpinned and
// unused, and wakes the evictor while the free list is below the reserve. A
// failed write leaves the frame dirty: ENOSPC is counted and retried after a pause
// ([writePause]), which also leaves the frames already queued to a later lap; any
// other failure has fail-stopped the Pager, which AcquireFree then
// reports.
//
// A frame latched since it was queued is left dirty for a later lap. A worker
// never waits for its latch: the holder may itself be waiting for a frame, and
// with every worker behind such a holder no write-back would complete and no
// fault would ever be woken (rmp #3905).
func (e *Evictor) writeBack(ctx context.Context, f uint32) {
	n, ok := e.pause.begin()
	if !ok {
		// Neither progress nor a failure: whoever writes, or the pass after the pause, tells.
		e.queued[f>>6].And(^(uint64(1) << (f & 63)))
		e.inflight.Add(-1)
		return
	}
	err := e.pager.writeBack(ctx, f, false)
	e.pause.end(n, err)
	e.queued[f>>6].And(^(uint64(1) << (f & 63)))
	switch {
	case errors.Is(err, errLatchBusy):
		left := e.inflight.Add(-1)
		if e.free.len() < e.lowWater {
			e.wakeEvictor()
		}
		if left <= 0 {
			// Nothing else will signal; while others are in flight, they do.
			e.signalProgress()
		}
		return
	case err == nil:
		e.stats.writeBacks.Add(1)
		if e.detach(f, Unbound, 0) {
			e.frames.ExclusiveRelease(f)
			e.free.push(f, f)
			e.stats.evictions.Add(1)
			e.stats.dirtyEvict.Add(1)
		}
	case ctx.Err() == nil:
		e.stats.wbErrors.Add(1)
	}
	e.inflight.Add(-1)
	if e.free.len() < e.lowWater {
		e.wakeEvictor()
	}
	e.signalProgress()
}

var _ FrameSource = (*Evictor)(nil)
