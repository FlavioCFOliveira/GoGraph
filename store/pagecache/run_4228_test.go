package pagecache

// run_4228_test.go — one read for neighbouring pages (run.go, rmp #4227, #4228).

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// runCache is a cache of 128 frames over a file of pages 2 to 63, with a BulkRead ring.
func runCache(t *testing.T) (*cache, *Ring) {
	t.Helper()
	c, _, r := prefetchCache(t, 1, 1)
	return c, r
}

func (c *cache) holds(page uint64) bool {
	_, ok := c.pages.Lookup(uint8(kNodes), page)
	return ok
}

// noFrameLost fails when a frame that holds no page is not free: a run gives all of its frames back.
func (c *cache) noFrameLost(t *testing.T) {
	t.Helper()
	for f := range c.frames.NumFrames() {
		if s := c.frames.State(f); s.Exclusive() || s.Pins() != 0 || s.FrameState() == FrameFilling {
			t.Errorf("frame %d is left in state %#x", f, uint64(s))
		}
	}
}

// TestReadRun: whatever pages of a run are wanted, and whichever of them are resident, the wanted ones become
// resident with their content, no other does, and the file is read once.
func TestReadRun(t *testing.T) {
	r := testfw.Begin(t).Rand()
	for range 40 {
		c, ring := runCache(t)
		first, want, before := 2+r.Uint64N(50), uint8(r.Uint32()), uint8(r.Uint32())
		for i := range uint64(8) {
			if before&(1<<i) != 0 {
				if _, err := c.pager.Fault(ctxT(t), kNodes, first+i); err != nil {
					t.Fatal(err)
				}
			}
		}
		reads := c.file.reads.Load()
		pages := c.pager.Stats().PagesRead
		readRun(ctxT(t), ring, kNodes, first, want)
		absent, n := want&^before, uint64(0)
		for i := range uint64(8) {
			page, bit := first+i, uint8(1)<<i
			if got, wanted := c.holds(page), (want|before)&bit != 0; got != wanted {
				t.Fatalf("run %d %08b over %08b: page %d resident %t", first, want, before, page, got)
			}
			if absent&bit == 0 {
				continue
			}
			n++
			f, _ := c.pages.Lookup(uint8(kNodes), page)
			if s := c.frames.State(f); s.Usage() != 1 || c.word(f, tagWord) != tagOf(page) {
				t.Fatalf("page %d: state %#x, tag %d", page, uint64(s), c.word(f, tagWord))
			}
		}
		if got := c.pager.Stats().PagesRead - pages; got != n {
			t.Errorf("%d pages counted, want %d", got, n)
		}
		if got := c.file.reads.Load() - reads; got != int64(min(n, 1)) {
			t.Errorf("%d reads of the file for %d pages", got, n)
		}
		c.noFrameLost(t)
	}
}

// tagOf is the tag of a page of [prefetchCache]; one past its end reads as zeros.
func tagOf(page uint64) uint64 {
	if page >= 64 {
		return 0
	}
	return page
}

// TestReadRunFails: a run whose read fails, ends the goroutine, or is cancelled leaves every page to
// the fault that follows, and gives its frames back.
func TestReadRunFails(t *testing.T) {
	testfw.Begin(t)
	broken := errors.New("broken")
	for name, run := range map[string]func(c *cache, r *Ring){
		"error": func(c *cache, r *Ring) {
			c.file.readErr.Store(&broken)
			readRun(ctxT(t), r, kNodes, 2, 0xFF)
			c.file.readErr.Store(nil)
		},
		"goexit": func(c *cache, r *Ring) {
			c.file.readHook = func(int64) { runtime.Goexit() }
			within(t, "the run", func() { readRun(ctxT(t), r, kNodes, 2, 0xFF) })
			c.file.readHook = nil
		},
		"cancelled": func(_ *cache, r *Ring) {
			ctx, cancel := context.WithCancel(ctxT(t))
			cancel()
			readRun(ctx, r, kNodes, 2, 0xFF)
		},
		"closed": func(_ *cache, r *Ring) {
			r.Close()
			readRun(ctxT(t), r, kNodes, 2, 0xFF)
		},
	} {
		t.Run(name, func(t *testing.T) {
			testfw.Begin(t)
			c, r := runCache(t)
			run(c, r)
			for page := uint64(2); page < 10; page++ {
				if c.holds(page) {
					t.Fatalf("page %d is in the page table", page)
				}
			}
			c.noFrameLost(t)
			for page := uint64(2); page < 10; page++ {
				f, err := c.pager.Fault(ctxT(t), kNodes, page)
				if err != nil || c.word(f, tagWord) != page {
					t.Fatalf("fault of page %d: %v", page, err)
				}
			}
		})
	}
}

// TestReadRunDamage: a damaged page of a run stops the store, as its fault would, and is not installed.
func TestReadRunDamage(t *testing.T) {
	testfw.Begin(t)
	c, r := runCache(t)
	img := nodePage(5, 1, 5)
	img[100] ^= 1
	c.file.putPage(5, img)
	readRun(ctxT(t), r, kNodes, 2, 0b111) // the page is outside
	if err := c.pager.Err(); err != nil {
		t.Fatal(err)
	}
	readRun(ctxT(t), r, kNodes, 4, 0b101) // between two pages that are wanted
	if err := c.pager.Err(); err != nil {
		t.Fatalf("a page that nobody asked for: %v", err)
	}
	readRun(ctxT(t), r, kNodes, 4, 0b1010)
	if err := c.pager.Err(); !errors.Is(err, ErrFailed) || c.holds(5) {
		t.Fatalf("error %v, damaged page resident %t", err, c.holds(5))
	}
	c.noFrameLost(t)
}

// TestReadRunConcurrent: runs and faults of the same pages, over a cache that has no room for all
// of them, give every reader the content of its page, and each ends.
func TestReadRunConcurrent(t *testing.T) {
	env := testfw.Begin(t)
	c := newCache(t, cacheOpts{frames: 32, maxIO: 2, start: true, writers: 1})
	for page := uint64(2); page < 64; page++ {
		c.file.putPage(page, nodePage(page, 1, page))
	}
	var wg sync.WaitGroup
	for range 8 {
		r := env.Rand()
		seed := r.Uint64()
		wg.Go(func() {
			ring, err := NewRing(&RingConfig{Pager: c.pager, Evictor: c.ev, Strategy: BulkRead})
			if err != nil {
				t.Error(err)
				return
			}
			defer ring.Close()
			for range 300 {
				seed = seed*6364136223846793005 + 1442695040888963407
				page := 2 + seed>>33%54
				if seed>>60 != 0 {
					readRun(ctxT(t), ring, kNodes, page, uint8(seed>>40))
				}
				var head [tagWord + 1]uint64
				for {
					if _, err := c.pager.Fault(ctxT(t), kNodes, page); err != nil {
						t.Error(err)
						return
					}
					if _, _, ok := c.pager.ReadResident(kNodes, page, head[:], 0, nil); ok {
						break
					}
				}
				if head[tagWord] != page {
					t.Errorf("page %d holds the tag %d", page, head[tagWord])
				}
			}
		})
	}
	wg.Wait()
	c.noFrameLost(t)
}
