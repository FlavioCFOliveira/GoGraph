package cacheconf

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Config is one cache configuration a row draws from its seed. It is a plain
// value.
type Config struct {
	// VictimPick, when non-nil, asks the factory to choose eviction victims
	// with it (pagecache's SetVictimHookForTest seam) instead of CLOCK. It is
	// safe for concurrent use.
	VictimPick func(candidates []uint32) uint32
	// Frames is the cache capacity in frames (at least 1).
	Frames uint32
	// Reserve is EvictorConfig.Reserve (0 selects the default).
	Reserve int
	// WriteBackWorkers is EvictorConfig.WriteBackWorkers (0 selects the
	// default).
	WriteBackWorkers int
	// MaxConcurrentIO is PagerConfig.MaxConcurrentIO (0 selects the default).
	MaxConcurrentIO int
	// Prefetch asks for a Prefetcher of PrefetchWorkers goroutines.
	Prefetch        bool
	PrefetchWorkers int
}

// String renders the configuration for the NOTE line.
func (c Config) String() string {
	return fmt.Sprintf("frames=%d reserve=%d wbworkers=%d maxio=%d prefetch=%v/%d victimhook=%v",
		c.Frames, c.Reserve, c.WriteBackWorkers, c.MaxConcurrentIO, c.Prefetch, c.PrefetchWorkers, c.VictimPick != nil)
}

// Deps are the files and the WAL gate the suite gives the factory.
type Deps struct {
	// Files maps the data-file kinds the suite uses (nodes, rels) to their
	// open files; PagerConfig.Files.
	Files map[pagefile.FileKind]pagefile.File
	// WAL is the WAL-before-data gate; PagerConfig.WAL.
	WAL pagecache.WALGate
}

// Cache is the page cache a Factory builds: unstarted components the suite
// starts and closes. Prefetcher is nil unless Config.Prefetch was set.
type Cache struct {
	Arena      *pagecache.Arena
	Frames     *pagecache.FrameTable
	Pages      *pagecache.PageTable
	Evictor    *pagecache.Evictor
	Pager      *pagecache.Pager
	Prefetcher *pagecache.Prefetcher
}

// Factory builds the cache of cfg over deps. The page table must have a slot
// for every pagefile.FileKind up to FileKindUndo.
type Factory func(t *testing.T, cfg Config, deps Deps) (*Cache, error)

// Caps declares the optional contracts the implementation claims. A claimed
// contract the factory does not honour fails the suite.
type Caps struct {
	// RandomVictim claims Config.VictimPick.
	RandomVictim bool
}

const (
	// bodyFirst and bodyWords delimit the page words the model writes.
	bodyFirst = 4
	bodyWords = 6
	// opTimeout bounds every blocking cache call of a row.
	opTimeout = 30 * time.Second
	// unpinBound bounds the wait for the write-backs in flight to release
	// their pins; no row writes for longer.
	unpinBound = 5 * time.Second
	// exhaustedRetries bounds the retries of a transient ErrCacheExhausted.
	exhaustedRetries = 500
	// pageWords is the page size in words.
	pageWords = pagefile.PageSize / 8
)

// kinds are the data files the suite pages through.
var kinds = [...]pagefile.FileKind{pagefile.FileKindNodes, pagefile.FileKindRels}

// pageType is the type of the pages the suite writes into a file of kind k.
func pageType(k pagefile.FileKind) pagefile.PageType {
	if k == pagefile.FileKindRels {
		return pagefile.PageTypeRelRecords
	}
	return pagefile.PageTypeNodeRecords
}

// gate is the suite's WAL-before-data hook: a log of LSNs whose durability is
// a real fsync of a file on the simulated disk, through faultfs.
type gate struct {
	mu      sync.Mutex
	f       wal.WALFile // guarded by mu
	insert  uint64      // guarded by mu: the last LSN handed out
	durable atomic.Uint64
	// delay, when non-nil, is called before every forced fsync; it widens
	// race windows in the concurrent row.
	delay func()
	// stall, when set, parks the next EnsureDurable call (once) until its
	// release channel is closed, after signalling entered.
	stall atomic.Pointer[stallPoint]
	syncs atomic.Int64
}

