package pagecache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Sprint 382 task 3489 ("Test goroutine leaks and metrics"), proving tasks
// 3402 (CLOCK eviction), 3404 (sequential scan prefetch), 3407 (page-cache
// metrics) and the FPI half of 3472 (storage metrics): every store.pagecache.*
// metric moves under a workload that must move it, the evictor and prefetch
// goroutines carry pprof labels, and every one of them exits on Close.
// Helpers carry the t3489 prefix so they cannot collide with the package's
// other test files.

// t3489Env is one page cache under test, with an optional prefetcher and
// BulkRead ring, and the exporter publishing it into rb.
type t3489Env struct {
	c  *cache
	pf *Prefetcher
	r  *Ring
	m  *MetricsExporter
	rb *recordingBackend
}

// t3489Labelled is the recording backend's key of a labelled series.
func t3489Labelled(name string, l metrics.Labels) string { return name + "{" + l.Key() + "}" }

// t3489Gauge is a gauge expectation: the value published after the workload.
type t3489Gauge struct {
	name string
	ok   func(v float64) bool
	want string
}

func t3489Eq(name string, want float64) t3489Gauge {
	return t3489Gauge{name, func(v float64) bool { return v == want }, fmt.Sprint("== ", want)}
}

func t3489Pos(name string) t3489Gauge {
	return t3489Gauge{name, func(v float64) bool { return v > 0 }, "> 0"}
}

// t3489HoldSlots takes every I/O slot of the pager and returns their release.
func t3489HoldSlots(t *testing.T, p *Pager) func() {
	t.Helper()
	held := make([]uint32, 0, p.Stats().IOSlots)
	for range p.Stats().IOSlots {
		s, ok := p.tryAcquireSlot()
		if !ok {
			t.Fatal("I/O slot not free")
		}
		held = append(held, s)
	}
	return func() {
		for _, s := range held {
			p.releaseSlot(s)
		}
	}
}

// t3489Gate blocks every read (or write) hook until released; entered is
// signalled once per blocked call.
type t3489Gate struct {
	open    chan struct{}
	entered chan struct{}
	once    sync.Once
}

func newT3489Gate() *t3489Gate {
	return &t3489Gate{open: make(chan struct{}), entered: make(chan struct{}, 64)}
}

func (g *t3489Gate) wait() {
	select {
	case g.entered <- struct{}{}:
	default:
	}
	<-g.open
}

func (g *t3489Gate) release() { g.once.Do(func() { close(g.open) }) }

