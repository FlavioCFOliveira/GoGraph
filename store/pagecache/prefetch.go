package pagecache

import (
	"context"
	"fmt"
	"runtime/pprof"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Sequential scan prefetch (sprint 382 task 3404, catalogue need N21; 3390
// C8, C13; docs/storage-format-v1.md §15.8).
//
// Prior art (insight only): Neo4j 5.26.35 runs a fixed pool of prefetch
// workers (default 4, GraphDatabaseSettings.java:621) that read ahead of a
// scan cursor (PreFetcher.java; phase1-neo4j §2.5); GPLv3, no code taken.
// PostgreSQL REL_18_7 sizes the bulk-read ring to leave room for the reads in
// flight (freelist.c:584-598).

const (
	// DefaultPrefetchWorkers is the default prefetch pool size (3390 C13;
	// Neo4j default 4). UNMEASURED for GoGraph.
	DefaultPrefetchWorkers = 4
	// MaxPrefetchWorkers is the largest accepted prefetch pool (3390 C13
	// caps background pools at 8 until a larger one is measured to pay).
	MaxPrefetchWorkers = 8
	// DefaultPrefetchQueue is the default capacity of the prefetch request
	// queue, in requests. UNMEASURED.
	DefaultPrefetchQueue = 256
	// MaxPrefetchQueue is the largest accepted request-queue capacity.
	MaxPrefetchQueue = 1 << 16
)

// prefetchRequest is one hint: pages [first, first+count) of file kind, to be
// read into ring's frames. It is passed by value through the queue.
type prefetchRequest struct {
	ring  *Ring
	first uint64
	count uint64
	kind  pagefile.FileKind
}

// PrefetcherConfig configures [NewPrefetcher]. It is a plain value;
// NewPrefetcher does not retain it.
type PrefetcherConfig struct {
	// Pager is the page I/O layer the prefetcher reads through.
	Pager *Pager
	// Workers is the number of prefetch goroutines; 0 selects
	// [DefaultPrefetchWorkers]. At most [MaxPrefetchWorkers].
	Workers int
	// QueueLen is the capacity of the request queue; 0 selects
	// [DefaultPrefetchQueue]. At most [MaxPrefetchQueue].
	QueueLen int
	// Label names the store in its goroutines' pprof labels ("store"), so
	// the goroutines of two stores in one process are told apart; empty
	// selects "paged".
	Label string
}

// PrefetcherStats is a snapshot of a [Prefetcher]'s counters, for the
// page-cache metrics (task 3407). It is a plain value. Counters are
// cumulative since NewPrefetcher; QueueLen and Goroutines are instantaneous.
type PrefetcherStats struct {
	// Requests counts hints accepted into the queue.
	Requests uint64
	// Pages counts pages read by the prefetcher.
	Pages uint64
	// Resident counts hinted pages skipped because they were already
	// resident or being read.
	Resident uint64
	// DroppedQueueFull counts hinted pages dropped because the queue was
	// full or the prefetcher was not running.
	DroppedQueueFull uint64
	// DroppedNoFrame counts hinted pages dropped because neither a ring
	// frame nor a free frame was available at once.
	DroppedNoFrame uint64
	// DroppedNoIO counts hinted pages dropped because every I/O slot was in
	// use (prefetch never queues behind demand faults).
	DroppedNoIO uint64
	// Errors counts prefetch reads that failed; the scan's own fault reports
	// the error.
	Errors uint64
	// QueueLen is the number of queued requests.
	QueueLen int
	// QueueCap is the request queue's capacity.
	QueueCap int
	// Goroutines is the number of prefetch goroutines running.
	Goroutines int64
}

// prefetchCounters are the counters of a Prefetcher, on their own cache lines.
type prefetchCounters struct {
	_          [128]byte
	requests   atomic.Uint64
	pages      atomic.Uint64
	resident   atomic.Uint64
	queueFull  atomic.Uint64
	noFrame    atomic.Uint64
	noIO       atomic.Uint64
	errors     atomic.Uint64
	goroutines atomic.Int64
	_          [128]byte
}

// Prefetcher reads ahead of ring scans (sprint 382 task 3404): a fixed pool of
// goroutines serving a bounded queue of hints issued by [Ring.Prefetch]. A
// prefetched page lands in a frame of the hinting scan's ring (reclaimed from
// the ring or taken from the free list without sweeping), never in a frame
// taken from the shared CLOCK pool by eviction, and is installed exactly as a
// fault installs it (page-table FILLING de-duplication, verified read), with
// usage 1, so the scan's fault finds it resident.
//
// A hint is advisory: a full queue, no frame available at once, or no free I/O
// slot drops it and counts it ([PrefetcherStats]); it never blocks the scan
// and is never an error. A read error is counted and left to the scan's own
// fault; a verification failure fail-stops the Pager exactly as a fault's
// would.
//
// Life cycle: [Prefetcher.Start] starts the goroutines, labelled
// gograph=pagecache-prefetch and store=<PrefetcherConfig.Label>; they exit on
// [Prefetcher.Close] or when Start's context is cancelled. The store stops the prefetcher first in its Close
// sequence (§15.8).
//
// Prefetcher is safe for concurrent use by any number of goroutines, except
// that Start and Close are called once each by the store's owner goroutine
// (Close is idempotent and may follow a failed or missing Start).
type Prefetcher struct {
	pager   *Pager
	workers int
	queue   chan prefetchRequest
	label   string // pprof "store" label

	stats prefetchCounters

	mu      sync.Mutex // serialises Start and Close
	started atomic.Bool
	closed  atomic.Bool
	stop    chan struct{} // closed by Close
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewPrefetcher returns a stopped prefetcher over cfg.Pager. It fails with an
// error wrapping [ErrInvalidConfig] for a missing Pager or a worker count or
// queue capacity out of range.
func NewPrefetcher(cfg *PrefetcherConfig) (*Prefetcher, error) {
	switch {
	case cfg == nil:
		return nil, fmt.Errorf("%w: nil prefetcher configuration", ErrInvalidConfig)
	case cfg.Pager == nil:
		return nil, fmt.Errorf("%w: prefetcher needs a pager", ErrInvalidConfig)
	}
	workers := cfg.Workers
	if workers == 0 {
		workers = DefaultPrefetchWorkers
	}
	if workers < 0 || workers > MaxPrefetchWorkers {
		return nil, fmt.Errorf("%w: prefetch workers %d not in [1, %d]", ErrInvalidConfig, cfg.Workers, MaxPrefetchWorkers)
	}
	queueLen := cfg.QueueLen
	if queueLen == 0 {
		queueLen = DefaultPrefetchQueue
	}
	if queueLen < 0 || queueLen > MaxPrefetchQueue {
		return nil, fmt.Errorf("%w: prefetch queue %d not in [1, %d]", ErrInvalidConfig, cfg.QueueLen, MaxPrefetchQueue)
	}
	return &Prefetcher{
		pager:   cfg.Pager,
		workers: workers,
		queue:   make(chan prefetchRequest, queueLen),
		label:   storeLabel(cfg.Label),
		stop:    make(chan struct{}),
	}, nil
}

// Start starts the prefetch goroutines. They exit when ctx is cancelled or on
// Close. Start fails with [ErrClosed] after Close and with an error wrapping
// [ErrInvalidConfig] when called twice.
func (pf *Prefetcher) Start(ctx context.Context) error {
	pf.mu.Lock()
	defer pf.mu.Unlock()
	switch {
	case pf.closed.Load():
		return ErrClosed
	case pf.started.Load():
		return fmt.Errorf("%w: prefetcher already started", ErrInvalidConfig)
	}
	ctx, cancel := context.WithCancel(ctx)
	pf.cancel = cancel
	for i := range pf.workers {
		pf.startWorker(ctx, i)
	}
	pf.started.Store(true)
	return nil
}

// startWorker starts prefetch goroutine i.
func (pf *Prefetcher) startWorker(ctx context.Context, i int) {
	pf.wg.Add(1)
	go pprof.Do(ctx, pprof.Labels("gograph", "pagecache-prefetch", "worker", strconv.Itoa(i), "store", pf.label), func(ctx context.Context) {
		defer pf.wg.Done()
		returned := false
		defer func() {
			// A read of the host's file system has ended this goroutine with runtime.Goexit. The
			// hint is lost, as after a failed read, and another goroutine serves the next ones
			// (rmp #4150). A panic ends the process, so it is not looked for.
			if !returned {
				pf.stats.errors.Add(1)
				pf.startWorker(ctx, i)
			}
		}()
		pf.loop(ctx)
		returned = true
	})
}

// Close stops the prefetch goroutines, waits for them to exit (a read in
// progress completes first), and discards the queued hints. Close is
// idempotent.
func (pf *Prefetcher) Close() {
	pf.mu.Lock()
	if pf.closed.Swap(true) {
		pf.mu.Unlock()
		return
	}
	close(pf.stop)
	if pf.cancel != nil {
		pf.cancel()
	}
	pf.mu.Unlock()
	pf.wg.Wait()
	for {
		select {
		case req := <-pf.queue:
			pf.stats.queueFull.Add(req.count)
		default:
			return
		}
	}
}

// Stats returns a snapshot of the prefetcher's counters.
func (pf *Prefetcher) Stats() PrefetcherStats {
	return PrefetcherStats{
		Requests:         pf.stats.requests.Load(),
		Pages:            pf.stats.pages.Load(),
		Resident:         pf.stats.resident.Load(),
		DroppedQueueFull: pf.stats.queueFull.Load(),
		DroppedNoFrame:   pf.stats.noFrame.Load(),
		DroppedNoIO:      pf.stats.noIO.Load(),
		Errors:           pf.stats.errors.Load(),
		QueueLen:         len(pf.queue),
		QueueCap:         cap(pf.queue),
		Goroutines:       pf.stats.goroutines.Load(),
	}
}

// enqueue offers req to the queue without blocking and reports whether it was
// accepted. A request is dropped, and its pages counted, when the prefetcher
// is not running or the queue is full.
func (pf *Prefetcher) enqueue(req prefetchRequest) bool {
	if !pf.started.Load() || pf.closed.Load() {
		pf.stats.queueFull.Add(req.count)
		return false
	}
	select {
	case pf.queue <- req:
		pf.stats.requests.Add(1)
		return true
	default:
		pf.stats.queueFull.Add(req.count)
		return false
	}
}

// loop is one prefetch goroutine.
func (pf *Prefetcher) loop(ctx context.Context) {
	pf.stats.goroutines.Add(1)
	defer pf.stats.goroutines.Add(-1)
	for {
		select {
		case <-ctx.Done():
			return
		case <-pf.stop:
			return
		case req := <-pf.queue:
			pf.serve(ctx, req)
		}
	}
}

// serve reads the pages of req in order. It stops at the first page it must
// drop for want of a frame or an I/O slot (the rest would be dropped for the
// same reason), when the ring is closed, or on cancellation.
func (pf *Prefetcher) serve(ctx context.Context, req prefetchRequest) {
	for i := range req.count {
		if ctx.Err() != nil || req.ring.closed.Load() {
			return
		}
		switch pf.pager.prefetch(req.ring, req.kind, req.first+i) {
		case prefetchRead:
			pf.stats.pages.Add(1)
		case prefetchResident:
			pf.stats.resident.Add(1)
		case prefetchFailed:
			pf.stats.errors.Add(1)
		case prefetchNoFrame:
			pf.stats.noFrame.Add(req.count - i)
			return
		case prefetchNoIO:
			pf.stats.noIO.Add(req.count - i)
			return
		case prefetchStopped:
			return
		}
	}
}

// prefetchResult is the outcome of one prefetched page.
type prefetchResult uint8

const (
	prefetchRead     prefetchResult = iota // read and installed
	prefetchResident                       // already resident or being read
	prefetchFailed                         // the read failed
	prefetchNoFrame                        // no ring or free frame at once
	prefetchNoIO                           // no free I/O slot
	prefetchStopped                        // ring closed or Pager failed
)

// prefetch reads page of data file k into a frame of ring r, unless it is
// already resident, with the fault path's de-duplication and verification. It
// never waits: the I/O slot and the frame are taken only when available at
// once. The installed frame has usage 1 (a ring access) and is recorded in the
// ring slot it was taken for.
func (p *Pager) prefetch(r *Ring, k pagefile.FileKind, page uint64) prefetchResult {
	if p.Err() != nil {
		return prefetchStopped
	}
	file, b, err := p.file(k, page)
	if err != nil {
		return prefetchFailed
	}
	fileIdx := uint8(k)
	if _, ok := p.pages.Lookup(fileIdx, page); ok {
		return prefetchResident
	}
	ioSlot, ok := p.tryAcquireSlot()
	if !ok {
		return prefetchNoIO
	}
	defer p.releaseSlot(ioSlot)
	f, slot, ok := r.tryAcquire()
	if !ok {
		if r.closed.Load() {
			return prefetchStopped
		}
		return prefetchNoFrame
	}
	bound, filled := false, false
	defer func() { // also when the read panics, or ends the goroutine
		if filled {
			return
		}
		if bound {
			p.pages.Unbind(fileIdx, page, f)
		}
		p.drop(f, r, slot)
	}()
	// FILLING before the page-table entry is visible, as in fault: a
	// concurrent faulter that finds the entry waits for this read
	// ([FrameTable.Holds]) instead of spinning on a FREE frame.
	p.frames.SetFrameState(f, FrameFilling)
	if _, bound, err = p.pages.Bind(fileIdx, page, f); err != nil {
		return prefetchFailed
	}
	if !bound {
		return prefetchResident
	}
	if err := p.fillSlot(ioSlot, f, file, k, page); err != nil {
		return prefetchFailed
	}
	p.frames.Bind(f, b)
	p.frames.SetFrameState(f, FrameBound)
	p.frames.touchOnce(f)
	p.frames.ExclusiveRelease(f)
	r.put(slot, f, b)
	filled = true
	return prefetchRead
}
