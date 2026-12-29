package pagecache

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

const kNodes = pagefile.FileKindNodes

func TestNewPagerValidation(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 4})
	small, err := NewArena(4*512, 512)
	if err != nil {
		t.Fatal(err)
	}
	defer small.Close()
	other, err := NewFrameTable(3, nil)
	if err != nil {
		t.Fatal(err)
	}
	files := map[pagefile.FileKind]pagefile.File{kNodes: &memFile{}}
	base := PagerConfig{Arena: c.arena, Frames: c.frames, Pages: c.pages, Source: c.ev, WAL: c.wal, Files: files}
	tests := []struct {
		name string
		mod  func(*PagerConfig) *PagerConfig
	}{
		{"nil config", func(*PagerConfig) *PagerConfig { return nil }},
		{"no arena", func(p *PagerConfig) *PagerConfig { p.Arena = nil; return p }},
		{"no source", func(p *PagerConfig) *PagerConfig { p.Source = nil; return p }},
		{"no wal", func(p *PagerConfig) *PagerConfig { p.WAL = nil; return p }},
		{"page size", func(p *PagerConfig) *PagerConfig { p.Arena = small; return p }},
		{"frame count", func(p *PagerConfig) *PagerConfig { p.Frames = other; return p }},
		{"negative io", func(p *PagerConfig) *PagerConfig { p.MaxConcurrentIO = -1; return p }},
		{"io above cap", func(p *PagerConfig) *PagerConfig { p.MaxConcurrentIO = maxConcurrentIO + 1; return p }},
		{"bad kind", func(p *PagerConfig) *PagerConfig {
			p.Files = map[pagefile.FileKind]pagefile.File{0: &memFile{}}
			return p
		}},
		{"nil file", func(p *PagerConfig) *PagerConfig {
			p.Files = map[pagefile.FileKind]pagefile.File{kNodes: nil}
			return p
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			if _, err := NewPager(tc.mod(&cfg)); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("err = %v, want ErrInvalidConfig", err)
			}
		})
	}
	p, err := NewPager(&base)
	if err != nil {
		t.Fatal(err)
	}
	if p.Stats().IOSlots != DefaultMaxConcurrentIO {
		t.Fatalf("default I/O slots %d", p.Stats().IOSlots)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal("second Close", err)
	}
}

func TestFaultReadsAndHits(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 4})
	c.file.putPage(5, nodePage(5, 40, 0xABCD))
	ctx := ctxT(t)
	f, err := c.pager.Fault(ctx, kNodes, 5)
	if err != nil {
		t.Fatal(err)
	}
	if got := c.word(f, tagWord); got != 0xABCD {
		t.Fatalf("tag = %#x", got)
	}
	if s := c.frames.State(f); s.FrameState() != FrameBound || s.Exclusive() || s.Usage() != 1 {
		t.Fatalf("frame state %#x", uint64(s))
	}
	if c.frames.Binding(f) != MakeBinding(uint8(kNodes), 5) {
		t.Fatal("binding")
	}
	f2, err := c.pager.Fault(ctx, kNodes, 5)
	if err != nil || f2 != f {
		t.Fatalf("hit = %d, %v", f2, err)
	}
	st := c.pager.Stats()
	if st.Faults != 1 || st.Hits != 1 || st.PagesRead != 1 {
		t.Fatalf("stats %+v", st)
	}
	for _, page := range []uint64{MaxPageNo + 1} {
		if _, err := c.pager.Fault(ctx, kNodes, page); !errors.Is(err, ErrPageOutOfRange) {
			t.Fatalf("page %d: %v", page, err)
		}
	}
	if _, err := c.pager.Fault(ctx, pagefile.FileKindRels, 5); !errors.Is(err, ErrPageOutOfRange) {
		t.Fatalf("unregistered file: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := c.pager.Fault(cctx, kNodes, 9); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled fault: %v", err)
	}
}

// TestFaultAllZeroPage: a never-written page — inside the file or past its
// end — faults as a valid empty page (§1.8), not as corruption.
func TestFaultAllZeroPage(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 4})
	c.file.putPage(5, nodePage(5, 1, 1))
	ctx := ctxT(t)
	for _, page := range []uint64{3, 5000} { // a hole inside the file, past its end
		f, err := c.pager.Fault(ctx, kNodes, page)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		for i, w := range c.arena.Words(f) {
			if w != 0 {
				t.Fatalf("page %d word %d = %#x", page, i, w)
			}
		}
	}
	if c.pager.Err() != nil || c.pager.Stats().ChecksumFailures != 0 {
		t.Fatal("an all-zero page fail-stopped the pager")
	}
}