// TestT3489PageCacheMetricsMove proves, metric by metric, that each counter of
// the page cache's exporter grows and each gauge reports the cache's state
// after a workload that must move it. Every row starts from a fresh cache and
// a baseline publication, so a counter that moved belongs to the row's
// workload only.
func TestT3489PageCacheMetricsMove(t *testing.T) {
	cases := []struct {
		name     string
		opts     cacheOpts
		prefetch [2]int // workers, queue length; zero: no prefetcher
		pages    uint64 // pages [2, pages) of the nodes file hold valid images
		// work runs the workload; the returned function (nil for none) runs
		// after the post-workload publication.
		work     func(t *testing.T, e *t3489Env) func()
		counters []string
		gauges   []t3489Gauge
	}{
		{
			name: "hit and fault", opts: cacheOpts{frames: 8}, pages: 8,
			work: func(t *testing.T, e *t3489Env) func() {
				for range 2 {
					if _, err := e.c.pager.Fault(ctxT(t), kNodes, 2); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			},
			counters: []string{metricHits, metricFaults, metricBytesRead},
			gauges:   []t3489Gauge{t3489Eq(metricHitRatio, 0.5), t3489Eq(metricSize, 1), t3489Eq(metricCapacity, 8), t3489Eq(metricFree, 7)},
		},
		{
			name: "write-back", opts: cacheOpts{frames: 8}, pages: 8,
			work: func(t *testing.T, e *t3489Env) func() {
				f, err := e.c.pager.Fault(ctxT(t), kNodes, 2)
				if err != nil {
					t.Fatal(err)
				}
				e.c.dirty(t, f, 1, 1)
				if err := e.c.pager.WriteBack(ctxT(t), f); err != nil {
					t.Fatal(err)
				}
				return nil
			},
			counters: []string{metricBytesWritten, metricFlushes},
			gauges:   []t3489Gauge{t3489Eq(metricDirty, 0)},
		},
		{
			name: "dirty and pinned", opts: cacheOpts{frames: 8}, pages: 8,
			work: func(t *testing.T, e *t3489Env) func() {
				f, err := e.c.pager.Fault(ctxT(t), kNodes, 2)
				if err != nil {
					t.Fatal(err)
				}
				e.c.dirty(t, f, 1, 1)
				e.c.frames.Pin(f)
				return func() { e.c.frames.Unpin(f) }
			},
			gauges: []t3489Gauge{t3489Eq(metricDirty, 1), t3489Eq(metricPinned, 1)},
		},
		{
			name: "write error (ENOSPC)", opts: cacheOpts{frames: 8}, pages: 8,
			work: func(t *testing.T, e *t3489Env) func() {
				f, err := e.c.pager.Fault(ctxT(t), kNodes, 2)
				if err != nil {
					t.Fatal(err)
				}
				e.c.dirty(t, f, 1, 1)
				e.c.file.writeHook = func(int64) error { return syscall.ENOSPC }
				if err := e.c.pager.WriteBack(ctxT(t), f); err == nil {
					t.Fatal("write-back over ENOSPC succeeded")
				}
				return nil
			},
			counters: []string{metricWriteErrors},
			gauges:   []t3489Gauge{t3489Eq(metricDirty, 1)},
		},
		{
			name: "checksum failure", opts: cacheOpts{frames: 8}, pages: 8,
			work: func(t *testing.T, e *t3489Env) func() {
				img := nodePage(5, 1, 5)
				img[100] ^= 0xFF
				e.c.file.putPage(5, img)
				if _, err := e.c.pager.Fault(ctxT(t), kNodes, 5); err == nil {
					t.Fatal("corrupt page faulted without error")
				}
				return nil
			},
			counters: []string{metricChecksumFailures},
		},
		{
			name: "cooperative clean eviction", opts: cacheOpts{frames: 4, reserve: 1}, pages: 16,
			work: func(t *testing.T, e *t3489Env) func() {
				fillCache(t, e.c, 4)
				if _, err := e.c.pager.Fault(ctxT(t), kNodes, 10); err != nil {
					t.Fatal(err)
				}
				return nil
			},
			counters: []string{metricCooperative, t3489Labelled(metricEvictions, labelsClean)},
		},
		{
			name: "background dirty eviction", opts: cacheOpts{frames: 8, reserve: 2, writers: 2}, pages: 16,
			work: func(t *testing.T, e *t3489Env) func() {
				for i, f := range fillCache(t, e.c, 8) {
					e.c.dirty(t, f, uint64(i+1), uint64(i+1))
				}
				if err := e.c.ev.Start(e.c.pager); err != nil {
					t.Fatal(err)
				}
				waitFor(t, "dirty eviction", func() bool { return e.c.ev.Stats().DirtyEvictions > 0 })
				// One write-back goroutine is enough for that; the other may not have run yet.
				waitFor(t, "goroutines", func() bool { return e.c.ev.Stats().Goroutines == 3 })
				return nil
			},
			counters: []string{t3489Labelled(metricEvictions, labelsDirty)},
			gauges: []t3489Gauge{
				t3489Eq(metricReserve, 2),
				t3489Eq(t3489Labelled(metricGoroutines, labelsGoroutinesEvictor), 3),
			},
		},
		{
			name: "write-back in flight", opts: cacheOpts{frames: 8, reserve: 2, writers: 1, maxIO: 2}, pages: 16,
			work: func(t *testing.T, e *t3489Env) func() {
				for i, f := range fillCache(t, e.c, 8) {
					e.c.dirty(t, f, uint64(i+1), uint64(i+1))
				}
				g := newT3489Gate()
				e.c.file.writeHook = func(int64) error { g.wait(); return nil }
				if err := e.c.ev.Start(e.c.pager); err != nil {
					t.Fatal(err)
				}
				<-g.entered
				return g.release
			},
			gauges: []t3489Gauge{t3489Pos(metricWriteBackFlight), t3489Eq(metricIOSlotsInUse, 1), t3489Eq(metricIOSlotsCapacity, 2)},
		},
		{
			name: "write-back error", opts: cacheOpts{frames: 8, reserve: 2, writers: 1}, pages: 16,
			work: func(t *testing.T, e *t3489Env) func() {
				for i, f := range fillCache(t, e.c, 8) {
					e.c.dirty(t, f, uint64(i+1), uint64(i+1))
				}
				e.c.file.writeHook = func(int64) error { return syscall.ENOSPC }
				if err := e.c.ev.Start(e.c.pager); err != nil {
					t.Fatal(err)
				}
				waitFor(t, "write-back error", func() bool { return e.c.ev.Stats().WriteBackErrors > 0 })
				return nil
			},
			counters: []string{metricWriteBackErrors, metricWriteErrors},
		},
		{
			name: "exhausted and blocked acquire", opts: cacheOpts{frames: 4, reserve: 1}, pages: 16,
			work: func(t *testing.T, e *t3489Env) func() {
				fs := fillCache(t, e.c, 4)
				for _, f := range fs {
					e.c.frames.Pin(f)
				}
				if _, err := e.c.pager.Fault(ctxT(t), kNodes, 10); !errors.Is(err, ErrCacheExhausted) {
					t.Fatalf("fault on a pinned cache = %v, want ErrCacheExhausted", err)
				}
				return func() {
					for _, f := range fs {
						e.c.frames.Unpin(f)
					}
				}
			},
			counters: []string{metricExhausted, metricAcquireBlocked},
			gauges:   []t3489Gauge{t3489Eq(metricPinned, 4), t3489Eq(metricFree, 0)},
		},
		{
			name: "I/O slot wait", opts: cacheOpts{frames: 8, maxIO: 1}, pages: 8,
			work: func(t *testing.T, e *t3489Env) func() {
				release := t3489HoldSlots(t, e.c.pager)
				ctx := ctxT(t)
				done := make(chan error, 1)
				go func() {
					_, err := e.c.pager.Fault(ctx, kNodes, 3)
					done <- err
				}()
				waitFor(t, "fault waiting for the I/O slot", func() bool { return e.c.pager.Stats().IOWaits > 0 })
				release()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				return nil
			},
			counters: []string{metricIOBlocked},
		},
		{
			name: "ring reclaim", opts: cacheOpts{frames: 64}, pages: 40,
			work: func(t *testing.T, e *t3489Env) func() {
				r, err := NewRing(&RingConfig{Pager: e.c.pager, Evictor: e.c.ev, Strategy: BulkRead})
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				for page := uint64(2); page < 40; page++ {
					if _, err := r.Fault(ctxT(t), kNodes, page); err != nil {
						t.Fatal(err)
					}
				}
				return nil
			},
			counters: []string{metricRingReclaims, t3489Labelled(metricEvictions, labelsClean)},
		},
		{
			name: "ring write-back", opts: cacheOpts{frames: 32},
			work: func(t *testing.T, e *t3489Env) func() {
				r, err := NewRing(&RingConfig{Pager: e.c.pager, Evictor: e.c.ev, Strategy: BulkWrite})
				if err != nil {
					t.Fatal(err)
				}
				defer r.Close()
				for page := uint64(2); page < 22; page++ {
					f, err := r.NewPage(ctxT(t), kNodes, page)
					if err != nil {
						t.Fatal(err)
					}
					e.c.frames.MarkDirty(f, page)
					e.c.arena.StoreWords(f, 0, []uint64{page})
					e.c.frames.ExclusiveRelease(f)
				}
				return nil
			},
			counters: []string{metricRingWriteBacks, t3489Labelled(metricEvictions, labelsDirty), metricFlushes},
		},
		{
			name: "prefetch read", opts: cacheOpts{frames: 128}, prefetch: [2]int{2, 8}, pages: 64,
			work: func(t *testing.T, e *t3489Env) func() {
				if err := e.pf.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
				if !e.r.Prefetch(kNodes, 2, 4) {
					t.Fatal("hint refused")
				}
				waitFor(t, "prefetch", func() bool { return e.pf.Stats().Pages == 4 })
				e.r.Prefetch(kNodes, 2, 2)
				waitFor(t, "resident count", func() bool { return e.pf.Stats().Resident == 2 })
				// One worker is enough for that; the other may not have run yet.
				waitFor(t, "goroutines", func() bool { return e.pf.Stats().Goroutines == 2 })
				return nil
			},
			counters: []string{metricPrefetchRequests, metricPrefetchPages, metricPrefetchResident, metricBytesRead},
			gauges: []t3489Gauge{
				t3489Eq(t3489Labelled(metricGoroutines, labelsGoroutinesPrefetch), 2),
				t3489Eq(metricPrefetchQueueCap, 8),
			},
		},
		{
			name: "prefetch dropped: queue full", opts: cacheOpts{frames: 128}, prefetch: [2]int{1, 2}, pages: 64,
			work: func(t *testing.T, e *t3489Env) func() {
				g := newT3489Gate()
				e.c.file.readHook = func(int64) { g.wait() }
				if err := e.pf.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
				e.r.Prefetch(kNodes, 2, 1)
				<-g.entered // the only worker is inside a read
				for i := range uint64(4) {
					e.r.Prefetch(kNodes, 20+i, 1)
				}
				return g.release
			},
			counters: []string{t3489Labelled(metricPrefetchDropped, labelsQueueFull)},
			gauges:   []t3489Gauge{t3489Eq(metricPrefetchQueue, 2)},
		},
		{
			name: "prefetch dropped: no I/O slot", opts: cacheOpts{frames: 128}, prefetch: [2]int{1, 8}, pages: 64,
			work: func(t *testing.T, e *t3489Env) func() {
				release := t3489HoldSlots(t, e.c.pager)
				if err := e.pf.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
				e.r.Prefetch(kNodes, 2, 4)
				waitFor(t, "drop", func() bool { return e.pf.Stats().DroppedNoIO == 4 })
				return release
			},
			counters: []string{t3489Labelled(metricPrefetchDropped, labelsNoIO)},
			gauges:   []t3489Gauge{t3489Eq(metricIOSlotsInUse, DefaultMaxConcurrentIO)},
		},
		{
			name: "prefetch dropped: no frame", opts: cacheOpts{frames: 16}, prefetch: [2]int{1, 8}, pages: 64,
			work: func(t *testing.T, e *t3489Env) func() {
				for page := uint64(2); page < 18; page++ { // every frame bound, none free
					if _, err := e.c.pager.Fault(ctxT(t), kNodes, page); err != nil {
						t.Fatal(err)
					}
				}
				if err := e.pf.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
				e.r.Prefetch(kNodes, 40, 1)
				waitFor(t, "drop", func() bool { return e.pf.Stats().DroppedNoFrame == 1 })
				return nil
			},
			counters: []string{t3489Labelled(metricPrefetchDropped, labelsNoFrame)},
			gauges:   []t3489Gauge{t3489Eq(metricFree, 0), t3489Eq(metricSize, 16)},
		},
		{
			name: "prefetch error", opts: cacheOpts{frames: 128}, prefetch: [2]int{1, 8}, pages: 64,
			work: func(t *testing.T, e *t3489Env) func() {
				img := nodePage(7, 1, 7)
				img[100] ^= 0xFF
				e.c.file.putPage(7, img)
				if err := e.pf.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
				e.r.Prefetch(kNodes, 7, 1)
				waitFor(t, "prefetch error", func() bool { return e.pf.Stats().Errors == 1 })
				return nil
			},
			counters: []string{metricPrefetchErrors, metricChecksumFailures},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := &t3489Env{c: newCache(t, tc.opts), rb: newRecordingBackend()}
			for page := uint64(2); page < tc.pages; page++ {
				e.c.file.putPage(page, nodePage(page, 1, page))
			}
			if tc.prefetch[0] > 0 {
				pf, err := NewPrefetcher(&PrefetcherConfig{Pager: e.c.pager, Workers: tc.prefetch[0], QueueLen: tc.prefetch[1]})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(pf.Close) // runs before newCache's cleanup (§15.8)
				r, err := NewRing(&RingConfig{Pager: e.c.pager, Evictor: e.c.ev, Strategy: BulkRead, Prefetcher: pf})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(r.Close)
				e.pf, e.r = pf, r
			}
			var err error
			if e.m, err = NewMetricsExporter(e.c.pager, e.c.ev, e.pf); err != nil {
				t.Fatal(err)
			}
			metrics.SetBackend(e.rb)
			t.Cleanup(func() { metrics.SetBackend(nil) })
			e.m.Publish() // baseline: every later counter emission is the workload's
			base := make(map[string]uint64, len(tc.counters))
			for _, n := range tc.counters {
				base[n] = e.rb.counter(n)
			}

			after := tc.work(t, e)
			e.m.Publish()
			for _, n := range tc.counters {
				if got := e.rb.counter(n); got <= base[n] {
					t.Errorf("counter %s did not move: %d -> %d", n, base[n], got)
				}
			}
			for _, g := range tc.gauges {
				if v, ok := e.rb.gauge(g.name); !ok || !g.ok(v) {
					t.Errorf("gauge %s = %v (published %v), want %s", g.name, v, ok, g.want)
				}
			}
			if after != nil {
				after()
			}
		})
	}
}

