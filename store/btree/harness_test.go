package btree

import (
	"context"
	"errors"
	"flag"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestMain verifies that no goroutine outlives the tests: the harness starts
// the evictor's and the WAL's goroutines, and every tree operation must leave
// none behind (CLAUDE.md, goleak in every goroutine-owning package's tests).
//
// The short layer runs every rapid property with shortRapidChecks checks
// instead of rapid's default 100, to stay within the package budget of
// docs/test-layers.md under -race; the soak layer (and an explicit
// -rapid.checks) keeps the full count. Every defect these properties found
// failed within the first 20 checks.
func TestMain(m *testing.M) {
	flag.Parse()
	explicit := false
	flag.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "rapid.checks" })
	if !explicit && !testlayers.IsSoak {
		if err := flag.Set("rapid.checks", strconv.Itoa(shortRapidChecks)); err != nil {
			panic(err)
		}
	}
	goleak.VerifyTestMain(m)
}

// shortRapidChecks is the rapid check count of the short layer.
const shortRapidChecks = 40

// harnessOpts configures newHarness. The zero value is a 256-frame cache,
// the default WAL buffer, no fsync latency and unbounded pending allocations.
type harnessOpts struct {
	// frames is the page-cache size in frames (0: 256).
	frames int
	// walBuffer is the WAL buffer size (0: wal default).
	walBuffer int64
	// maxPending bounds in-flight allocations of both allocators (0: default).
	maxPending int
	// latency injects the seeded fsync latency of internal/synclatency.
	latency bool
	// reader wraps the page reader the allocators read space maps through.
	reader func(pagefile.PageReader) pagefile.PageReader
	// sub is the dense forest's sub-tree shape (zero: DenseDescriptor(false)).
	sub Descriptor
}

// harness is one paged store's B+tree environment over fresh data files and
// a fresh paged WAL in a test temporary directory (on the RAM drive when the
// test binary runs with TMPDIR there). It mirrors graph/lpg/paged.NewCache,
// which this package cannot import (cycle).
type harness struct {
	t       testing.TB
	dir     string
	walPath string
	files   *pagefile.DataFiles
	wal     *wal.Writer
	arena   *pagecache.Arena
	frames  *pagecache.FrameTable
	pages   *pagecache.PageTable
	evictor *pagecache.Evictor
	pager   *pagecache.Pager
	logger  *pagecache.PageLogger
	allocs  map[pagefile.FileKind]*pagefile.Allocator
	reclaim *testReclaimer
	dirs    *Directory
	forest  *Forest
}

// newHarness builds a harness and registers its teardown.
func newHarness(t testing.TB, o harnessOpts) *harness {
	t.Helper()
	h := &harness{t: t, dir: t.TempDir(), reclaim: newTestReclaimer(), allocs: map[pagefile.FileKind]*pagefile.Allocator{}}
	h.walPath = filepath.Join(h.dir, "wal")
	var lat *wal.SyncLatency
	if o.latency {
		lat = synclatency.ForTest(t)
	}
	w, err := wal.OpenWithOptions(h.walPath, wal.Options{FrameVersion: wal.PagedVersion, BufferBytes: o.walBuffer, SyncLatency: lat})
	if err != nil {
		t.Fatalf("open WAL: %v", err)
	}
	h.wal = w
	t.Cleanup(h.close)
	if err := pagefile.Create(h.dir, pagefile.CreateOptions{StoreID: w.StoreID()}); err != nil {
		t.Fatalf("create data files: %v", err)
	}
	if h.files, err = pagefile.OpenAll(h.dir, pagefile.OpenOptions{StoreID: w.StoreID()}); err != nil {
		t.Fatalf("open data files: %v", err)
	}
	h.buildCache(o)
	return h
}

// buildCache builds the page cache, the allocators and the trees over the
// open files and WAL.
func (h *harness) buildCache(o harnessOpts) {
	t := h.t
	t.Helper()
	nf := o.frames
	if nf == 0 {
		nf = 256
	}
	var err error
	if h.arena, err = pagecache.NewArena(int64(nf)*PageSize, PageSize); err != nil {
		t.Fatalf("arena: %v", err)
	}
	if h.frames, err = pagecache.NewFrameTable(h.arena.NumFrames(), nil); err != nil {
		t.Fatalf("frame table: %v", err)
	}
	kinds := pagefile.FileKinds()
	if h.pages, err = pagecache.NewPageTable(len(kinds)+1, nil); err != nil {
		t.Fatalf("page table: %v", err)
	}
	if h.evictor, err = pagecache.NewEvictor(&pagecache.EvictorConfig{Frames: h.frames, Pages: h.pages}); err != nil {
		t.Fatalf("evictor: %v", err)
	}
	files := make(map[pagefile.FileKind]pagefile.File, len(kinds))
	for _, k := range kinds {
		files[k] = h.files.File(k)
	}
	if h.pager, err = pagecache.NewPager(&pagecache.PagerConfig{
		Arena: h.arena, Frames: h.frames, Pages: h.pages, Files: files, Source: h.evictor, WAL: h.wal, StoreID: h.wal.StoreID(),
	}); err != nil {
		t.Fatalf("pager: %v", err)
	}
	if err := h.evictor.Start(h.pager); err != nil {
		t.Fatalf("start evictor: %v", err)
	}
	if h.logger, err = pagecache.NewPageLogger(h.arena, h.frames, h.wal); err != nil {
		t.Fatalf("page logger: %v", err)
	}
	var reader pagefile.PageReader = h.pager
	if o.reader != nil {
		reader = o.reader(h.pager)
	}
	for _, k := range []pagefile.FileKind{pagefile.FileKindIndex, pagefile.FileKindDense} {
		a, err := pagefile.NewAllocator(pagefile.AllocatorConfig{Kind: k, File: h.files.File(k), Pages: reader, MaxPending: o.maxPending})
		if err != nil {
			t.Fatalf("%s allocator: %v", k, err)
		}
		h.allocs[k] = a
	}
	cfg := Config{Pager: h.pager, Arena: h.arena, Frames: h.frames, Logger: h.logger, WAL: h.wal, Reclaim: h.reclaim}
	cfg.Alloc = h.allocs[pagefile.FileKindIndex]
	if h.dirs, err = NewDirectory(cfg); err != nil {
		t.Fatalf("directory: %v", err)
	}
	sub := o.sub
	if sub == (Descriptor{}) {
		sub = DenseDescriptor(false)
	}
	cfg.Alloc = h.allocs[pagefile.FileKindDense]
	if h.forest, err = NewForest(cfg, sub); err != nil {
		t.Fatalf("forest: %v", err)
	}
}