// TestFaultCorruptPage: a page with one flipped byte, or with a valid CRC over
// an invalid header, returns the typed corruption error and fail-stops the
// Pager; the frame goes back to the free list and the page is not mapped.
func TestFaultCorruptPage(t *testing.T) {
	flip := func(off int) func() *[pagefile.PageSize]byte {
		return func() *[pagefile.PageSize]byte {
			img := nodePage(5, 9, 0x77)
			img[off] ^= 0x01
			return img
		}
	}
	tests := []struct {
		name string
		img  func() *[pagefile.PageSize]byte
	}{
		{"flipped body byte", flip(9000)},
		{"flipped last byte", flip(pagefile.PageSize - 1)},
		{"flipped lsn byte", flip(0)},
		{"page of another page number", func() *[pagefile.PageSize]byte { return nodePage(6, 9, 1) }},
		{"bad header under a valid crc", func() *[pagefile.PageSize]byte {
			img := nodePage(5, 9, 1)
			h, _ := pagefile.DecodeHeader(img[:])
			h.Flags = 1
			if err := pagefile.EncodeHeader(h, img[:]); err != nil {
				panic(err)
			}
			pagefile.SetCRC(img, 5, kNodes, pagefile.SeedOf(0))
			return img
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newCache(t, cacheOpts{frames: 4})
			c.file.putPage(5, tc.img())
			c.file.putPage(7, nodePage(7, 1, 1))
			ctx := ctxT(t)
			_, err := c.pager.Fault(ctx, kNodes, 5)
			if !errors.Is(err, pagefile.ErrCorrupt) || !errors.Is(err, ErrFailed) || !errors.Is(err, pagefile.ErrStoreUnavailable) {
				t.Fatalf("err = %v, want ErrCorrupt and ErrFailed", err)
			}
			if c.pager.Err() == nil || c.pager.Stats().ChecksumFailures != 1 {
				t.Fatal("pager did not fail-stop")
			}
			if _, ok := c.pages.Lookup(uint8(kNodes), 5); ok {
				t.Fatal("corrupt page left mapped")
			}
			if c.ev.Stats().FreeFrames != 4 {
				t.Fatalf("free frames %d, want the filling frame returned", c.ev.Stats().FreeFrames)
			}
			if _, err := c.pager.Fault(ctx, kNodes, 7); !errors.Is(err, ErrFailed) {
				t.Fatalf("fault after fail-stop: %v", err)
			}
			if err := c.pager.SyncFile(kNodes); !errors.Is(err, ErrFailed) {
				t.Fatalf("sync after fail-stop: %v", err)
			}
			if err := c.pager.WriteBack(ctx, 0); !errors.Is(err, ErrFailed) {
				t.Fatalf("write-back after fail-stop: %v", err)
			}
		})
	}
}

// TestFaultReadError: an I/O error from the file is returned wrapped with
// pagefile.ErrIOFailure, the Pager stays healthy, and nothing stays mapped.
func TestFaultReadError(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 4})
	c.file.putPage(5, nodePage(5, 1, 5))
	eio := error(syscall.EIO)
	c.file.readErr.Store(&eio)
	_, err := c.pager.Fault(ctxT(t), kNodes, 5)
	if !errors.Is(err, pagefile.ErrIOFailure) || !errors.Is(err, syscall.EIO) || errors.Is(err, ErrFailed) {
		t.Fatalf("err = %v", err)
	}
	if c.pager.Err() != nil {
		t.Fatal("read error fail-stopped the pager")
	}
	if _, ok := c.pages.Lookup(uint8(kNodes), 5); ok {
		t.Fatal("page left mapped")
	}
	c.file.readErr.Store(nil)
	f, err := c.pager.Fault(ctxT(t), kNodes, 5)
	if err != nil || c.word(f, tagWord) != 5 {
		t.Fatalf("retry: %v", err)
	}
}

