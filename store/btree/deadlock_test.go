package btree

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Deterministic regressions of the latch-order and resource-wait fixes of
// sprint 382 task 3436 (NOTE 4695): each test forces the interleaving that
// deadlocked before the fix and asserts the fixed protocol.

// waitFor polls cond every millisecond until it holds or d elapses.
func waitFor(d time.Duration, cond func() bool) bool {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if cond() {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return cond()
}

// frameOf returns the resident frame of page of file k.
func (h *harness) frameOf(t testing.TB, k pagefile.FileKind, page uint64) uint32 {
	t.Helper()
	f, ok := h.pages.Lookup(uint8(k), page)
	if !ok {
		t.Fatalf("%s page %d not resident", k, page)
	}
	return f
}

// TestSharedDescentReleasesHolder is the regression of FINDING 4649 (fix 1):
// a shared-mode descent must release the root holder before it waits for the
// root's latch, because a root split or shrink latches the root first and
// the holder after. The test plays the SMO: it X-latches the root R, lets a
// shared descent park on R, then checks the holder H carries no shared latch
// and takes H exclusively (the SMO's next latch) within a deadline. Before the
// fix the descent held H shared while parked on R: a deadlock.
func TestSharedDescentReleasesHolder(t *testing.T) {
	for _, tc := range []struct {
		name string
		// setup returns the tree, its holder page and its root page.
		setup func(ctx context.Context, h *harness) (*Tree, pagefile.FileKind, uint64, uint64)
	}{
		{"dense-subtree/root-layer-leaf", func(ctx context.Context, h *harness) (*Tree, pagefile.FileKind, uint64, uint64) {
			st := h.subtree(ctx, 7)
			fillFixed(ctx, h.t, h, st, 10)
			layerRoot, err := forestRoot(h.liveSource(ctx))
			if err != nil {
				h.t.Fatal(err)
			}
			key := nodeKey(7)
			v, _, _, err := h.forest.layer.Get(ctx, key[:], nil)
			if err != nil {
				h.t.Fatal(err)
			}
			return st, pagefile.FileKindDense, layerRoot, le.Uint64(v)
		}},
		{"index-tree/root-directory", func(ctx context.Context, h *harness) (*Tree, pagefile.FileKind, uint64, uint64) {
			tr := h.userTree(ctx, FirstUserTree)
			if err := tr.Insert(ctx, Entry{Key: []byte("k"), Value: []byte("v")}, h.leafLogger()); err != nil {
				h.t.Fatal(err)
			}
			dirPage, _ := dirLocation(tr.id)
			return tr, pagefile.FileKindIndex, dirPage, mustRoot(ctx, h.t, h, tr)
		}},
		{"root-layer/meta-page", func(ctx context.Context, h *harness) (*Tree, pagefile.FileKind, uint64, uint64) {
			h.subtree(ctx, 1)
			root, err := forestRoot(h.liveSource(ctx))
			if err != nil {
				h.t.Fatal(err)
			}
			return &h.forest.layer, pagefile.FileKindDense, pagefile.MetaPageNo, root
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testCtx(t, 30*time.Second)
			h := newHarness(t, harnessOpts{sub: deepFixed})
			tr, k, holder, root := tc.setup(ctx, h)
			key := make([]byte, tr.desc.KeyWidth)
			if tr.desc.Layout == LayoutSlotted {
				key = []byte("k")
			}
			fr, err := h.pager.LatchExclusive(ctx, k, root) // the SMO's root latch
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				var p path
				failed := pagecache.UnmappedFrame
				err := tr.descend(ctx, key, 0, modeShared, &p, &failed)
				tr.env.releasePath(&p)
				done <- err
			}()
			if !waitFor(5*time.Second, func() bool { return h.frames.State(fr).Waiters() }) {
				h.frames.ExclusiveRelease(fr)
				t.Fatal("the shared descent never waited for the root latch")
			}
			fh := h.frameOf(t, k, holder)
			if n := h.frames.State(fh).Shared(); n != 0 {
				h.frames.ExclusiveRelease(fr)
				t.Fatalf("holder page %d keeps %d shared latch(es) while the descent waits for root %d", holder, n, root)
			}
			hctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			defer cancel()
			fh2, err := h.pager.LatchExclusive(hctx, k, holder) // the SMO's holder latch
			if err != nil {
				h.frames.ExclusiveRelease(fr)
				t.Fatalf("SMO could not latch the holder after the root: %v (deadlock)", err)
			}
			h.frames.ExclusiveRelease(fh2)
			h.frames.ExclusiveRelease(fr)
			if err := <-done; err != nil {
				t.Fatalf("shared descent: %v", err)
			}
		})
	}
}