// stallPoint is a one-shot rendezvous inside EnsureDurable.
type stallPoint struct {
	entered chan struct{}
	release chan struct{}
}

// insertPos returns the current insert position (a recLSN).
func (g *gate) insertPos() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.insert
}

// append reserves the next record and returns its LSN.
func (g *gate) append() uint64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.insert++
	return g.insert
}

// EnsureDurable makes every LSN handed out durable when lsn is not yet.
func (g *gate) EnsureDurable(lsn uint64) error {
	if sp := g.stall.Swap(nil); sp != nil {
		close(sp.entered)
		<-sp.release
	}
	if lsn <= g.durable.Load() {
		return nil
	}
	if g.delay != nil {
		g.delay()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if lsn <= g.durable.Load() {
		return nil
	}
	if lsn > g.insert {
		return fmt.Errorf("cacheconf: EnsureDurable(%d) beyond the last LSN handed out (%d)", lsn, g.insert)
	}
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], g.insert)
	if _, err := g.f.Write(b[:]); err != nil {
		return err
	}
	if err := g.f.Sync(); err != nil {
		return err
	}
	g.syncs.Add(1)
	g.durable.Store(g.insert)
	return nil
}

// probeFS records, beneath faultfs, the page LSN of every page write and
// checks it against the gate's durable LSN at that instant (§15.1).
type probeFS struct {
	inner      pagefile.FS
	gate       *gate
	checked    atomic.Int64
	violations atomic.Int64
	first      atomic.Pointer[string]
}

func (p *probeFS) OpenFile(path string, flag int, mode pagefile.IOMode) (pagefile.File, error) {
	f, err := p.inner.OpenFile(path, flag, mode)
	if err != nil {
		return nil, err
	}
	return &probeFile{File: f, fs: p, path: path}, nil
}

func (p *probeFS) Remove(path string) error             { return p.inner.Remove(path) }
func (p *probeFS) Rename(oldPath, newPath string) error { return p.inner.Rename(oldPath, newPath) }
func (p *probeFS) SyncDir(dir string) error             { return p.inner.SyncDir(dir) }
func (p *probeFS) MkdirAll(dir string) error            { return p.inner.MkdirAll(dir) }
func (p *probeFS) violation() (int64, string) {
	n := p.violations.Load()
	if s := p.first.Load(); s != nil {
		return n, *s
	}
	return n, ""
}

// probeFile is a data file of probeFS.
type probeFile struct {
	pagefile.File
	fs   *probeFS
	path string
}

func (f *probeFile) WriteAt(b []byte, off int64) (int, error) {
	if len(b) == pagefile.PageSize && off%pagefile.PageSize == 0 {
		lsn := binary.LittleEndian.Uint64(b)
		durable := f.fs.gate.durable.Load()
		f.fs.checked.Add(1)
		if lsn > durable {
			if f.fs.violations.Add(1) == 1 {
				msg := fmt.Sprintf("cacheconf: write of %s page %d with page LSN %d before the WAL was durable at it (durable %d): storage format §15.1 violated",
					f.path, off/pagefile.PageSize, lsn, durable)
				f.fs.first.Store(&msg)
			}
		}
	}
	return f.File.WriteAt(b, off)
}

// harness is one row's world: the simulated disk, the faultfs controller
// shared by the data files and the WAL file, the gate and the probe.
type harness struct {
	t        *testing.T
	env      *testfw.Env
	disk     *simdisk.Disk
	ctl      *faultfs.Controller
	gate     *gate
	probe    *probeFS
	files    map[pagefile.FileKind]pagefile.File
	paths    map[pagefile.FileKind]string
	newCache Factory
	ctx      context.Context //nolint:containedctx // the row's deadline, owned by its test goroutine and cancelled by its cleanup
}

