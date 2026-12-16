package pagecache

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

func TestPrefetcherConfig(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 16})
	tests := []struct {
		name string
		cfg  *PrefetcherConfig
	}{
		{"nil", nil},
		{"no pager", &PrefetcherConfig{}},
		{"too many workers", &PrefetcherConfig{Pager: c.pager, Workers: MaxPrefetchWorkers + 1}},
		{"negative workers", &PrefetcherConfig{Pager: c.pager, Workers: -1}},
		{"queue too long", &PrefetcherConfig{Pager: c.pager, QueueLen: MaxPrefetchQueue + 1}},
		{"negative queue", &PrefetcherConfig{Pager: c.pager, QueueLen: -1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewPrefetcher(tc.cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	pf, err := NewPrefetcher(&PrefetcherConfig{Pager: c.pager})
	if err != nil {
		t.Fatal(err)
	}
	if s := pf.Stats(); s.QueueCap != DefaultPrefetchQueue || s.Goroutines != 0 {
		t.Fatalf("defaults %+v", s)
	}
	pf.Close()
	if err := pf.Start(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("Start after Close = %v", err)
	}
}

// prefetchCache is a cache with a started prefetcher and a BulkRead ring.
func prefetchCache(t *testing.T, workers, queue int) (*cache, *Prefetcher, *Ring) {
	t.Helper()
	c := newCache(t, cacheOpts{frames: 128}) // ring = 16
	pf, err := NewPrefetcher(&PrefetcherConfig{Pager: c.pager, Workers: workers, QueueLen: queue})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pf.Close) // registered after newCache's: runs first (§15.8)
	r, err := NewRing(&RingConfig{Pager: c.pager, Evictor: c.ev, Strategy: BulkRead, Prefetcher: pf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)
	for page := uint64(2); page < 64; page++ {
		c.file.putPage(page, nodePage(page, 1, page))
	}
	return c, pf, r
}

// TestPrefetchReadsAhead: hinted pages become resident in ring frames with
// usage 1, and the scan's faults then hit.
func TestPrefetchReadsAhead(t *testing.T) {
	c, pf, r := prefetchCache(t, 2, 8)
	if r.Prefetch(kNodes, 2, 0) {
		t.Fatal("empty hint accepted")
	}
	if r.Prefetch(kNodes, 2, 8) {
		t.Fatal("hint accepted before Start")
	}
	if pf.Stats().DroppedQueueFull != 8 {
		t.Fatalf("dropped %d", pf.Stats().DroppedQueueFull)
	}
	if err := pf.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := pf.Start(context.Background()); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("second Start = %v", err)
	}
	if !r.Prefetch(kNodes, 2, 100) { // clamped to half the ring: 8 pages
		t.Fatal("hint refused")
	}
	waitFor(t, "prefetch", func() bool { return pf.Stats().Pages == 8 })
	ctx := ctxT(t)
	for page := uint64(2); page < 10; page++ {
		f, ok := c.pages.Lookup(uint8(kNodes), page)
		if !ok {
			t.Fatalf("page %d not prefetched", page)
		}
		if s := c.frames.State(f); s.Usage() != 1 || s.Exclusive() || s.FrameState() != FrameBound {
			t.Fatalf("prefetched frame state %#x", uint64(s))
		}
		g, err := r.Fault(ctx, kNodes, page)
		if err != nil || g != f || c.word(g, tagWord) != page {
			t.Fatalf("scan fault of page %d: frame %d err %v", page, g, err)
		}
	}
	if _, ok := c.pages.Lookup(uint8(kNodes), 10); ok {
		t.Fatal("hint not clamped to half the ring")
	}
	st := c.pager.Stats()
	if st.Faults != 0 || st.Hits != 8 || st.PagesRead != 8 {
		t.Fatalf("pager stats %+v", st)
	}
	// A second hint of resident pages counts them as resident.
	r.Prefetch(kNodes, 2, 4)
	waitFor(t, "resident count", func() bool { return pf.Stats().Resident == 4 })
}

// TestPrefetchBoundedQueue: with the worker blocked in a read, hints beyond
// the queue capacity are dropped and counted, never queued without bound and
// never blocking the scan.
func TestPrefetchBoundedQueue(t *testing.T) {
	c, pf, r := prefetchCache(t, 1, 2)
	gate := make(chan struct{})
	reading := make(chan struct{}, 1)
	c.file.readHook = func(int64) {
		select {
		case reading <- struct{}{}:
		default:
		}
		<-gate
	}
	if err := pf.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.Prefetch(kNodes, 2, 1)
	<-reading // the only worker is inside a read
	accepted := 0
	within(t, "hints on a full queue", func() {
		for i := range uint64(10) {
			if r.Prefetch(kNodes, 20+i, 1) {
				accepted++
			}
		}
	})
	if accepted != 2 || pf.Stats().QueueLen != 2 || pf.Stats().DroppedQueueFull != 8 {
		t.Fatalf("accepted %d, stats %+v", accepted, pf.Stats())
	}
	close(gate)
	waitFor(t, "queue drained", func() bool { return pf.Stats().Pages == 3 })
}

// TestPrefetchDropsWithoutIOSlot: prefetch never queues behind demand I/O.
func TestPrefetchDropsWithoutIOSlot(t *testing.T) {
	c, pf, r := prefetchCache(t, 1, 8)
	held := make([]uint32, 0, c.pager.Stats().IOSlots)
	for range c.pager.Stats().IOSlots {
		s, ok := c.pager.tryAcquireSlot()
		if !ok {
			t.Fatal("slot")
		}
		held = append(held, s)
	}
	if err := pf.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.Prefetch(kNodes, 2, 4)
	waitFor(t, "drop", func() bool { return pf.Stats().DroppedNoIO == 4 })
	for _, s := range held {
		c.pager.releaseSlot(s)
	}
	if pf.Stats().Pages != 0 || c.pager.Stats().PagesRead != 0 {
		t.Fatal("prefetch read without a slot")
	}
}

// TestPrefetchExits: the workers exit on Close and on cancellation of
// Start's context; Close discards queued hints and counts them.
func TestPrefetchExits(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		_, pf, _ := prefetchCache(t, 3, 8)
		ctx, cancel := context.WithCancel(context.Background())
		if err := pf.Start(ctx); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "workers", func() bool { return pf.Stats().Goroutines == 3 })
		cancel()
		waitFor(t, "workers to exit on cancellation", func() bool { return pf.Stats().Goroutines == 0 })
	})
	t.Run("close", func(t *testing.T) {
		c, pf, r := prefetchCache(t, 1, 8)
		gate := make(chan struct{})
		reading := make(chan struct{}, 1)
		c.file.readHook = func(int64) {
			select {
			case reading <- struct{}{}:
			default:
			}
			<-gate
		}
		if err := pf.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		r.Prefetch(kNodes, 2, 1)
		<-reading
		r.Prefetch(kNodes, 30, 3) // queued behind the blocked read
		closed := make(chan struct{})
		go func() {
			pf.Close()
			close(closed)
		}()
		close(gate) // the read in progress completes first
		<-closed
		if s := pf.Stats(); s.Goroutines != 0 || s.QueueLen != 0 {
			t.Fatalf("after Close %+v", s)
		}
		if r.Prefetch(kNodes, 40, 1) {
			t.Fatal("hint accepted after Close")
		}
		pf.Close()
	})
	t.Run("closed ring", func(t *testing.T) {
		c, pf, r := prefetchCache(t, 1, 8)
		r.Close()
		if err := pf.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		if r.Prefetch(kNodes, 2, 4) {
			t.Fatal("hint of a closed ring accepted")
		}
		if c.pager.Stats().PagesRead != 0 {
			t.Fatal("closed ring prefetched")
		}
	})
}