// TestStaleRootRestarts checks Tree.staleRoot (fix 1): a shared descent that
// latched a page which is no longer the root (split meanwhile) restarts and
// releases its latch; a page the holder still names as root but that fails
// its check is corruption, never an endless restart.
func TestStaleRootRestarts(t *testing.T) {
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{sub: deepFixed})
	st := h.subtree(ctx, 3)
	key := nodeKey(3)
	subRoot := func() uint64 {
		v, _, _, err := h.forest.layer.Get(ctx, key[:], nil)
		if err != nil {
			t.Fatal(err)
		}
		return le.Uint64(v)
	}
	fillFixed(ctx, t, h, st, 4) // one full root leaf
	oldRoot := subRoot()
	if err := st.Insert(ctx, Entry{Key: fixedKey(deepFixed, 9), Value: make([]byte, 8)}, h.leafLogger()); err != nil {
		t.Fatal(err)
	}
	newRoot := subRoot()
	if newRoot == oldRoot {
		t.Fatal("the root did not split")
	}
	probe := func(page uint64) error {
		var p path
		failed := pagecache.UnmappedFrame
		r, err := st.env.open(ctx, page, modeShared, &failed)
		if err != nil {
			t.Fatal(err)
		}
		p.steps[0], p.depth = step{r: r, slot: -1}, 1
		err = st.staleRoot(ctx, &p, &failed, "test")
		if n := h.frames.State(r.f).Shared(); n != 0 {
			t.Fatalf("staleRoot left %d shared latch(es) on page %d", n, page)
		}
		return err
	}
	if err := probe(oldRoot); !errors.Is(err, errRestart) {
		t.Fatalf("stale root: %v, want errRestart", err)
	}
	if err := probe(newRoot); !errors.Is(err, pagefile.ErrCorrupt) {
		t.Fatalf("current root failing its check: %v, want corruption", err)
	}
}