// TestFaultDeduplicates: concurrent faults of one page share one read; the
// waiters park on the filling frame and all get the same frame.
func TestFaultDeduplicates(t *testing.T) {
	// One frame per faulter: every faulter takes a frame before it loses
	// the page-table race, and this test is about de-duplication, not
	// exhaustion.
	c := newCache(t, cacheOpts{frames: 32})
	c.file.putPage(5, nodePage(5, 1, 55))
	gate := make(chan struct{})
	var started atomic.Int32
	c.file.readHook = func(int64) {
		started.Add(1)
		<-gate
	}
	const n = 16
	frames := make([]uint32, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { frames[i], errs[i] = c.pager.Fault(ctxT(t), kNodes, 5) })
	}
	waitFor(t, "the read to start", func() bool { return started.Load() == 1 })
	f, ok := c.pages.Lookup(uint8(kNodes), 5)
	if !ok || c.frames.State(f).FrameState() != FrameFilling || !c.frames.State(f).Exclusive() {
		t.Fatal("filling frame not published FILLING under X")
	}
	waitFor(t, "faulters to park", func() bool { return c.frames.State(f).Waiters() })
	close(gate)
	wg.Wait()
	for i := range n {
		if errs[i] != nil || frames[i] != f {
			t.Fatalf("faulter %d: frame %d err %v, want %d", i, frames[i], errs[i], f)
		}
	}
	if started.Load() != 1 || c.pager.Stats().Faults != 1 || c.pager.Stats().Hits != n-1 {
		t.Fatalf("reads %d stats %+v", started.Load(), c.pager.Stats())
	}
}

func TestNewPage(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 4})
	c.file.putPage(5, nodePage(5, 1, 5))
	ctx := ctxT(t)
	f, err := c.pager.NewPage(ctx, kNodes, 9)
	if err != nil {
		t.Fatal(err)
	}
	if s := c.frames.State(f); !s.Exclusive() || s.FrameState() != FrameBound || c.frames.Binding(f) != MakeBinding(uint8(kNodes), 9) {
		t.Fatalf("new page frame state %#x", uint64(s))
	}
	c.frames.ExclusiveRelease(f)
	if c.file.reads.Load() != 0 {
		t.Fatal("NewPage read the file")
	}
	// A resident page is latched and zeroed in place.
	r, err := c.pager.Fault(ctx, kNodes, 5)
	if err != nil {
		t.Fatal(err)
	}
	if !c.frames.SharedTryAcquire(r) {
		t.Fatal("shared")
	}
	if _, err := c.pager.NewPage(TryOnly(ctx), kNodes, 5); !errors.Is(err, ErrWouldBlock) {
		t.Fatalf("try-only NewPage on a latched page: %v", err)
	}
	c.frames.SharedRelease(r)
	f2, err := c.pager.NewPage(ctx, kNodes, 5)
	if err != nil || f2 != r {
		t.Fatalf("NewPage on resident page: %d %v", f2, err)
	}
	if c.word(f2, tagWord) != 0 || c.word(f2, 0) != 0 {
		t.Fatal("resident page not zeroed")
	}
	c.frames.ExclusiveRelease(f2)
	if _, err := c.pager.NewPage(ctx, kNodes, MaxPageNo+1); !errors.Is(err, ErrPageOutOfRange) {
		t.Fatal(err)
	}
}

func TestLatchExclusive(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 4})
	c.file.putPage(5, nodePage(5, 1, 5))
	ctx := ctxT(t)
	f, err := c.pager.LatchExclusive(ctx, kNodes, 5)
	if err != nil || !c.frames.State(f).Exclusive() || c.word(f, tagWord) != 5 {
		t.Fatalf("LatchExclusive: %d %v", f, err)
	}
	if _, err := c.pager.LatchExclusive(TryOnly(ctx), kNodes, 5); !errors.Is(err, ErrWouldBlock) {
		t.Fatalf("try-only on a latched page: %v", err)
	}
	c.frames.ExclusiveRelease(f)
}