// TestPrefetchFillingBeforeVisible is the FILLING-order check (3436 NOTE
// 4708): when a prefetched page's page-table entry is visible, its frame is
// already FILLING under X, so a concurrent fault parks on the read instead of
// spinning on a FREE frame; the fault then returns the prefetched frame.
func TestPrefetchFillingBeforeVisible(t *testing.T) {
	c, pf, r := prefetchCache(t, 1, 8)
	gate := make(chan struct{})
	reading := make(chan struct{}, 1)
	c.file.readHook = func(int64) {
		select {
		case reading <- struct{}{}:
		default:
		}
		<-gate
	}
	if err := pf.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.Prefetch(kNodes, 5, 1)
	<-reading
	f, ok := c.pages.Lookup(uint8(kNodes), 5)
	if !ok {
		t.Fatal("prefetch entry not visible during its read")
	}
	if s := c.frames.State(f); s.FrameState() != FrameFilling || !s.Exclusive() {
		t.Fatalf("prefetch frame state %#x during the read", uint64(s))
	}
	if !c.frames.Holds(f, MakeBinding(uint8(kNodes), 5)) {
		t.Fatal("a faulter would not wait on the prefetch read")
	}
	got := make(chan uint32, 1)
	go func() {
		g, err := c.pager.Fault(ctxT(t), kNodes, 5)
		if err != nil {
			t.Error(err)
		}
		got <- g
	}()
	waitFor(t, "faulter parked on the prefetch read", func() bool { return c.frames.State(f).Waiters() })
	close(gate)
	if g := <-got; g != f {
		t.Fatalf("fault returned frame %d, prefetch filled %d", g, f)
	}
	if c.file.reads.Load() != 1 {
		t.Fatalf("%d reads, want the prefetch's only", c.file.reads.Load())
	}
}

// TestPrefetchCorruptPage: a prefetched page that fails verification
// fail-stops the Pager exactly as a fault's would.
func TestPrefetchCorruptPage(t *testing.T) {
	c, pf, r := prefetchCache(t, 1, 8)
	img := nodePage(7, 1, 7)
	img[100] ^= 0xFF
	c.file.putPage(7, img)
	if err := pf.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.Prefetch(kNodes, 7, 1)
	waitFor(t, "prefetch error", func() bool { return pf.Stats().Errors == 1 })
	if !errors.Is(c.pager.Err(), pagefile.ErrCorrupt) {
		t.Fatalf("pager err = %v", c.pager.Err())
	}
	if _, ok := c.pages.Lookup(uint8(kNodes), 7); ok {
		t.Fatal("corrupt prefetched page left mapped")
	}
}