// TestSplitYieldsCreditsUnderFullPool is the regression of FINDING 4652
// (fix 4): k writers each hold record credits that together leave less than
// one SMO's credits in the pool (cap = half the minimum WAL buffer), and each
// write needs a root split. Before the fix every writer asked for SMO
// credits while holding its own: no one released, all waited forever. Now
// each yields its credits, so all complete, and each holds its full balance
// again at LogLeaf.
func TestSplitYieldsCreditsUnderFullPool(t *testing.T) {
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{walBuffer: wal.MinBufferBytes, latency: true})
	const k = 4
	held := (wal.MinBufferBytes/2 - smoCredits/2) / k // k·held + smoCredits > cap
	if k*held+smoCredits <= wal.MinBufferBytes/2 || k*held > wal.MinBufferBytes/2 {
		t.Fatalf("held %d does not saturate the credit cap", held)
	}
	trees := make([]*Tree, k)
	for i := range trees {
		trees[i] = h.userTree(ctx, FirstUserTree+uint32(i))
		for j := range 16 { // 16 entries of 1 018 bytes: the 17th splits
			if err := trees[i].Insert(ctx, Entry{Key: []byte{byte(j)}, Value: make([]byte, 1000)}, h.leafLogger()); err != nil {
				t.Fatal(err)
			}
		}
		if _, sh, err := checkTreeShape(h.liveSource(ctx), pagefile.FileKindIndex, trees[i], mustRoot(ctx, t, h, trees[i]), h.allocs[pagefile.FileKindIndex].Extent()); err != nil || sh.height != 1 {
			t.Fatalf("tree %d: height %d, %v; want one full leaf", i, sh.height, err)
		}
	}
	var all sync.WaitGroup
	all.Add(k)
	errs := make(chan error, k)
	for i := range k {
		go func() {
			fl := &fillLogger{inner: h.leafLogger(), marker: 'x'}
			fl.inner.Credits = new(wal.Credits)
			if err := h.wal.AcquireCredits(ctx, fl.inner.Credits, held); err != nil {
				all.Done()
				errs <- err
				return
			}
			all.Done()
			all.Wait() // every writer holds its credits
			err := trees[i].Insert(ctx, Entry{Key: []byte{0xff}, Value: make([]byte, 1000)}, fl)
			h.wal.ReleaseCredits(fl.inner.Credits)
			if err == nil && fl.heldAtLog != held {
				err = errors.New("credits not taken back before LogLeaf")
			}
			errs <- err
		}()
	}
	for range k {
		if err := <-errs; err != nil {
			t.Fatalf("writer: %v (deadline: hold-and-wait on WAL credits)", err)
		}
	}
	for _, tr := range trees {
		if _, sh, err := checkTreeShape(h.liveSource(ctx), pagefile.FileKindIndex, tr, mustRoot(ctx, t, h, tr), h.allocs[pagefile.FileKindIndex].Extent()); err != nil || sh.height != 2 {
			t.Fatalf("after split: height %d, %v", sh.height, err)
		}
	}
}

// gateReader is a PageReader that holds every read up to hold, so that
// readers running at once overlap, and records the largest overlap.
type gateReader struct {
	inner  pagefile.PageReader
	hold   time.Duration
	inside atomic.Int32
	most   atomic.Int32
}

func (g *gateReader) ReadPage(ctx context.Context, k pagefile.FileKind, page uint64, dst *[PageSize / 8]uint64) error {
	n := g.inside.Add(1)
	defer g.inside.Add(-1)
	for {
		m := g.most.Load()
		if n <= m || g.most.CompareAndSwap(m, n) {
			break
		}
	}
	waitFor(g.hold, func() bool { return g.inside.Load() > 1 })
	if g.inside.Load() > 1 {
		g.most.CompareAndSwap(1, g.inside.Load())
	}
	return g.inner.ReadPage(ctx, k, page, dst)
}

// TestTwoPageAllocationToken is the regression of FINDING 4656 (fix 8): with
// MaxPending = 2, N root splits of distinct dense sub-trees run at once, each
// needing two pages. Every space-map read inside an allocation is held so
// that concurrent allocations overlap: before the fix two splits each held
// one slot and waited for a second (deadlock; overlap 2). Now the nest token
// admits one two-page allocation at a time: overlap 1, and all complete.
func TestTwoPageAllocationToken(t *testing.T) {
	ctx := testCtx(t, 30*time.Second)
	gate := &gateReader{}
	h := newHarness(t, harnessOpts{sub: deepFixed, maxPending: 2, reader: func(r pagefile.PageReader) pagefile.PageReader {
		gate.inner = r
		return gate
	}})
	const n = 4
	subs := make([]*Tree, n)
	for i := range subs {
		subs[i] = h.subtree(ctx, uint64(i+1))
		fillFixed(ctx, t, h, subs[i], 4) // full root leaf: the next insert splits the root
	}
	gate.hold, gate.most = 50*time.Millisecond, atomic.Int32{}
	errs := make(chan error, n)
	start := make(chan struct{})
	for i := range n {
		go func() {
			<-start
			errs <- subs[i].Insert(ctx, Entry{Key: fixedKey(deepFixed, 100), Value: make([]byte, 8)}, h.leafLogger())
		}()
	}
	close(start)
	for range n {
		if err := <-errs; err != nil {
			t.Fatalf("root split: %v (deadline: two-page allocations hold-and-wait)", err)
		}
	}
	if m := gate.most.Load(); m > 1 {
		t.Fatalf("%d allocations read the space map at once with MaxPending 2: a two-page allocation waited holding a slot", m)
	}
	if _, _, err := checkForest(h.liveSource(ctx), h.forest, h.allocs[pagefile.FileKindDense].Extent()); err != nil {
		t.Fatal(err)
	}
}