// close releases every component in the order of graph/lpg/paged.Cache.Close,
// then the WAL and the files. It is idempotent: a test may close a harness
// early, before the cleanup registered by newHarness runs.
func (h *harness) close() {
	if h.evictor != nil {
		h.evictor.Close()
		h.evictor = nil
	}
	if h.pager != nil {
		if err := h.pager.Close(); err != nil {
			h.t.Errorf("close pager: %v", err)
		}
		h.pager = nil
	}
	if h.pages != nil {
		h.pages.Close()
		h.pages = nil
	}
	if h.frames != nil {
		h.frames.Close()
		h.frames = nil
	}
	if h.arena != nil {
		if err := h.arena.Close(); err != nil {
			h.t.Errorf("close arena: %v", err)
		}
		h.arena = nil
	}
	if h.wal != nil {
		if err := h.wal.Close(); err != nil && !errors.Is(err, wal.ErrWriterClosed) {
			h.t.Errorf("close WAL: %v", err)
		}
		h.wal = nil
	}
	if h.files != nil {
		if err := h.files.Close(); err != nil {
			h.t.Errorf("close data files: %v", err)
		}
		h.files = nil
	}
}

// ctx returns a context bounded by d, cancelled at the test's end.
func testCtx(t testing.TB, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// userTree creates user tree id and opens it.
func (h *harness) userTree(ctx context.Context, id uint32) *Tree {
	h.t.Helper()
	d := Descriptor{Layout: LayoutSlotted, KeyFormat: KeyBytes}
	if err := h.dirs.Create(ctx, id, d); err != nil {
		h.t.Fatalf("create tree %d: %v", id, err)
	}
	tr, err := h.dirs.Open(ctx, id)
	if err != nil {
		h.t.Fatalf("open tree %d: %v", id, err)
	}
	return tr
}

// sysTree creates system tree id and opens it.
func (h *harness) sysTree(ctx context.Context, id uint32) *Tree {
	h.t.Helper()
	d, ok := SystemDescriptor(id)
	if !ok {
		h.t.Fatalf("tree %d is not a system tree", id)
	}
	if err := h.dirs.Create(ctx, id, d); err != nil {
		h.t.Fatalf("create tree %d: %v", id, err)
	}
	tr, err := h.dirs.Open(ctx, id)
	if err != nil {
		h.t.Fatalf("open tree %d: %v", id, err)
	}
	return tr
}

// subtree creates nodeID's dense sub-tree and returns its handle.
func (h *harness) subtree(ctx context.Context, nodeID uint64) *Tree {
	h.t.Helper()
	if err := h.forest.Create(ctx, nodeID); err != nil {
		h.t.Fatalf("create sub-tree %d: %v", nodeID, err)
	}
	st := h.forest.Subtree(nodeID)
	return &st
}

// leafLogger returns a fresh Logger of redo-only SYS records, the logger a
// system-tree writer uses (btree.RecordLogger).
func (h *harness) leafLogger() *RecordLogger {
	return &RecordLogger{Logger: h.logger, Type: wal.RecSys, Main: wal.AppendSysMain(nil, wal.SysStatsPut, nil)}
}

// readPage copies a consistent image of page of file k.
func (h *harness) readPage(ctx context.Context, k pagefile.FileKind, page uint64) (*[PageSize]byte, error) {
	var words [PageSize / 8]uint64
	if err := h.pager.ReadPage(ctx, k, page, &words); err != nil {
		return nil, err
	}
	var img [PageSize]byte
	for i := range words {
		le.PutUint64(img[8*i:], words[i])
	}
	return &img, nil
}

// testReclaimer records the pages handed to it. A page handed over twice is
// a defect (Reclaimer contract: never handed out twice).
type testReclaimer struct {
	mu      sync.Mutex
	retired map[pagefile.FileKind][]uint64
	dup     []uint64
	after   func(pages []uint64) // when set, runs after each hand-over
}

func newTestReclaimer() *testReclaimer {
	return &testReclaimer{retired: map[pagefile.FileKind][]uint64{}}
}

// Retire implements Reclaimer.
func (r *testReclaimer) Retire(k pagefile.FileKind, pages []uint64) {
	if r.after != nil {
		defer r.after(pages)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range pages {
		if slices.Contains(r.retired[k], p) {
			r.dup = append(r.dup, p)
		}
		r.retired[k] = append(r.retired[k], p)
	}
}

// list returns a sorted copy of the pages of k retired so far.
func (r *testReclaimer) list(k pagefile.FileKind) []uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := slices.Clone(r.retired[k])
	slices.Sort(out)
	return out
}

// duplicates returns the pages retired more than once.
func (r *testReclaimer) duplicates() []uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.dup)
}