// newHarness builds the files and the gate of a row. logSize is the faultfs
// ordered-log capacity (0: no log).
func newHarness(t *testing.T, env *testfw.Env, newCache Factory, logSize int) *harness {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	t.Cleanup(cancel)
	h := &harness{
		t: t, env: env, newCache: newCache, ctx: ctx,
		disk:  simdisk.NewDisk(env.Rand().Uint64(), 0),
		ctl:   faultfs.NewController(faultfs.Config{Rand: env.Fork(), LogSize: logSize}),
		files: map[pagefile.FileKind]pagefile.File{},
		paths: map[pagefile.FileKind]string{},
	}
	wfs := h.ctl.WALFS(h.disk.WALFS())
	if err := wfs.MkdirAll("wal"); err != nil {
		t.Fatalf("cacheconf: MkdirAll wal: %v", err)
	}
	wf, err := wfs.OpenFile("wal/gate.log", os.O_RDWR|os.O_CREATE)
	if err != nil {
		t.Fatalf("cacheconf: open WAL file: %v", err)
	}
	h.gate = &gate{f: wf}
	h.probe = &probeFS{inner: h.disk.PageFS(), gate: h.gate}
	pfs := h.ctl.PageFS(h.probe)
	if err := pfs.MkdirAll("pages"); err != nil {
		t.Fatalf("cacheconf: MkdirAll pages: %v", err)
	}
	for _, k := range kinds {
		path := "pages/" + k.String()
		f, err := pfs.OpenFile(path, os.O_RDWR|os.O_CREATE, pagefile.Buffered)
		if err != nil {
			t.Fatalf("cacheconf: open %s: %v", path, err)
		}
		h.files[k], h.paths[k] = f, path
	}
	t.Cleanup(func() {
		for _, k := range kinds {
			if err := h.files[k].Close(); err != nil {
				t.Errorf("cacheconf: close %s: %v", h.paths[k], err)
			}
		}
		if err := wf.Close(); err != nil {
			t.Errorf("cacheconf: close WAL file: %v", err)
		}
		h.ctl.CheckClosed(t)
		if n, msg := h.probe.violation(); n > 0 {
			t.Errorf("%s (%d violations in %d page writes)", msg, n, h.probe.checked.Load())
		}
	})
	return h
}

// open builds a cache of cfg through the factory, starts its evictor and
// prefetcher, and closes it in the store's order (§15.8) when the row ends,
// after checking that no pin survives.
func (h *harness) open(cfg Config) *Cache {
	t := h.t
	t.Helper()
	h.env.AddNote(cfg.String())
	c, err := h.newCache(t, cfg, Deps{Files: h.files, WAL: h.gate})
	if err != nil {
		t.Fatalf("cacheconf: factory(%v): %v", cfg, err)
	}
	if c == nil || c.Arena == nil || c.Frames == nil || c.Pages == nil || c.Evictor == nil || c.Pager == nil {
		t.Fatalf("cacheconf: factory(%v) returned an incomplete cache", cfg)
	}
	if cfg.Prefetch && c.Prefetcher == nil {
		t.Fatalf("cacheconf: factory(%v) built no Prefetcher", cfg)
	}
	pctx, pcancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		if c.Prefetcher != nil {
			c.Prefetcher.Close()
		}
		pcancel()
		// Close waits for the write-back workers, whose pins are not leaks.
		c.Evictor.Close()
		if n := c.Frames.Census().Pinned; n != 0 {
			t.Errorf("cacheconf: %d frames still pinned when the cache closes; every pin must be released", n)
		}
		if err := c.Pager.Close(); err != nil {
			t.Errorf("cacheconf: Pager.Close: %v", err)
		}
		c.Frames.Close()
		c.Pages.Close()
		if err := c.Arena.Close(); err != nil {
			t.Errorf("cacheconf: Arena.Close: %v", err)
		}
	})
	if err := c.Evictor.Start(c.Pager); err != nil {
		t.Fatalf("cacheconf: Evictor.Start: %v", err)
	}
	if c.Prefetcher != nil {
		if err := c.Prefetcher.Start(pctx); err != nil {
			t.Fatalf("cacheconf: Prefetcher.Start: %v", err)
		}
	}
	return c
}

// lingeringPins returns the number of pinned frames, once every pin the caller
// took is released: 0, or the pins that outlive unpinBound. A write-back in
// flight pins its frame until its write ends (Pager.WriteBack), so a single
// reading taken while the evictor runs can count a pin nobody leaked.
func lingeringPins(c *Cache) int64 {
	for deadline := time.Now().Add(unpinBound); ; time.Sleep(100 * time.Microsecond) {
		n := c.Frames.Census().Pinned
		if n == 0 || time.Now().After(deadline) {
			return n
		}
	}
}