// TestWriteBack: the WAL is forced up to the copy's page LSN before the page
// write, the written image carries a valid CRC, and DIRTY is cleared.
func TestWriteBack(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 4})
	c.file.putPage(5, nodePage(5, 10, 5))
	ctx := ctxT(t)
	f, err := c.pager.Fault(ctx, kNodes, 5)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.pager.WriteBack(ctx, f); err != nil || len(c.wal.lsns()) != 0 || c.file.writes.Load() != 1 {
		t.Fatalf("write-back of a clean frame wrote: %v", err)
	}
	c.dirty(t, f, 90, 123)
	var walAtWrite []uint64
	c.file.writeHook = func(int64) error {
		walAtWrite = c.wal.lsns()
		return nil
	}
	if err := c.pager.WriteBack(ctx, f); err != nil {
		t.Fatal(err)
	}
	c.file.writeHook = nil
	if !slices.Equal(walAtWrite, []uint64{123}) {
		t.Fatalf("WAL forced to %v before the write, want [123]", walAtWrite)
	}
	img := c.file.page(5)
	if empty, err := pagefile.VerifyCRC(img, 5, kNodes, pagefile.SeedOf(0)); err != nil || empty {
		t.Fatalf("written page: empty %v err %v", empty, err)
	}
	if h, _ := pagefile.DecodeHeader(img[:]); h.LSN != 123 {
		t.Fatalf("written LSN %d", h.LSN)
	}
	if c.frames.State(f).Dirty() || c.pager.Stats().PagesWritten != 1 {
		t.Fatal("frame still dirty after write-back")
	}
	if s := c.frames.State(f); s.Shared() != 0 || s.Exclusive() || c.pager.Stats().IOSlotsInUse != 0 {
		t.Fatal("write-back left a latch or a slot held")
	}
}

// TestWriteBackReDirtyKeepsRecLSN is the recLSN criterion through the Pager: a
// frame re-dirtied while its write-back is in flight (latch released, WAL
// force in progress) stays dirty with its earlier recLSN, which is no later
// than its new first change.
func TestWriteBackReDirtyKeepsRecLSN(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 4})
	ctx := ctxT(t)
	f, err := c.pager.Fault(ctx, kNodes, 5)
	if err != nil {
		t.Fatal(err)
	}
	c.dirty(t, f, 100, 110)
	inGate, release := make(chan struct{}), make(chan struct{})
	c.wal.hook = func(uint64) {
		close(inGate)
		<-release
	}
	done := make(chan error, 1)
	go func() { done <- c.pager.WriteBack(ctx, f) }()
	<-inGate
	if s := c.frames.State(f); s.Shared() != 0 {
		t.Fatal("latch held across the WAL force")
	}
	c.dirty(t, f, 250, 260) // re-dirty: its first record starts at 250
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	r, ok := c.frames.RecLSN(f)
	if !ok || r != 100 || r > 250 {
		t.Fatalf("recLSN %d, dirty %v; want 100 <= 250", r, ok)
	}
	if m, _ := c.frames.MinRecLSN(); m != 100 {
		t.Fatalf("MinRecLSN %d", m)
	}
	c.wal.hook = nil
	if err := c.pager.WriteBack(ctx, f); err != nil || c.frames.State(f).Dirty() {
		t.Fatalf("second write-back: %v", err)
	}
	if h, _ := pagefile.DecodeHeader(c.file.page(5)[:]); h.LSN != 260 {
		t.Fatalf("second write-back wrote LSN %d", h.LSN)
	}
}