// TestT3489GoroutineGaugesFallOnClose: the goroutine gauges report the
// evictor's and the prefetcher's goroutines while they run and zero once
// Close returned, and the exporter can still publish after Close.
func TestT3489GoroutineGaugesFallOnClose(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 32, writers: 2, start: true})
	pf, err := NewPrefetcher(&PrefetcherConfig{Pager: c.pager, Workers: 3})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pf.Close)
	if err := pf.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	m, err := NewMetricsExporter(c.pager, c.ev, pf)
	if err != nil {
		t.Fatal(err)
	}
	rb := newRecordingBackend()
	metrics.SetBackend(rb)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	ev, pfl := t3489Labelled(metricGoroutines, labelsGoroutinesEvictor), t3489Labelled(metricGoroutines, labelsGoroutinesPrefetch)
	waitFor(t, "goroutines", func() bool { return c.ev.Stats().Goroutines == 3 && pf.Stats().Goroutines == 3 })
	m.Publish()
	if v, _ := rb.gauge(ev); v != 3 {
		t.Fatalf("evictor goroutine gauge %v while running, want 3", v)
	}
	if v, _ := rb.gauge(pfl); v != 3 {
		t.Fatalf("prefetch goroutine gauge %v while running, want 3", v)
	}
	pf.Close()
	c.ev.Close()
	m.Publish()
	for _, n := range []string{ev, pfl} {
		if v, ok := rb.gauge(n); !ok || v != 0 {
			t.Fatalf("%s = %v (%v) after Close, want 0", n, v, ok)
		}
	}
}