// drawConfig draws a cache configuration of at most maxFrames frames (at
// least minFrames).
func drawConfig(r *rand.Rand, minFrames, maxFrames int) Config {
	var frames int
	switch {
	case minFrames == 1 && r.IntN(5) == 0:
		frames = 1
	case r.IntN(3) == 0:
		frames = testfw.IntBetween(r, minFrames, min(maxFrames, minFrames+3))
	default:
		frames = testfw.IntBetween(r, minFrames, maxFrames)
	}
	cfg := Config{Frames: uint32(frames)}
	if r.IntN(2) == 0 {
		cfg.Reserve = testfw.IntBetween(r, 1, max(1, frames/2))
	}
	cfg.WriteBackWorkers = r.IntN(pagecache.MaxWriteBackWorkers + 1)
	cfg.MaxConcurrentIO = testfw.Pick(r, []int{0, 1, 2, 3, 8})
	return cfg
}

// pageImg is the model of one written page.
type pageImg struct {
	lsn  uint64
	body [bodyWords]uint64
}

// pageKey names a page of a data file.
type pageKey struct {
	k pagefile.FileKind
	p uint64
}

// model maps every written page to its expected content; pages absent from
// it were never written and read as all zero.
type model map[pageKey]pageImg

// diffPage compares a page image read from the cache or the file with the
// model and describes the first difference, or returns "". The checksum field
// is ignored: the cache stamps it only on write-back copies.
func diffPage(k pagefile.FileKind, got *[pageWords]uint64, want pageImg, written bool) string {
	var exp [pageWords]uint64
	if written {
		hdr := pagefile.PageHeader{LSN: want.lsn, Type: pageType(k), FormatVersion: pagefile.PageFormatVersion}.Words()
		copy(exp[:4], hdr[:])
		copy(exp[bodyFirst:], want.body[:])
	}
	for i := range got {
		g, e := got[i], exp[i]
		if i == 1 {
			g, e = g>>32, e>>32
		}
		if g != e {
			return fmt.Sprintf("word %d = %#x, want %#x (written %v, model LSN %d)", i, got[i], exp[i], written, want.lsn)
		}
	}
	return ""
}

// retryExhausted runs fn again while it fails with the transient
// ErrCacheExhausted, a bounded number of times.
func retryExhausted(fn func() error) error {
	for i := 0; ; i++ {
		err := fn()
		if !errors.Is(err, pagecache.ErrCacheExhausted) || i >= exhaustedRetries {
			return err
		}
		time.Sleep(time.Millisecond)
	}
}