func TestWriteBackFailures(t *testing.T) {
	setup := func(t *testing.T) (*cache, uint32) {
		c := newCache(t, cacheOpts{frames: 4})
		f, err := c.pager.Fault(ctxT(t), kNodes, 5)
		if err != nil {
			t.Fatal(err)
		}
		c.dirty(t, f, 1, 2)
		return c, f
	}
	t.Run("disk full", func(t *testing.T) {
		c, f := setup(t)
		c.file.writeHook = func(int64) error { return &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC} }
		err := c.pager.WriteBack(ctxT(t), f)
		if !errors.Is(err, pagefile.ErrDiskFull) || errors.Is(err, ErrFailed) {
			t.Fatalf("err = %v, want ErrDiskFull without fail-stop", err)
		}
		if c.pager.Err() != nil || !c.frames.State(f).Dirty() || c.pager.Stats().WriteErrors != 1 {
			t.Fatal("ENOSPC fail-stopped or cleaned the frame")
		}
		c.file.writeHook = nil
		if err := c.pager.WriteBack(ctxT(t), f); err != nil || c.frames.State(f).Dirty() {
			t.Fatalf("retry after ENOSPC: %v", err)
		}
	})
	t.Run("write error", func(t *testing.T) {
		c, f := setup(t)
		c.file.writeHook = func(int64) error { return syscall.EIO }
		err := c.pager.WriteBack(ctxT(t), f)
		if !errors.Is(err, ErrFailed) || !errors.Is(err, pagefile.ErrIOFailure) || c.pager.Err() == nil {
			t.Fatalf("err = %v, want fail-stop", err)
		}
		if !c.frames.State(f).Dirty() {
			t.Fatal("failed write cleaned the frame")
		}
	})
	t.Run("wal gate error", func(t *testing.T) {
		c, f := setup(t)
		c.wal.err = errors.New("wal sticky failure")
		err := c.pager.WriteBack(ctxT(t), f)
		if !errors.Is(err, ErrFailed) || c.pager.Err() == nil {
			t.Fatalf("err = %v, want fail-stop", err)
		}
		if c.file.writes.Load() != 0 {
			t.Fatal("page written although the WAL gate failed")
		}
	})
	t.Run("sync", func(t *testing.T) {
		c, _ := setup(t)
		if err := c.pager.SyncFile(kNodes); err != nil || c.file.syncs.Load() != 1 {
			t.Fatalf("sync: %v", err)
		}
		if err := c.pager.SyncFile(pagefile.FileKindRels); !errors.Is(err, ErrPageOutOfRange) {
			t.Fatalf("sync of an unregistered file: %v", err)
		}
		c.file.syncErr = syscall.EIO
		if err := c.pager.SyncFile(kNodes); !errors.Is(err, ErrFailed) || c.pager.Err() == nil {
			t.Fatalf("sync error: %v", err)
		}
	})
	t.Run("cancelled while the latch is held", func(t *testing.T) {
		c, f := setup(t)
		c.frames.ExclusiveTryAcquire(f)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if err := c.pager.WriteBack(ctx, f); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
		c.frames.ExclusiveRelease(f)
		if c.pager.Stats().IOSlotsInUse != 0 || c.frames.State(f).Shared() != 0 {
			t.Fatal("cancelled write-back left a slot or latch")
		}
	})
}

// TestReadPage: the optimistic copy, and the shared-latch fallback when the
// frame stays exclusively latched past the optimistic attempts.
func TestReadPage(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 4})
	c.file.putPage(5, nodePage(5, 3, 0x55))
	ctx := ctxT(t)
	var dst [pagefile.PageSize / 8]uint64
	if err := c.pager.ReadPage(ctx, kNodes, 5, &dst); err != nil || dst[tagWord] != 0x55 {
		t.Fatalf("ReadPage: %v tag %#x", err, dst[tagWord])
	}
	f, _ := c.pages.Lookup(uint8(kNodes), 5)
	if err := c.frames.ExclusiveAcquire(ctx, f); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- c.pager.ReadPage(ctx, kNodes, 5, &dst) }()
	waitFor(t, "reader parked", func() bool { return c.frames.State(f).Waiters() })
	c.arena.StoreWords(f, tagWord, []uint64{0x66})
	c.frames.ExclusiveRelease(f)
	if err := <-done; err != nil || dst[tagWord] != 0x66 {
		t.Fatalf("ReadPage after X: %v tag %#x", err, dst[tagWord])
	}
}