// TestT3489GoroutineLabels: every goroutine the evictor and the prefetcher run
// carries its pprof label (CLAUDE.md observability: every long-lived goroutine
// is named) and the store label of its configuration, so a goroutine profile
// attributes it to its store (coordinator decision on the 3489 gaps, item 4).
func TestT3489GoroutineLabels(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 32, writers: 2, start: true, label: "t3489-pc"})
	pf, err := NewPrefetcher(&PrefetcherConfig{Pager: c.pager, Workers: 2, Label: "t3489-pc"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pf.Close)
	if err := pf.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "goroutines", func() bool { return c.ev.Stats().Goroutines == 3 && pf.Stats().Goroutines == 2 })
	want := map[string]int{
		`"gograph":"pagecache-evictor"` + t3489And + `"store":"t3489-pc"`:   1,
		`"gograph":"pagecache-writeback"` + t3489And + `"store":"t3489-pc"`: 2,
		`"gograph":"pagecache-prefetch"` + t3489And + `"store":"t3489-pc"`:  2,
	}
	got := t3489LabelCounts(t, want)
	for label, n := range want {
		if got[label] != n {
			t.Errorf("%d goroutines labelled %s, want %d", got[label], label, n)
		}
	}
	pf.Close()
	c.ev.Close()
	// Close waits for the last statement of each goroutine, not for the runtime to
	// remove it: the profile may still hold one that is returning.
	waitFor(t, "the labelled goroutines to leave the profile", func() bool {
		return len(t3489LabelCounts(t, want)) == 0
	})
}