// write latches page p of k exclusively, logs a change through the gate and
// stores the header and body, as a store writer does (§15.1).
func write(ctx context.Context, c *Cache, g *gate, k pagefile.FileKind, p uint64, body *[bodyWords]uint64) (uint64, error) {
	var f uint32
	err := retryExhausted(func() error {
		var err error
		f, err = c.Pager.LatchExclusive(ctx, k, p)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("LatchExclusive(%s, %d): %w", k, p, err)
	}
	c.Frames.MarkDirty(f, g.insertPos())
	lsn := g.append()
	hdr := pagefile.PageHeader{LSN: lsn, Type: pageType(k), FormatVersion: pagefile.PageFormatVersion}.Words()
	c.Arena.StoreWords(f, 0, hdr[:])
	c.Arena.StoreWords(f, bodyFirst, body[:])
	c.Frames.ExclusiveRelease(f)
	return lsn, nil
}

// readPage reads a consistent image of page p of k through the cache.
func readPage(ctx context.Context, c *Cache, k pagefile.FileKind, p uint64, dst *[pageWords]uint64) error {
	return retryExhausted(func() error { return c.Pager.ReadPage(ctx, k, p, dst) })
}

// pin faults page p of k and pins its frame, confirming the binding after
// the pin (the store/undo pattern). It reports false when the frame already
// holds MaxPins pins.
func pin(ctx context.Context, c *Cache, k pagefile.FileKind, p uint64) (uint32, bool, error) {
	b := pagecache.MakeBinding(uint8(k), p)
	for range 1000 {
		var f uint32
		err := retryExhausted(func() error {
			var err error
			f, err = c.Pager.Fault(ctx, k, p)
			return err
		})
		if err != nil {
			return 0, false, fmt.Errorf("Fault(%s, %d): %w", k, p, err)
		}
		if !c.Frames.Pin(f) {
			return 0, false, nil
		}
		if c.Frames.Binding(f) == b && c.Frames.State(f).FrameState() == pagecache.FrameBound {
			return f, true, nil
		}
		c.Frames.Unpin(f)
	}
	return 0, false, fmt.Errorf("pin of %s page %d never confirmed its binding in 1000 faults", k, p)
}

// stillHolds returns an error unless frame f, which the caller pinned while it
// held page b, still holds it. It reads the frame under its shared latch: an
// eviction attempt clears the binding under the exclusive latch before it looks
// at the pins, and restores it when it finds one (Evictor.detach), so a reading
// without the latch can see a pinned frame unbound.
func stillHolds(ctx context.Context, c *Cache, f uint32, b pagecache.Binding) error {
	if err := c.Frames.SharedAcquire(ctx, f); err != nil {
		return fmt.Errorf("SharedAcquire(frame %d): %w", f, err)
	}
	got, state := c.Frames.Binding(f), c.Frames.State(f).FrameState()
	c.Frames.SharedRelease(f)
	if got != b || state != pagecache.FrameBound {
		return fmt.Errorf("frame %d pinned for (file %d, page %d) now holds (file %d, page %d) in state %d: a pinned frame was evicted",
			f, b.File(), b.Page(), got.File(), got.Page(), state)
	}
	return nil
}

// flush writes back every dirty frame until none is left and fsyncs the data
// files.
func flush(ctx context.Context, c *Cache) error {
	for pass := 0; ; pass++ {
		dirty := 0
		for f := range c.Frames.DirtyFrames() {
			dirty++
			if err := c.Pager.WriteBack(ctx, f); err != nil {
				return fmt.Errorf("WriteBack(frame %d): %w", f, err)
			}
		}
		if dirty == 0 {
			break
		}
		if pass >= 100 {
			return fmt.Errorf("frames still dirty after %d flush passes", pass)
		}
	}
	for _, k := range kinds {
		if err := c.Pager.SyncFile(k); err != nil {
			return fmt.Errorf("SyncFile(%s): %w", k, err)
		}
	}
	return nil
}

// checkFiles compares the file bytes on the simulated disk with the model:
// every written page verifies its checksum and holds its model content, every
// other page is all zero.
func (h *harness) checkFiles(m model) error {
	for _, k := range kinds {
		data, err := h.disk.ReadFile(h.paths[k])
		if err != nil {
			return fmt.Errorf("read %s: %w", h.paths[k], err)
		}
		if len(data)%pagefile.PageSize != 0 {
			return fmt.Errorf("%s holds %d bytes, not whole pages", h.paths[k], len(data))
		}
		for off := 0; off < len(data); off += pagefile.PageSize {
			p := uint64(off / pagefile.PageSize)
			img := (*[pagefile.PageSize]byte)(data[off : off+pagefile.PageSize])
			want, written := m[pageKey{k, p}]
			if written {
				if empty, err := pagefile.VerifyCRC(img, p, k, pagefile.SeedOf(0)); err != nil || empty {
					return fmt.Errorf("%s page %d on disk: VerifyCRC empty=%v err=%w", h.paths[k], p, empty, err)
				}
			}
			var words [pageWords]uint64
			for i := range words {
				words[i] = binary.LittleEndian.Uint64(img[8*i:])
			}
			if d := diffPage(k, &words, want, written); d != "" {
				return fmt.Errorf("%s page %d on disk: %s", h.paths[k], p, d)
			}
		}
		for key := range m {
			if key.k == k && key.p >= uint64(len(data)/pagefile.PageSize) {
				return fmt.Errorf("%s page %d is in the model but beyond the file end (%d bytes): write-back lost", h.paths[k], key.p, len(data))
			}
		}
	}
	return nil
}

// history keeps the last operations of a script, for failure messages.
type history struct{ lines []string }

func (hs *history) add(format string, args ...any) {
	hs.lines = append(hs.lines, fmt.Sprintf(format, args...))
	if len(hs.lines) > 12 {
		hs.lines = hs.lines[1:]
	}
}

func (hs *history) String() string { return "last operations:\n  " + strings.Join(hs.lines, "\n  ") }
