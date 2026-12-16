package pagecache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

func TestDefaultEvictionReserve(t *testing.T) {
	tests := []struct {
		frames uint32
		want   int
	}{
		{1, 1}, {10, 5}, {60, 30}, {1000, 50}, {10_000_000, 100_000},
	}
	for _, tc := range tests {
		if got := DefaultEvictionReserve(tc.frames); got != tc.want {
			t.Errorf("DefaultEvictionReserve(%d) = %d, want %d", tc.frames, got, tc.want)
		}
	}
}

func TestEvictorConfig(t *testing.T) {
	_, ft := smallTable(t, 8)
	pt, err := NewPageTable(1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer pt.Close()
	tests := []struct {
		name string
		cfg  *EvictorConfig
	}{
		{"nil", nil},
		{"no frames", &EvictorConfig{Pages: pt}},
		{"no pages", &EvictorConfig{Frames: ft}},
		{"reserve above half", &EvictorConfig{Frames: ft, Pages: pt, Reserve: 5}},
		{"negative reserve", &EvictorConfig{Frames: ft, Pages: pt, Reserve: -1}},
		{"too many writers", &EvictorConfig{Frames: ft, Pages: pt, WriteBackWorkers: MaxWriteBackWorkers + 1}},
		{"negative writers", &EvictorConfig{Frames: ft, Pages: pt, WriteBackWorkers: -1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewEvictor(tc.cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	ev, err := NewEvictor(&EvictorConfig{Frames: ft, Pages: pt})
	if err != nil {
		t.Fatal(err)
	}
	defer ev.Close()
	if ev.Reserve() != DefaultEvictionReserve(8) || ev.Stats().FreeFrames != 8 {
		t.Fatalf("defaults: reserve %d free %d", ev.Reserve(), ev.Stats().FreeFrames)
	}
	if err := ev.Start(nil); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Start(nil) = %v", err)
	}
}

func TestEvictorLifecycle(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 8, writers: 2})
	other := newCache(t, cacheOpts{frames: 8})
	if err := c.ev.Start(other.pager); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Start with a foreign pager = %v", err)
	}
	if err := c.ev.Start(c.pager); err != nil {
		t.Fatal(err)
	}
	if err := c.ev.Start(c.pager); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("second Start = %v", err)
	}
	waitFor(t, "evictor goroutines", func() bool { return c.ev.Stats().Goroutines == 3 })
	c.ev.Close()
	c.ev.Close()
	if g := c.ev.Stats().Goroutines; g != 0 {
		t.Fatalf("%d evictor goroutines after Close", g)
	}
	if _, err := c.ev.AcquireFree(ctxT(t)); !errors.Is(err, ErrClosed) {
		t.Fatalf("AcquireFree after Close = %v", err)
	}
	if _, ok := c.ev.TryAcquireFree(); ok {
		t.Fatal("TryAcquireFree after Close")
	}
	if err := c.ev.Start(c.pager); !errors.Is(err, ErrClosed) {
		t.Fatalf("Start after Close = %v", err)
	}
}

// fillCache faults pages [0, n) and returns their frames.
func fillCache(t *testing.T, c *cache, n uint32) []uint32 {
	t.Helper()
	frames := make([]uint32, n)
	for i := range n {
		f, err := c.pager.Fault(ctxT(t), kNodes, uint64(i))
		if err != nil {
			t.Fatal(err)
		}
		frames[i] = f
	}
	return frames
}