// TestIOSlotLatchDeadlock is the regression of the I/O-slot vs latch deadlock
// (sprint 382 task 3436, NOTE 4704; hangs on 1d38dedf, passes now). Write-backs
// of frames X-latched by goroutines that then fault non-resident pages must
// not hold the I/O slots the fills need.
func TestIOSlotLatchDeadlock(t *testing.T) {
	for _, slots := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d slots", slots), func(t *testing.T) {
			c := newCache(t, cacheOpts{frames: 8, maxIO: slots})
			ctx := ctxT(t)
			hot := make([]uint32, slots)
			for i := range slots {
				f, err := c.pager.Fault(ctx, kNodes, uint64(10+i))
				if err != nil {
					t.Fatal(err)
				}
				c.dirty(t, f, uint64(i+1), uint64(i+1))
				hot[i] = f
			}
			before := c.pager.Stats().PagesWritten
			// G_i takes X on its hot frame.
			for _, f := range hot {
				if err := c.frames.ExclusiveAcquire(ctx, f); err != nil {
					t.Fatal(err)
				}
			}
			// W_i writes the hot frames back; each must park on S without
			// keeping a slot.
			var wg sync.WaitGroup
			wbErr := make([]error, slots)
			for i, f := range hot {
				wg.Go(func() { wbErr[i] = c.pager.WriteBack(ctx, f) })
			}
			for _, f := range hot {
				waitFor(t, "write-back parked on the latch", func() bool { return c.frames.State(f).Waiters() })
			}
			if c.pager.Stats().IOSlotsInUse != 0 {
				t.Fatalf("%d I/O slots held by write-backs waiting for a latch", c.pager.Stats().IOSlotsInUse)
			}
			// G_i, still holding X, faults a non-resident page: the fill
			// needs a slot.
			var fg sync.WaitGroup
			for i, f := range hot {
				fg.Go(func() {
					if _, err := c.pager.Fault(ctx, kNodes, uint64(100+i)); err != nil {
						t.Errorf("fault while holding X: %v", err)
					}
					c.frames.ExclusiveRelease(f)
				})
			}
			fg.Wait()
			wg.Wait()
			for i, err := range wbErr {
				if err != nil {
					t.Fatalf("write-back %d: %v", i, err)
				}
			}
			if got := c.pager.Stats().PagesWritten - before; got != uint64(slots) {
				t.Fatalf("pages written %d, want %d", got, slots)
			}
			for _, f := range hot {
				if c.frames.State(f).Dirty() {
					t.Fatal("frame still dirty")
				}
			}
		})
	}
	t.Run("latch churn with saturated slots", func(t *testing.T) {
		// A writer re-latches the hot frame repeatedly while fills hold the
		// only slot: the write-back completes once latch and slot are both
		// free, parking (not spinning) while it waits.
		c := newCache(t, cacheOpts{frames: 4, maxIO: 1})
		ctx := ctxT(t)
		f, err := c.pager.Fault(ctx, kNodes, 10)
		if err != nil {
			t.Fatal(err)
		}
		c.dirty(t, f, 1, 1)
		stop := make(chan struct{})
		var churn sync.WaitGroup
		churn.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := c.frames.ExclusiveAcquire(ctx, f); err != nil {
					return
				}
				c.frames.ExclusiveRelease(f)
			}
		})
		churn.Go(func() {
			for i := uint64(0); ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				if _, err := c.pager.Fault(ctx, kNodes, 200+i%8); err != nil {
					t.Error(err)
					return
				}
			}
		})
		within(t, "write-back under churn", func() {
			if err := c.pager.WriteBack(ctx, f); err != nil {
				t.Error(err)
			}
		})
		close(stop)
		churn.Wait()
	})
}

// TestPagerOnDisk runs fault, write-back and fsync through a real file in the
// test's temporary directory (the RAM drive under the task's -exec setup).
func TestPagerOnDisk(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 4})
	osf, err := os.CreateTemp(t.TempDir(), "nodes-*.data") // mode 0o600
	if err != nil {
		t.Fatal(err)
	}
	defer osf.Close()
	if _, err := osf.WriteAt(nodePage(3, 7, 0x33)[:], 3*pagefile.PageSize); err != nil {
		t.Fatal(err)
	}
	p, err := NewPager(&PagerConfig{
		Arena: c.arena, Frames: c.frames, Pages: c.pages, Source: c.ev, WAL: c.wal,
		Files: map[pagefile.FileKind]pagefile.File{kNodes: osf},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx := ctxT(t)
	f, err := p.Fault(ctx, kNodes, 3)
	if err != nil || c.word(f, tagWord) != 0x33 {
		t.Fatalf("fault: %v", err)
	}
	if _, err := p.Fault(ctx, kNodes, 40); err != nil {
		t.Fatalf("fault past EOF: %v", err)
	}
	c.dirty(t, f, 5, 99)
	if err := p.WriteBack(ctx, f); err != nil {
		t.Fatal(err)
	}
	if err := p.SyncFile(kNodes); err != nil {
		t.Fatal(err)
	}
	var img [pagefile.PageSize]byte
	if _, err := osf.ReadAt(img[:], 3*pagefile.PageSize); err != nil {
		t.Fatal(err)
	}
	if _, err := pagefile.VerifyCRC(&img, 3, kNodes, pagefile.SeedOf(0)); err != nil {
		t.Fatal(err)
	}
	if h, _ := pagefile.DecodeHeader(img[:]); h.LSN != 99 {
		t.Fatalf("LSN on disk %d", h.LSN)
	}
}
