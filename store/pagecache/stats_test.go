package pagecache

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// recordingBackend collects counter deltas and the latest gauges.
type recordingBackend struct {
	mu       sync.Mutex
	counters map[string]uint64
	gauges   map[string]float64
}

func newRecordingBackend() *recordingBackend {
	return &recordingBackend{counters: map[string]uint64{}, gauges: map[string]float64{}}
}

func (b *recordingBackend) IncCounter(name string, d uint64) {
	b.mu.Lock()
	b.counters[name] += d
	b.mu.Unlock()
}
func (b *recordingBackend) ObserveLatency(string, time.Duration) {}
func (b *recordingBackend) SetGauge(name string, v float64) {
	b.mu.Lock()
	b.gauges[name] = v
	b.mu.Unlock()
}
func (b *recordingBackend) IncCounterLabelled(name string, l metrics.Labels, d uint64) {
	b.IncCounter(name+"{"+l.Key()+"}", d)
}
func (b *recordingBackend) ObserveLatencyLabelled(string, metrics.Labels, time.Duration) {}
func (b *recordingBackend) SetGaugeLabelled(name string, l metrics.Labels, v float64) {
	b.SetGauge(name+"{"+l.Key()+"}", v)
}

func (b *recordingBackend) counter(name string) uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.counters[name]
}

func (b *recordingBackend) gauge(name string) (float64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, ok := b.gauges[name]
	return v, ok
}

// TestMetricsExporter: counters are published as deltas (a second Publish
// with no activity emits nothing), gauges as current values, and the
// snapshot agrees with the component counters.
func TestMetricsExporter(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 8})
	pf, err := NewPrefetcher(&PrefetcherConfig{Pager: c.pager, Workers: 1, QueueLen: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer pf.Close()
	if _, err := NewMetricsExporter(nil, c.ev, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatal(err)
	}
	other := newCache(t, cacheOpts{frames: 8})
	if _, err := NewMetricsExporter(c.pager, other.ev, nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatal(err)
	}
	m, err := NewMetricsExporter(c.pager, c.ev, pf)
	if err != nil {
		t.Fatal(err)
	}
	rb := newRecordingBackend()
	metrics.SetBackend(rb)
	t.Cleanup(func() { metrics.SetBackend(nil) })

	ctx := ctxT(t)
	c.file.putPage(2, nodePage(2, 1, 2))
	f, err := c.pager.Fault(ctx, kNodes, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.pager.Fault(ctx, kNodes, 2); err != nil {
		t.Fatal(err)
	}
	c.dirty(t, f, 1, 1)
	if err := c.pager.WriteBack(ctx, f); err != nil {
		t.Fatal(err)
	}
	c.frames.Pin(f)
	s := m.Publish()
	if s.Pager.Hits != 1 || s.Pager.Faults != 1 || s.HitRatio() != 0.5 || s.Census.Resident != 1 || s.Census.Pinned != 1 {
		t.Fatalf("snapshot %+v", s)
	}
	want := map[string]uint64{
		metricHits:         1,
		metricFaults:       1,
		metricBytesRead:    pagefile.PageSize,
		metricBytesWritten: pagefile.PageSize,
		metricFlushes:      1,
	}
	for name, v := range want {
		if got := rb.counter(name); got != v {
			t.Errorf("%s = %d, want %d", name, got, v)
		}
	}
	for name, v := range map[string]float64{
		metricCapacity: 8, metricSize: 1, metricHitRatio: 0.5, metricPinned: 1, metricDirty: 0,
		metricIOSlotsCapacity: DefaultMaxConcurrentIO, metricPrefetchQueueCap: 4,
	} {
		if got, ok := rb.gauge(name); !ok || got != v {
			t.Errorf("gauge %s = %v (%v), want %v", name, got, ok, v)
		}
	}
	m.Publish()
	if rb.counter(metricHits) != 1 || rb.counter(metricFaults) != 1 {
		t.Fatal("an idle Publish re-emitted counters")
	}
	if _, err := c.pager.Fault(ctx, kNodes, 2); err != nil {
		t.Fatal(err)
	}
	m.Publish()
	if rb.counter(metricHits) != 2 {
		t.Fatalf("hits after one more hit: %d", rb.counter(metricHits))
	}
	c.frames.Unpin(f)
}

// TestHitCounterConcurrency: the striped hit counter loses no increment under
// concurrent hits at the published concurrency levels.
func TestHitCounterConcurrency(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 4})
	if _, err := c.pager.Fault(ctxT(t), kNodes, 2); err != nil {
		t.Fatal(err)
	}
	var total uint64
	for _, n := range concurrencyLevels {
		var wg sync.WaitGroup
		for range n {
			wg.Go(func() {
				for range 4 {
					if _, err := c.pager.Fault(context.Background(), kNodes, 2); err != nil {
						t.Error(err)
					}
				}
			})
		}
		wg.Wait()
		total += uint64(4 * n)
		if got := c.pager.Stats().Hits; got != total {
			t.Fatalf("%d goroutines: hits %d, want %d", n, got, total)
		}
	}
}