// TestCacheExhausted is the backpressure criterion: with every frame pinned,
// latched or (for a faulter) dirty, a fault returns ErrCacheExhausted after
// bounded laps — under a deadline, never a hang — with and without the
// background evictor; it succeeds once a frame is released.
func TestCacheExhausted(t *testing.T) {
	const frames = 8
	block := map[string]struct {
		hold, free func(c *cache, f uint32)
	}{
		"pinned": {
			func(c *cache, f uint32) { c.frames.Pin(f) },
			func(c *cache, f uint32) { c.frames.Unpin(f) },
		},
		"latched": {
			func(c *cache, f uint32) { c.frames.SharedTryAcquire(f) },
			func(c *cache, f uint32) { c.frames.SharedRelease(f) },
		},
	}
	for name, b := range block {
		for _, started := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s started=%v", name, started), func(t *testing.T) {
				// The evictor starts only once every frame is held: a
				// running evictor keeps its reserve free, and a pin or latch
				// on a FREE frame holds nothing.
				c := newCache(t, cacheOpts{frames: frames, reserve: 1})
				fs := fillCache(t, c, frames)
				for _, f := range fs {
					b.hold(c, f)
				}
				if started {
					if err := c.ev.Start(c.pager); err != nil {
						t.Fatal(err)
					}
				}
				start := time.Now()
				_, err := c.pager.Fault(ctxT(t), kNodes, 100)
				if !errors.Is(err, ErrCacheExhausted) {
					t.Fatalf("err = %v, want ErrCacheExhausted", err)
				}
				if d := time.Since(start); d > testDeadline/2 {
					t.Fatalf("exhaustion took %s", d)
				}
				if c.ev.Stats().Exhausted == 0 || c.ev.Stats().BlockedAcquires == 0 {
					t.Fatalf("stats %+v", c.ev.Stats())
				}
				b.free(c, fs[3])
				if _, err := c.pager.Fault(ctxT(t), kNodes, 100); err != nil {
					t.Fatalf("fault after a frame was released: %v", err)
				}
				for i, f := range fs {
					if i != 3 {
						b.free(c, f)
					}
				}
			})
		}
	}
	t.Run("dirty without evictor", func(t *testing.T) {
		// A faulter never takes a dirty frame (3390 C8); only the
		// background evictor writes it back.
		c := newCache(t, cacheOpts{frames: frames, reserve: 1})
		for i, f := range fillCache(t, c, frames) {
			c.dirty(t, f, uint64(i+1), uint64(i+1))
		}
		if _, err := c.pager.Fault(ctxT(t), kNodes, 100); !errors.Is(err, ErrCacheExhausted) {
			t.Fatalf("err = %v", err)
		}
		if c.file.writes.Load() != 0 {
			t.Fatal("a faulter wrote a dirty page")
		}
	})
	t.Run("dirty with evictor", func(t *testing.T) {
		c := newCache(t, cacheOpts{frames: frames, reserve: 2, writers: 2})
		for i, f := range fillCache(t, c, frames) {
			c.dirty(t, f, uint64(i+1), uint64(i+1))
		}
		if err := c.ev.Start(c.pager); err != nil {
			t.Fatal(err)
		}
		if _, err := c.pager.Fault(ctxT(t), kNodes, 100); err != nil {
			t.Fatalf("err = %v; evictor %+v; pager %+v; census %+v", err, c.ev.Stats(), c.pager.Stats(), c.frames.Census())
		}
		waitFor(t, "write-back", func() bool { return c.ev.Stats().WriteBacks > 0 })
		if c.pager.Stats().PagesWritten == 0 || len(c.wal.lsns()) == 0 {
			t.Fatal("dirty victim not written through the WAL gate")
		}
	})
	t.Run("cancelled", func(t *testing.T) {
		c := newCache(t, cacheOpts{frames: frames, reserve: 1})
		fs := fillCache(t, c, frames)
		for _, f := range fs {
			c.frames.Pin(f)
		}
		if err := c.ev.Start(c.pager); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := c.ev.AcquireFree(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		for _, f := range fs {
			c.frames.Unpin(f)
		}
	})
}

// TestCooperativeEvictionClock: faulting goroutines evict clean, unused frames
// only; a touched frame survives one more lap than an untouched one.
func TestCooperativeEvictionClock(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 4, reserve: 1})
	fs := fillCache(t, c, 4)
	c.dirty(t, fs[0], 1, 1)
	for range UsageMax {
		c.frames.Touch(fs[1])
	}
	if _, err := c.pager.Fault(ctxT(t), kNodes, 10); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.pages.Lookup(uint8(kNodes), 0); !ok {
		t.Fatal("dirty page evicted by a faulter")
	}
	if _, ok := c.pages.Lookup(uint8(kNodes), 1); !ok {
		t.Fatal("hot page evicted before a cold one")
	}
	if c.ev.Stats().CooperativeEvictions != 1 {
		t.Fatalf("stats %+v", c.ev.Stats())
	}
	// The evicted frame is FREE, unbound and unmapped before reuse; its new
	// page is readable.
	f, _ := c.pages.Lookup(uint8(kNodes), 10)
	if c.frames.Binding(f) != MakeBinding(uint8(kNodes), 10) {
		t.Fatal("reused frame not rebound")
	}
}

func TestReclaim(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 4})
	fs := fillCache(t, c, 4)
	b := func(p uint64) Binding { return MakeBinding(uint8(kNodes), p) }
	tests := []struct {
		name  string
		setup func(f uint32)
		undo  func(f uint32)
		ok    bool
	}{
		{"wrong page", func(uint32) {}, func(uint32) {}, false},
		{"pinned", func(f uint32) { c.frames.Pin(f) }, func(f uint32) { c.frames.Unpin(f) }, false},
		{"latched", func(f uint32) { c.frames.SharedTryAcquire(f) }, func(f uint32) { c.frames.SharedRelease(f) }, false},
		{"dirty", func(f uint32) { c.dirty(t, f, 1, 1) }, func(f uint32) { c.frames.CleanIfUnchanged(f, c.frames.VersionOf(f)) }, false},
		{"hot", func(f uint32) { c.frames.Touch(f) }, func(f uint32) {}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := fs[0]
			tc.setup(f)
			want := b(0)
			if tc.name == "wrong page" {
				want = b(1)
			}
			if c.ev.Reclaim(f, want) != tc.ok {
				t.Fatalf("Reclaim = %v", !tc.ok)
			}
			tc.undo(f)
		})
	}
	if c.ev.Reclaim(fs[2], Unbound) || c.ev.Reclaim(99, b(2)) {
		t.Fatal("Reclaim accepted an invalid argument")
	}
	// fs[2] has usage 1 (one fault): reclaimable.
	if !c.ev.Reclaim(fs[2], b(2)) {
		t.Fatal("Reclaim of a ring-owned frame failed")
	}
	if s := c.frames.State(fs[2]); !s.Exclusive() || s.FrameState() != FrameFree || c.frames.Binding(fs[2]) != Unbound {
		t.Fatalf("reclaimed frame state %#x", uint64(s))
	}
	if _, ok := c.pages.Lookup(uint8(kNodes), 2); ok {
		t.Fatal("reclaimed page still mapped")
	}
	c.frames.ExclusiveRelease(fs[2])
	c.ev.ReleaseFree(fs[2])
	if c.ev.Stats().Reclaims != 1 {
		t.Fatalf("reclaims %d", c.ev.Stats().Reclaims)
	}
}

