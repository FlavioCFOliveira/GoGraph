package pagecache

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

func TestRingFrames(t *testing.T) {
	tests := []struct {
		s      Strategy
		frames uint32
		want   int
	}{
		{BulkRead, 1 << 20, ScanRingBytes / pagefile.PageSize},
		{BulkWrite, 1 << 20, BulkWriteRingBytes / pagefile.PageSize},
		{Vacuum, 1 << 20, PurgeRingBytes / pagefile.PageSize},
		{BulkRead, 64, 8}, // capped at an eighth of the cache
		{BulkWrite, 7, 1}, // at least one frame
		{Strategy(0), 64, 0},
		{Strategy(4), 64, 0},
		{BulkRead, 0, 0},
	}
	for _, tc := range tests {
		if got := RingFrames(tc.s, tc.frames); got != tc.want {
			t.Errorf("RingFrames(%s, %d) = %d, want %d", tc.s, tc.frames, got, tc.want)
		}
	}
	for s, name := range map[Strategy]string{BulkRead: "bulk-read", BulkWrite: "bulk-write", Vacuum: "vacuum", 9: "strategy(9)"} {
		if s.String() != name {
			t.Errorf("String(%d) = %q", s, s.String())
		}
	}
}

func TestNewRingValidation(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 16})
	other := newCache(t, cacheOpts{frames: 16})
	pf, err := NewPrefetcher(&PrefetcherConfig{Pager: other.pager})
	if err != nil {
		t.Fatal(err)
	}
	defer pf.Close()
	tests := []struct {
		name string
		cfg  *RingConfig
	}{
		{"nil", nil},
		{"no pager", &RingConfig{Evictor: c.ev, Strategy: BulkRead}},
		{"foreign evictor", &RingConfig{Pager: c.pager, Evictor: other.ev, Strategy: BulkRead}},
		{"foreign prefetcher", &RingConfig{Pager: c.pager, Evictor: c.ev, Strategy: BulkRead, Prefetcher: pf}},
		{"bad strategy", &RingConfig{Pager: c.pager, Evictor: c.ev}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewRing(tc.cfg); !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// residentPages counts the frames holding a page of the nodes file.
func residentPages(c *cache) int {
	n := 0
	for f := range c.frames.NumFrames() {
		if c.frames.State(f).FrameState() == FrameBound && c.frames.Binding(f).File() == uint8(kNodes) {
			n++
		}
	}
	return n
}

// TestRingScanStaysInRing is the ring criterion: a BulkRead scan over a store
// larger than the cache never holds more frames than its ring, raises usage to
// 1 at most, reads every page correctly, and leaves the rest of the cache
// (here: hot pages of another file) untouched.
func TestRingScanStaysInRing(t *testing.T) {
	const frames = 64 // ring = 8
	c := newCache(t, cacheOpts{frames: frames})
	props := &memFile{}
	p, err := NewPager(&PagerConfig{
		Arena: c.arena, Frames: c.frames, Pages: c.pages, Source: c.ev, WAL: c.wal,
		Files: map[pagefile.FileKind]pagefile.File{kNodes: c.file, pagefile.FileKindProps: props},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	c.pager = p
	ctx := ctxT(t)
	// Hot pages of another file fill half the cache.
	hot := map[uint32]Binding{}
	for i := range uint64(frames / 2) {
		f, err := p.Fault(ctx, pagefile.FileKindProps, 1000+i)
		if err != nil {
			t.Fatal(err)
		}
		hot[f] = c.frames.Binding(f)
	}
	r, err := NewRing(&RingConfig{Pager: p, Evictor: c.ev, Strategy: BulkRead})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Len() != frames/8 || r.Strategy() != BulkRead {
		t.Fatalf("ring len %d", r.Len())
	}
	const scan = 4 * frames
	for page := uint64(2); page < scan; page++ {
		c.file.putPage(page, nodePage(page, 1, page))
	}
	for page := uint64(2); page < scan; page++ {
		f, err := r.Fault(ctx, kNodes, page)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		if c.word(f, tagWord) != page {
			t.Fatalf("page %d read tag %d", page, c.word(f, tagWord))
		}
		if u := c.frames.State(f).Usage(); u > 1 {
			t.Fatalf("ring access raised usage to %d", u)
		}
		if n := residentPages(c); n > r.Len() {
			t.Fatalf("after page %d the scan holds %d frames, ring %d", page, n, r.Len())
		}
	}
	for f, b := range hot {
		if c.frames.Binding(f) != b {
			t.Fatalf("scan evicted hot frame %d", f)
		}
	}
	if c.ev.Stats().Reclaims == 0 {
		t.Fatal("ring never reclaimed its own frames")
	}
	r.Close()
	if _, err := r.Fault(ctx, kNodes, 2); !errors.Is(err, ErrClosed) {
		t.Fatalf("Fault after Close = %v", err)
	}
	if _, err := r.NewPage(ctx, kNodes, 2); !errors.Is(err, ErrClosed) {
		t.Fatalf("NewPage after Close = %v", err)
	}
}

// TestRingWritesBackOwnDirtyFrames: a BulkWrite ring writes back its own dirty
// frames (WAL first) and reuses them, so the build stays inside its ring; a
// BulkRead ring leaves a dirty frame to the shared pool.
func TestRingWritesBackOwnDirtyFrames(t *testing.T) {
	for _, s := range []Strategy{BulkWrite, Vacuum, BulkRead} {
		t.Run(s.String(), func(t *testing.T) {
			c := newCache(t, cacheOpts{frames: 32}) // every ring = 4 frames
			r, err := NewRing(&RingConfig{Pager: c.pager, Evictor: c.ev, Strategy: s})
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			ctx := ctxT(t)
			const pages = 20
			for page := uint64(2); page < 2+pages; page++ {
				f, err := r.NewPage(ctx, kNodes, page)
				if err != nil {
					t.Fatalf("page %d: %v", page, err)
				}
				c.frames.MarkDirty(f, page)
				c.arena.StoreWords(f, 0, []uint64{page})
				c.frames.ExclusiveRelease(f)
			}
			st := c.pager.Stats()
			if s == BulkRead {
				if st.RingWriteBacks != 0 || residentPages(c) != pages {
					t.Fatalf("bulk-read ring wrote back %d, resident %d", st.RingWriteBacks, residentPages(c))
				}
				return
			}
			if n := residentPages(c); n > r.Len() {
				t.Fatalf("build holds %d frames, ring %d", n, r.Len())
			}
			if st.RingWriteBacks != pages-uint64(r.Len()) || st.RingDirtyReclaims != st.RingWriteBacks {
				t.Fatalf("ring write-backs %d reclaims %d", st.RingWriteBacks, st.RingDirtyReclaims)
			}
			for _, lsn := range c.wal.lsns() {
				if lsn < 2 || lsn >= 2+pages {
					t.Fatalf("WAL forced to %d", lsn)
				}
			}
			for page := uint64(2); page < 2+pages-uint64(r.Len()); page++ {
				if h, _ := pagefile.DecodeHeader(c.file.page(page)[:]); h.LSN != page {
					t.Fatalf("page %d written with LSN %d", page, h.LSN)
				}
			}
		})
	}
}