// TestCloseOrdering builds the whole cache on a budget, runs work through
// every component, and closes in the store's order (§15.8): prefetcher,
// evictor, pager, frame table, page table, arena. Every goroutine exits,
// every budget reservation is returned, later calls fail cleanly, and every
// Close is idempotent.
func TestCloseOrdering(t *testing.T) {
	const frames = 64
	budget, err := memtrack.NewBudget(64<<20, frames*pagefile.PageSize)
	if err != nil {
		t.Fatal(err)
	}
	acct, err := budget.Account("pagecache")
	if err != nil {
		t.Fatal(err)
	}
	a, err := NewArena(budget.PageCacheBytes(), pagefile.PageSize)
	if err != nil {
		t.Fatal(err)
	}
	ft, err := NewFrameTable(frames, acct)
	if err != nil {
		t.Fatal(err)
	}
	pt, err := NewPageTable(int(pagefile.FileKindUndo)+1, acct)
	if err != nil {
		t.Fatal(err)
	}
	ev, err := NewEvictor(&EvictorConfig{Frames: ft, Pages: pt, Acct: acct, WriteBackWorkers: 2, Reserve: 4})
	if err != nil {
		t.Fatal(err)
	}
	file := &memFile{}
	for p := uint64(2); p < 200; p++ {
		file.putPage(p, nodePage(p, 1, p))
	}
	p, err := NewPager(&PagerConfig{
		Arena: a, Frames: ft, Pages: pt, Source: ev, WAL: &fakeWAL{}, Acct: acct,
		Files: map[pagefile.FileKind]pagefile.File{kNodes: file},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ev.Start(p); err != nil {
		t.Fatal(err)
	}
	pf, err := NewPrefetcher(&PrefetcherConfig{Pager: p, Workers: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := pf.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	r, err := NewRing(&RingConfig{Pager: p, Evictor: ev, Strategy: BulkRead, Prefetcher: pf})
	if err != nil {
		t.Fatal(err)
	}
	ctx := ctxT(t)
	for page := uint64(2); page < 200; page++ {
		if page%4 == 2 {
			r.Prefetch(kNodes, page, 4)
		}
		if _, err := r.Fault(ctx, kNodes, page); err != nil {
			t.Fatal(err)
		}
		if page%3 == 0 {
			f, err := p.LatchExclusive(ctx, kNodes, page/3)
			if err != nil {
				t.Fatal(err)
			}
			ft.MarkDirty(f, page)
			ft.ExclusiveRelease(f)
		}
	}
	if used := a.Bytes() + acct.Used(); used > budget.Total() {
		t.Fatalf("arena + metadata %d exceeds the budget %d", used, budget.Total())
	}

	r.Close()
	pf.Close()
	pf.Close()
	if g := pf.Stats().Goroutines; g != 0 {
		t.Fatalf("%d prefetch goroutines after Close", g)
	}
	ev.Close()
	ev.Close()
	if g := ev.Stats().Goroutines; g != 0 {
		t.Fatalf("%d evictor goroutines after Close", g)
	}
	if _, err := ev.AcquireFree(ctx); !errors.Is(err, ErrClosed) {
		t.Fatalf("AcquireFree after Close = %v", err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	ft.Close()
	ft.Close()
	pt.Close()
	if acct.Used() != 0 {
		t.Fatalf("%d bytes still reserved after Close", acct.Used())
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
}