// TestPrefaultMapsMakesResident checks fix 9 (FINDING 4657) at unit level:
// prefaultMaps, run holding no latch, makes the space-map page of a page an
// SMO may retire resident, so the SMO's metadata latches (taken last) do not
// wait for a read while tree pages are latched. The page lies in space-map
// group 1, whose map page no one has faulted yet.
func TestPrefaultMapsMakesResident(t *testing.T) {
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{})
	tr := h.userTree(ctx, FirstUserTree)
	k := pagefile.FileKindIndex
	var page, mapPage uint64
	for p := uint64(1 << 12); ; p += 1 << 12 {
		g, mp, _, ok := pagefile.SpaceMapLocate(k, p)
		if ok && g == 1 && p != mp && !pagefile.IsReservedPage(k, p) {
			page, mapPage = p, mp
			break
		}
		if p > 1<<24 {
			t.Fatal("no page of space-map group 1 found")
		}
	}
	if err := h.allocs[k].Cover(page); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.pages.Lookup(uint8(k), mapPage); ok {
		t.Fatalf("map page %d resident before the test", mapPage)
	}
	if err := tr.env.prefaultMaps(ctx, 0, page); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.pages.Lookup(uint8(k), mapPage); !ok {
		t.Fatalf("map page %d not resident after prefaultMaps", mapPage)
	}
}

// TestLockAtIgnoresLatchOnlyVersionChanges is the deterministic regression of
// the split livelock found by TestConcurrentStress: between a structure
// modification's optimistic descent and its exclusive latch, another
// goroutine latching the page and releasing it unchanged (a modification
// that found the page changed and gave up) advances the frame version. lockAt
// must take the page — its LSN, hence its content, is unchanged — and must
// still restart when the page did change (a logged insert).
func TestLockAtIgnoresLatchOnlyVersionChanges(t *testing.T) {
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{})
	tr := h.userTree(ctx, FirstUserTree)
	if err := tr.Insert(ctx, Entry{Key: []byte("a"), Value: []byte("v")}, h.leafLogger()); err != nil {
		t.Fatal(err)
	}
	descendRoot := func() step {
		t.Helper()
		var p path
		failed := pagecache.UnmappedFrame
		if err := tr.descend(ctx, []byte("a"), 0, modeOptimistic, &p, &failed); err != nil {
			t.Fatal(err)
		}
		st := p.steps[p.depth-1]
		if !tr.env.valid(&st.r) {
			t.Fatal("descent did not validate")
		}
		tr.env.releasePath(&p)
		return st
	}
	lock := func(st *step) error {
		s, err := tr.env.newSMO(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tr.env.release(s)
		_, err = tr.env.lockAt(ctx, s, st)
		return err
	}
	k := pagefile.FileKindIndex

	st := descendRoot()
	f, err := h.pager.LatchExclusive(ctx, k, st.r.page) // latched, unchanged
	if err != nil {
		t.Fatal(err)
	}
	h.frames.ExclusiveRelease(f)
	if h.frames.State(f).Version() == uint64(st.r.v) {
		t.Fatal("an exclusive latch release did not advance the version: the test proves nothing")
	}
	if err := lock(&st); err != nil {
		t.Fatalf("lockAt after a latch-only version change: %v, want the latch", err)
	}

	st = descendRoot()
	if err := tr.Insert(ctx, Entry{Key: []byte("b"), Value: []byte("v")}, h.leafLogger()); err != nil {
		t.Fatal(err)
	}
	if err := lock(&st); !errors.Is(err, errRestart) {
		t.Fatalf("lockAt after a logged change: %v, want errRestart", err)
	}
}