// TestEvictionConcurrency drives faults, optimistic reads and dirtying writes
// over a store four times the cache, with the background evictor and
// write-back running, at the published concurrency levels. Every read must
// return the page's own tag (no frame mix-up after eviction, no lost write-back),
// and nothing may hang. ErrCacheExhausted is transient by contract and retried;
// its count is logged.
func TestEvictionConcurrency(t *testing.T) {
	const frames, pages = 32, 128
	const opsTotal = 1 << 12
	// Below capacity (each goroutine holds at most one frame at a time, plus
	// the evictor's own latches) no fault may see ErrCacheExhausted; at or
	// above it every frame can be legitimately latched at once.
	levels := append([]int{frames / 2}, concurrencyLevels...)
	for _, n := range levels {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			c := newCache(t, cacheOpts{frames: frames, reserve: 4, writers: 2, start: true})
			for p := range uint64(pages) {
				c.file.putPage(p+2, nodePage(p+2, 1, p+2))
			}
			ctx := ctxT(t)
			var exhausted atomic.Int64
			var lsn atomic.Uint64
			per := max(opsTotal/n, 4)
			var wg sync.WaitGroup
			for g := range n {
				wg.Go(func() {
					var dst [pagefile.PageSize / 8]uint64
					for i := range per {
						page := uint64((g*7+i*13)%pages) + 2
						var err error
						if (g+i)%8 == 0 {
							var f uint32
							f, err = c.pager.LatchExclusive(ctx, kNodes, page)
							if err == nil {
								l := lsn.Add(1) + 1
								c.frames.MarkDirty(f, l)
								c.arena.StoreWords(f, 0, []uint64{l})
								if got := c.word(f, tagWord); got != page {
									t.Errorf("page %d latched with tag %d", page, got)
								}
								c.frames.ExclusiveRelease(f)
							}
						} else {
							err = c.pager.ReadPage(ctx, kNodes, page, &dst)
							if err == nil && dst[tagWord] != page {
								t.Errorf("page %d read tag %d", page, dst[tagWord])
								return
							}
						}
						switch {
						case errors.Is(err, ErrCacheExhausted):
							exhausted.Add(1)
						case err != nil:
							t.Errorf("page %d: %v", page, err)
							return
						}
					}
				})
			}
			wg.Wait()
			if err := c.pager.Err(); err != nil {
				t.Fatal(err)
			}
			st := c.ev.Stats()
			t.Logf("%d goroutines: exhausted %d, evictions %d (dirty %d), cooperative %d, write-backs %d",
				n, exhausted.Load(), st.Evictions, st.DirtyEvictions, st.CooperativeEvictions, st.WriteBacks)
			c.ev.Close() // its write-back workers hold shared latches while they run
			if n <= frames/2 && exhausted.Load() != 0 {
				t.Fatalf("%d goroutines on %d frames: %d false ErrCacheExhausted", n, frames, exhausted.Load())
			}
			for f := range uint32(frames) {
				if s := c.frames.State(f); s.Exclusive() || s.Shared() != 0 || s.ExclusivePending() {
					t.Fatalf("frame %d left latched: %#x", f, uint64(s))
				}
			}
		})
	}
}

// TestWriterOutpacingWriteBack is the regression of task 3477 NOTE 5047 and
// FINDING 5048: one writer that creates dirty pages faster than the
// write-back workers drain them must wait for the in-flight write-backs, not
// fail with ErrCacheExhausted while they are under way.
func TestWriterOutpacingWriteBack(t *testing.T) {
	const frames, pages = 64, 400
	c := newCache(t, cacheOpts{frames: frames, start: true})
	c.file.writeHook = func(int64) error {
		time.Sleep(200 * time.Microsecond) // write-back slower than page creation
		return nil
	}
	ctx := ctxT(t)
	for page := uint64(2); page < 2+pages; page++ {
		f, err := c.pager.NewPage(ctx, kNodes, page)
		if err != nil {
			t.Fatalf("page %d: %v; evictor %+v; census %+v", page, err, c.ev.Stats(), c.frames.Census())
		}
		c.frames.MarkDirty(f, page)
		c.arena.StoreWords(f, 0, []uint64{page})
		c.frames.ExclusiveRelease(f)
	}
	if st := c.ev.Stats(); st.WriteBacks == 0 || st.Exhausted != 0 {
		t.Fatalf("evictor %+v", st)
	}
}
