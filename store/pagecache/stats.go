package pagecache

import (
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Page-cache metrics (sprint 382 task 3407, catalogue need N24;
// docs/research/sprint-382/phase2-gap-analysis.md §7.1, §7.2).
//
// Every event is counted in this package with atomics, never through the
// metrics backend on the hot path: a backend emission is an atomic pointer
// load, a type assertion and a registry lookup, too dear for a cache hit.
// [MetricsExporter.Publish] reads the counters and emits them through
// internal/metrics: counters as deltas since the previous publication,
// utilisation as gauges. The store calls Publish on its metrics interval.

// Metric names (docs/metrics.md naming: dotted package path, lower case).
const (
	// Counters.
	metricHits             = "store.pagecache.hits"
	metricFaults           = "store.pagecache.faults"
	metricBytesRead        = "store.pagecache.bytes_read"
	metricBytesWritten     = "store.pagecache.bytes_written"
	metricFlushes          = "store.pagecache.flushes"
	metricWriteErrors      = "store.pagecache.write.errors"
	metricEvictions        = "store.pagecache.evictions" // {state}
	metricCooperative      = "store.pagecache.evictions.cooperative"
	metricRingReclaims     = "store.pagecache.ring.reclaims"
	metricRingWriteBacks   = "store.pagecache.ring.writebacks"
	metricAcquireBlocked   = "store.pagecache.acquire.blocked"
	metricIOBlocked        = "store.pagecache.io.blocked"
	metricExhausted        = "store.pagecache.exhausted"
	metricChecksumFailures = "store.pagecache.checksum_failures"
	metricWriteBackErrors  = "store.pagecache.writeback.errors"
	metricPrefetchRequests = "store.pagecache.prefetch.requests"
	metricPrefetchPages    = "store.pagecache.prefetch.pages"
	metricPrefetchResident = "store.pagecache.prefetch.resident"
	metricPrefetchDropped  = "store.pagecache.prefetch.dropped_pages" // {reason}
	metricPrefetchErrors   = "store.pagecache.prefetch.errors"

	// Gauges.
	metricCapacity         = "store.pagecache.capacity"
	metricSize             = "store.pagecache.size"
	metricHitRatio         = "store.pagecache.hit_ratio"
	metricFree             = "store.pagecache.free"
	metricDirty            = "store.pagecache.dirty"
	metricPinned           = "store.pagecache.pinned"
	metricReserve          = "store.pagecache.reserve"
	metricWriteBackFlight  = "store.pagecache.writeback.in_flight"
	metricIOSlotsCapacity  = "store.pagecache.io.slots.capacity"
	metricIOSlotsInUse     = "store.pagecache.io.slots.in_use"
	metricPrefetchQueue    = "store.pagecache.prefetch.queue.size"
	metricPrefetchQueueCap = "store.pagecache.prefetch.queue.capacity"
	metricGoroutines       = "store.pagecache.goroutines" // {component}
)

// Label sets, built once from closed value sets (internal/metrics Labels).
var (
	labelsClean              = metrics.NewLabels(metrics.Label{Name: "state", Value: "clean"})
	labelsDirty              = metrics.NewLabels(metrics.Label{Name: "state", Value: "dirty"})
	labelsQueueFull          = metrics.NewLabels(metrics.Label{Name: "reason", Value: "queue_full"})
	labelsNoFrame            = metrics.NewLabels(metrics.Label{Name: "reason", Value: "no_frame"})
	labelsNoIO               = metrics.NewLabels(metrics.Label{Name: "reason", Value: "no_io_slot"})
	labelsGoroutinesEvictor  = metrics.NewLabels(metrics.Label{Name: "component", Value: "evictor"})
	labelsGoroutinesPrefetch = metrics.NewLabels(metrics.Label{Name: "component", Value: "prefetch"})
)

// pagerCounters are the slow-path counters of a Pager (one per miss, read,
// write or wait), on their own cache lines.
type pagerCounters struct {
	_                 [128]byte
	faults            atomic.Uint64
	pagesRead         atomic.Uint64
	pagesWritten      atomic.Uint64
	writeErrors       atomic.Uint64
	checksumFailures  atomic.Uint64
	ioWaits           atomic.Uint64
	ringWriteBacks    atomic.Uint64
	ringDirtyReclaims atomic.Uint64
	_                 [128]byte
}

// Striped hit counter geometry: 32 shards of one 128-byte line each, chosen
// by the calling goroutine's stack address (the shard selector measured in
// internal/metrics/prometheus/striped.go, rmp #2698: a shared atomic scaled
// 0.17x from 1 to 8 goroutines, random shards 0.40x, stack-address shards
// converge per goroutine).
const (
	hitShardBits   = 5
	hitShards      = 1 << hitShardBits
	hitStackShift  = 11
	hitFibMul      = 0x9E3779B97F4A7C15
	hitShardPadded = 128
)

// hitShard is one shard of a stripedCounter, alone on its cache line.
type hitShard struct {
	n atomic.Uint64
	_ [hitShardPadded - 8]byte
}

// stripedCounter is a monotonic counter for the cache-hit path: an increment
// touches one of hitShards cache lines, so concurrent hits on different cores
// do not serialise on one line (CLAUDE.md: no lock and no shared hot word on
// the hit path). It is safe for concurrent use.
type stripedCounter struct {
	shards [hitShards]hitShard
}

// inc adds one to the counter.
func (c *stripedCounter) inc() {
	// The address of x identifies the calling goroutine's stack; it is used as
	// an integer hint only and never converted back to a pointer, so a stack
	// move changes the preferred shard and nothing else.
	var x byte
	base := uint64(uintptr(unsafe.Pointer(&x)) >> hitStackShift) //nolint:gosec // G103: address sampled as an integer hint; never dereferenced.
	c.shards[(base*hitFibMul)>>(64-hitShardBits)].n.Add(1)
}

// add adds n to the counter, on the shard [stripedCounter.inc] would choose.
func (c *stripedCounter) add(n uint64) {
	var x byte
	base := uint64(uintptr(unsafe.Pointer(&x)) >> hitStackShift) //nolint:gosec // G103: address sampled as an integer hint; never dereferenced.
	c.shards[(base*hitFibMul)>>(64-hitShardBits)].n.Add(n)
}

// load returns the sum of every shard.
func (c *stripedCounter) load() uint64 {
	var n uint64
	for i := range c.shards {
		n += c.shards[i].n.Load()
	}
	return n
}

// PagerStats is a snapshot of a [Pager]'s counters. It is a plain value.
// Counters are cumulative since NewPager; IOSlotsInUse is instantaneous.
//
// Hits counts [Pager.Fault] and [Ring.Fault] calls (and the faults inside
// [Pager.ReadPage]) that found the page resident, including those that waited
// for a concurrent read of the page; Faults counts those that read the page
// themselves. Callers that look pages up in the page table directly (B+tree
// optimistic descent) are not counted.
type PagerStats struct {
	// Hits counts faults that found the page resident.
	Hits uint64
	// Faults counts faults that read the page from its data file.
	Faults uint64
	// PagesRead counts page reads of every origin (faults and prefetch).
	PagesRead uint64
	// PagesWritten counts page writes completed by [Pager.WriteBack] (the
	// evictor's write-back workers, rings, and the checkpoint).
	PagesWritten uint64
	// WriteErrors counts failed page writes (ENOSPC included).
	WriteErrors uint64
	// ChecksumFailures counts pages that failed their checksum or structural
	// verification when read; each one fail-stopped the Pager.
	ChecksumFailures uint64
	// IOWaits counts data-file reads and writes that waited for an I/O slot.
	IOWaits uint64
	// RingWriteBacks counts dirty ring frames written back by their ring.
	RingWriteBacks uint64
	// RingDirtyReclaims counts ring frames reclaimed after such a write-back.
	RingDirtyReclaims uint64
	// IOSlots is the capacity of the I/O admission limiter.
	IOSlots int
	// IOSlotsInUse is the number of I/O slots held.
	IOSlotsInUse int
}

// Stats returns a snapshot of the Pager's counters. It takes no lock.
func (p *Pager) Stats() PagerStats {
	return PagerStats{
		Hits:              p.hits.load(),
		Faults:            p.stats.faults.Load(),
		PagesRead:         p.stats.pagesRead.Load(),
		PagesWritten:      p.stats.pagesWritten.Load(),
		WriteErrors:       p.stats.writeErrors.Load(),
		ChecksumFailures:  p.stats.checksumFailures.Load(),
		IOWaits:           p.stats.ioWaits.Load(),
		RingWriteBacks:    p.stats.ringWriteBacks.Load(),
		RingDirtyReclaims: p.stats.ringDirtyReclaims.Load(),
		IOSlots:           cap(p.slots),
		IOSlotsInUse:      cap(p.slots) - len(p.slots),
	}
}

// FrameCensus is an instantaneous count of the frames of a [FrameTable] by
// state. It is a plain value; the counts are taken frame by frame without a
// global lock, so they are approximate under concurrent change.
type FrameCensus struct {
	// Frames is the number of frames (the cache capacity in frames).
	Frames uint32
	// Resident counts BOUND frames (frames holding a page).
	Resident int64
	// Dirty counts dirty frames.
	Dirty int64
	// Pinned counts frames holding at least one pin.
	Pinned int64
}

// Census counts the table's frames by state with one atomic load per frame.
// It is O(frames) and meant for metrics publication, not for hot paths.
func (t *FrameTable) Census() FrameCensus {
	c := FrameCensus{Frames: t.NumFrames()}
	for i := range t.state {
		s := t.state[i].Load()
		if s&frameStateMask == boundState {
			c.Resident++
		}
		if s&bitDirty != 0 {
			c.Dirty++
		}
		if s&pinMask != 0 {
			c.Pinned++
		}
	}
	return c
}

// CacheStats is one snapshot of the whole page cache: frame census, Pager,
// Evictor and (when configured) Prefetcher counters. It is a plain value.
type CacheStats struct {
	Census   FrameCensus
	Pager    PagerStats
	Evictor  EvictorStats
	Prefetch PrefetcherStats
}

// HitRatio returns Hits / (Hits + Faults) since the Pager was created, and 0
// before the first fault.
func (s *CacheStats) HitRatio() float64 {
	total := s.Pager.Hits + s.Pager.Faults
	if total == 0 {
		return 0
	}
	return float64(s.Pager.Hits) / float64(total)
}

// CleanEvictions returns the evictions of frames that were clean when chosen:
// background and cooperative CLOCK evictions and ring reclaims, excluding the
// frames written back first.
//
// The counters are read one by one, so a snapshot taken during an eviction may
// see its dirty count before its total; the difference saturates at zero.
func (s *CacheStats) CleanEvictions() uint64 {
	e := s.Evictor
	total := e.Evictions + e.CooperativeEvictions + e.Reclaims
	return total - min(total, s.DirtyEvictions())
}

// DirtyEvictions returns the evictions of frames written back first, by the
// evictor's write-back workers or by a ring.
func (s *CacheStats) DirtyEvictions() uint64 {
	return s.Evictor.DirtyEvictions + s.Pager.RingDirtyReclaims
}

// MetricsExporter publishes the page cache's metrics through internal/metrics
// (sprint 382 task 3407): counters as deltas since its previous publication
// and utilisation as gauges, under the store.pagecache.* names. Every cache
// metric of the CLAUDE.md observability mandate is covered: size, capacity,
// hit ratio, evictions, blocked acquires; and for the bounded I/O limiter and
// prefetch queue, size and capacity.
//
// MetricsExporter is safe for concurrent use; Publish calls are serialised by
// an internal mutex. One exporter is created per page cache: two exporters
// over the same cache would publish every counter delta twice.
type MetricsExporter struct {
	pager *Pager
	ev    *Evictor
	pf    *Prefetcher

	mu   sync.Mutex
	last CacheStats // guarded by mu: the counters published last
}

// NewMetricsExporter returns the exporter of the page cache made of pager,
// its evictor ev and, optionally, its prefetcher pf (nil when prefetch is not
// configured). It fails with an error wrapping [ErrInvalidConfig] when pager
// or ev is nil, ev is not pager's frame source, or pf serves another Pager.
func NewMetricsExporter(pager *Pager, ev *Evictor, pf *Prefetcher) (*MetricsExporter, error) {
	switch {
	case pager == nil || ev == nil:
		return nil, fmt.Errorf("%w: metrics exporter needs a pager and its evictor", ErrInvalidConfig)
	case pager.source != FrameSource(ev):
		return nil, fmt.Errorf("%w: exporter evictor is not the pager's frame source", ErrInvalidConfig)
	case pf != nil && pf.pager != pager:
		return nil, fmt.Errorf("%w: exporter prefetcher serves another pager", ErrInvalidConfig)
	}
	return &MetricsExporter{pager: pager, ev: ev, pf: pf}, nil
}

// Snapshot returns the current statistics without publishing them.
func (m *MetricsExporter) Snapshot() CacheStats {
	s := CacheStats{
		Census:  m.pager.frames.Census(),
		Pager:   m.pager.Stats(),
		Evictor: m.ev.Stats(),
	}
	if m.pf != nil {
		s.Prefetch = m.pf.Stats()
	}
	return s
}

// PublishGoroutines emits only the goroutine gauges
// (store.pagecache.goroutines{component=evictor|prefetch}) from the evictor's
// and the prefetcher's live counts. It reads nothing but their counters, so it
// may run after the page cache was closed: the store calls it once the evictor
// and the prefetcher stopped, so the gauges read zero after Close.
func (m *MetricsExporter) PublishGoroutines() {
	m.mu.Lock()
	defer m.mu.Unlock()
	metrics.SetGaugeLabelled(metricGoroutines, labelsGoroutinesEvictor, float64(m.ev.Stats().Goroutines))
	if m.pf != nil {
		metrics.SetGaugeLabelled(metricGoroutines, labelsGoroutinesPrefetch, float64(m.pf.Stats().Goroutines))
	}
}

// Publish takes a snapshot, emits it through the current internal/metrics
// backend, and returns it. Its cost is O(frames) (the frame census) plus a
// fixed number of emissions; the store calls it on its metrics interval, not
// per operation.
func (m *MetricsExporter) Publish() CacheStats {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.Snapshot()
	l := &m.last

	inc := func(name string, cur, prev uint64) {
		if cur > prev {
			metrics.IncCounter(name, cur-prev)
		}
	}
	incL := func(name string, ls metrics.Labels, cur, prev uint64) {
		if cur > prev {
			metrics.IncCounterLabelled(name, ls, cur-prev)
		}
	}

	inc(metricHits, s.Pager.Hits, l.Pager.Hits)
	inc(metricFaults, s.Pager.Faults, l.Pager.Faults)
	inc(metricBytesRead, s.Pager.PagesRead*pagefile.PageSize, l.Pager.PagesRead*pagefile.PageSize)
	inc(metricBytesWritten, s.Pager.PagesWritten*pagefile.PageSize, l.Pager.PagesWritten*pagefile.PageSize)
	inc(metricFlushes, s.Pager.PagesWritten, l.Pager.PagesWritten)
	inc(metricWriteErrors, s.Pager.WriteErrors, l.Pager.WriteErrors)
	incL(metricEvictions, labelsClean, s.CleanEvictions(), l.CleanEvictions())
	incL(metricEvictions, labelsDirty, s.DirtyEvictions(), l.DirtyEvictions())
	inc(metricCooperative, s.Evictor.CooperativeEvictions, l.Evictor.CooperativeEvictions)
	inc(metricRingReclaims, s.Evictor.Reclaims, l.Evictor.Reclaims)
	inc(metricRingWriteBacks, s.Pager.RingWriteBacks, l.Pager.RingWriteBacks)
	inc(metricAcquireBlocked, s.Evictor.BlockedAcquires, l.Evictor.BlockedAcquires)
	inc(metricIOBlocked, s.Pager.IOWaits, l.Pager.IOWaits)
	inc(metricExhausted, s.Evictor.Exhausted, l.Evictor.Exhausted)
	inc(metricChecksumFailures, s.Pager.ChecksumFailures, l.Pager.ChecksumFailures)
	inc(metricWriteBackErrors, s.Evictor.WriteBackErrors, l.Evictor.WriteBackErrors)

	metrics.SetGauge(metricCapacity, float64(s.Census.Frames))
	metrics.SetGauge(metricSize, float64(s.Census.Resident))
	metrics.SetGauge(metricHitRatio, s.HitRatio())
	metrics.SetGauge(metricFree, float64(s.Evictor.FreeFrames))
	metrics.SetGauge(metricDirty, float64(s.Census.Dirty))
	metrics.SetGauge(metricPinned, float64(s.Census.Pinned))
	metrics.SetGauge(metricReserve, float64(s.Evictor.Reserve))
	metrics.SetGauge(metricWriteBackFlight, float64(s.Evictor.WriteBacksInFlight))
	metrics.SetGauge(metricIOSlotsCapacity, float64(s.Pager.IOSlots))
	metrics.SetGauge(metricIOSlotsInUse, float64(s.Pager.IOSlotsInUse))
	metrics.SetGaugeLabelled(metricGoroutines, labelsGoroutinesEvictor, float64(s.Evictor.Goroutines))

	if m.pf != nil {
		inc(metricPrefetchRequests, s.Prefetch.Requests, l.Prefetch.Requests)
		inc(metricPrefetchPages, s.Prefetch.Pages, l.Prefetch.Pages)
		inc(metricPrefetchResident, s.Prefetch.Resident, l.Prefetch.Resident)
		incL(metricPrefetchDropped, labelsQueueFull, s.Prefetch.DroppedQueueFull, l.Prefetch.DroppedQueueFull)
		incL(metricPrefetchDropped, labelsNoFrame, s.Prefetch.DroppedNoFrame, l.Prefetch.DroppedNoFrame)
		incL(metricPrefetchDropped, labelsNoIO, s.Prefetch.DroppedNoIO, l.Prefetch.DroppedNoIO)
		inc(metricPrefetchErrors, s.Prefetch.Errors, l.Prefetch.Errors)
		metrics.SetGauge(metricPrefetchQueue, float64(s.Prefetch.QueueLen))
		metrics.SetGauge(metricPrefetchQueueCap, float64(s.Prefetch.QueueCap))
		metrics.SetGaugeLabelled(metricGoroutines, labelsGoroutinesPrefetch, float64(s.Prefetch.Goroutines))
	}

	m.last = s
	return s
}