// t3489And joins label pairs in a key of t3489LabelCounts: a goroutine
// counts for the key when its label set holds every pair.
const t3489And = " & "

// t3489LabelCounts returns, for each label of want, the number of goroutines
// of the debug=1 goroutine profile whose label set holds it (every pair of a
// key joined by t3489And).
func t3489LabelCounts(t *testing.T, want map[string]int) map[string]int {
	t.Helper()
	var buf bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&buf, 1); err != nil {
		t.Fatal(err)
	}
	got := make(map[string]int, len(want))
	// A debug=1 record is "<count> @ <pcs>" followed by "# labels: {...}"
	// when the goroutines carry labels.
	var count int
	for line := range strings.Lines(buf.String()) {
		if head, _, ok := strings.Cut(line, " @ "); ok {
			n, err := strconv.Atoi(head)
			if err != nil {
				t.Fatalf("goroutine profile record %q", line)
			}
			count = n
			continue
		}
		if !strings.HasPrefix(line, "# labels: ") {
			continue
		}
	next:
		for label := range want {
			for pair := range strings.SplitSeq(label, t3489And) {
				if !strings.Contains(line, pair) {
					continue next
				}
			}
			got[label] += count
		}
	}
	return got
}

// TestT3489FPIMetricsMove: PageLogger.Publish emits the full-page images and
// their bytes logged since its previous publication, and nothing on an idle
// publication.
func TestT3489FPIMetricsMove(t *testing.T) {
	e := t3479NewEnv(t, 4, func(w *wal.Writer) WALGate { return w })
	rb := newRecordingBackend()
	metrics.SetBackend(rb)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	e.log.Publish()
	f, err := e.pager.NewPage(context.Background(), kNodes, 1)
	if err != nil {
		t.Fatal(err)
	}
	var buf LogBuffer
	for i := range 2 { // an image, then ops
		if _, err := e.change(t, &buf, nil, f, uint64(i)+1, false); err != nil {
			t.Fatal(err)
		}
	}
	e.frames.ExclusiveRelease(f)
	s := e.log.Publish()
	if s.Images != 1 || rb.counter(metricFPIImages) != 1 || rb.counter(metricFPIBytes) != s.Bytes || s.Bytes == 0 {
		t.Fatalf("after one image: stats %+v, images %d, bytes %d", s, rb.counter(metricFPIImages), rb.counter(metricFPIBytes))
	}
	e.log.Publish()
	if rb.counter(metricFPIImages) != 1 {
		t.Fatal("an idle Publish re-emitted the image count")
	}
}
