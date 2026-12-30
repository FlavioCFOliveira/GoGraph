package btree

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// The hand-over of the pages of a released tree goes on after an error (rmp #4168). The pages were
// left RETIRED until the next open, and the retry of a failed bulk load began again at a page that
// could be in use by another tree.

// ctx4168 is a context whose looks (Err) fail when fail says so. Every page read of a walk looks
// at its context once.
type ctx4168 struct {
	context.Context //nolint:containedctx // it is a context: this one with a hook in Err
	fail            func() error
}

func (c ctx4168) Err() error {
	if err := c.fail(); err != nil {
		return err
	}
	return c.Context.Err()
}

// at4168 fails look k of ctx with err; k = 0 fails none. looks counts them.
func at4168(ctx context.Context, k int64, err error, looks *atomic.Int64) ctx4168 {
	return ctx4168{Context: ctx, fail: func() error {
		if looks.Add(1) == k {
			return err
		}
		return nil
	}}
}

var stops4168 = []error{pagecache.ErrCacheExhausted, pagecache.ErrWouldBlock, context.Canceled}

// finish4168 goes on as purge does: a release that failed is tried again, and one whose entry is
// clear is done.
func finish4168(ctx context.Context, t *testing.T, h *harness, id uint32, err error) {
	t.Helper()
	if err != nil {
		if err := h.dirs.Release(ctx, id); err != nil && !errors.Is(err, ErrTreeNotFound) {
			t.Fatalf("the release tried again: %v", err)
		}
	}
	if err := h.dirs.FinishReleases(ctx); err != nil {
		t.Fatalf("FinishReleases: %v", err)
	}
}

// free4168 frees the pages of index.bin handed over so far, as the page reclaimer does: a page that
// is not RETIRED was handed over twice.
func free4168(ctx context.Context, t *testing.T, h *harness) []uint64 {
	t.Helper()
	h.reclaim.mu.Lock()
	pages := h.reclaim.retired[pagefile.FileKindIndex]
	h.reclaim.retired[pagefile.FileKindIndex] = nil
	h.reclaim.mu.Unlock()
	freePages4168(ctx, t, h, pages)
	return pages
}

// freePages4168 frees pages, which must be RETIRED.
func freePages4168(ctx context.Context, t *testing.T, h *harness, pages []uint64) {
	t.Helper()
	e := h.dirs.env
	free := func(pages []uint64) error {
		s, err := e.newSMO(ctx)
		if err != nil {
			return err
		}
		defer e.release(s)
		pe, err := e.lockPage(ctx, s, pagefile.SpaceMapPageOf(0))
		if err != nil {
			return err
		}
		for _, p := range pages {
			if err := e.alloc.Free(p, func(al pagefile.Allocation) error {
				w, shift, _ := pagefile.SpaceMapField(al.PageInGroup)
				word := le.Uint64(pe.img[8*w:])
				if c := pagefile.SpaceCodeAt(word, shift); c != pagefile.SpaceRetired || al.MapPage != pe.r.page {
					return fmt.Errorf("page %d has space-map code %d", p, c)
				}
				le.PutUint64(pe.img[8*w:], pagefile.WithSpaceCode(word, shift, pagefile.SpaceFree))
				pe.dirty.add(8*w, 8*w+8)
				pe.ops.MapSet(al.PageInGroup, uint8(pagefile.SpaceFree))
				return nil
			}); err != nil {
				return err
			}
		}
		return e.commitRecord(s, wal.RecSys, wal.AppendSysMain(s.main[:0], wal.SysPageFree, nil))
	}
	for c := range slices.Chunk(pages, 100) {
		if err := free(c); err != nil {
			t.Fatalf("free the pages handed over: %v", err)
		}
	}
}

// retired4168 returns the pages of index.bin that are RETIRED.
func retired4168(ctx context.Context, t *testing.T, h *harness) []uint64 {
	t.Helper()
	img, err := h.readPage(ctx, pagefile.FileKindIndex, pagefile.SpaceMapPageOf(0))
	if err != nil {
		t.Fatal(err)
	}
	var out []uint64
	for i := range uint32(pagefile.SpaceMapGroupPages) {
		if w, shift, ok := pagefile.SpaceMapField(i); ok && pagefile.SpaceCodeAt(le.Uint64(img[8*w:]), shift) == pagefile.SpaceRetired {
			out = append(out, uint64(i))
		}
	}
	return out
}

// load4168 creates tree id with es and returns its pages.
func load4168(ctx context.Context, t *testing.T, h *harness, id uint32, es []kv) (*Tree, []uint64) {
	t.Helper()
	tr := h.userTree(ctx, id)
	if err := tr.BulkLoad(ctx, entriesOf(es, -1, nil)); err != nil {
		t.Fatal(err)
	}
	return tr, holds4168(ctx, t, h, tr, es)
}

// holds4168 checks that tr holds es, on pages that are its own, and returns them.
func holds4168(ctx context.Context, t *testing.T, h *harness, tr *Tree, es []kv) []uint64 {
	t.Helper()
	src := h.liveSource(ctx)
	got, pages, err := checkDirTree(src, tr, h.allocs[pagefile.FileKindIndex].Extent())
	if err == nil {
		err = errors.Join(sameEntries(got, es), checkAllocated(src, pagefile.FileKindIndex, pages, pagefile.SpaceAllocated))
	}
	if err != nil {
		t.Fatalf("tree %d is damaged: %v", tr.id, err)
	}
	return pages
}

// TestReleaseGoesOnAfterEachFailedRead: one error at each page read of the last walk of a release,
// in turn. The pages handed over before it are freed, and a new tree with the same id is built on
// them, before the walk goes on. Every page is handed over once, the new tree is left alone, and
// the next one finds all the space again. The short layer takes every seventh read, from a random one.
func TestReleaseGoesOnAfterEachFailedRead(t *testing.T) {
	env := testfw.Begin(t)
	ctx, r := testCtx(t, 5*time.Minute), env.Rand()
	h := newHarness(t, harnessOpts{frames: 512})
	big, small := bigBulkEntries(1000), bigBulkEntries(60)
	const id = FirstUserTree

	_, pages := load4168(ctx, t, h, id, big)
	if len(pages) <= 128 {
		t.Fatalf("%d pages: the walk hands over 128 at a time", len(pages))
	}
	drop := func(ctx context.Context) error {
		t.Helper()
		if err := h.dirs.Drop(context.WithoutCancel(ctx), id); err != nil {
			t.Fatal(err)
		}
		return h.dirs.Release(ctx, id)
	}
	var clean atomic.Int64
	if err := drop(at4168(ctx, 0, nil, &clean)); err != nil {
		t.Fatal(err)
	}
	if got := free4168(ctx, t, h); len(got) != len(pages) {
		t.Fatalf("%d pages handed over, want %d", len(got), len(pages))
	}
	top := slices.Max(pages)

	step := int64(7)
	if testfw.Layer() >= testfw.Soak {
		step = 1
	}
	// The last looks of a release are those of its last walk.
	reads, tried, left := int64(len(pages)), 0, 0
	for k := clean.Load() - reads + 1 + r.Int64N(step); k <= clean.Load(); k += step {
		tried++
		_, pages := load4168(ctx, t, h, id, big)
		if m := slices.Max(pages); m > top {
			t.Fatalf("read %d: a new tree reaches page %d, past %d: space was lost", k, m, top)
		}
		var looks atomic.Int64
		err := drop(at4168(ctx, k, stops4168[r.IntN(len(stops4168))], &looks))
		if looks.Load() < k {
			t.Fatalf("the release looked %d times, not %d", looks.Load(), k)
		}
		if _, flags, derr := dirEntry(h.liveSource(ctx), id); derr != nil || flags != 0 {
			t.Fatalf("read %d is not of the last walk: flags %#x, %v", k, flags, derr)
		}
		first := free4168(ctx, t, h)
		if len(first) < len(pages) {
			left++
		}
		again, _ := load4168(ctx, t, h, id, small) // the id and the pages are in use again
		if err != nil {
			err = h.dirs.Release(ctx, id)
			if err != nil && !errors.Is(err, ErrTreeNotFound) {
				t.Fatalf("read %d: the release tried again meets the new tree of its id: %v", k, err)
			}
		}
		finish4168(ctx, t, h, id, nil)
		holds4168(ctx, t, h, again, small)
		rest := free4168(ctx, t, h)
		got := slices.Sorted(slices.Values(append(first, rest...)))
		slices.Sort(pages)
		if !slices.Equal(got, pages) || len(retired4168(ctx, t, h)) != 0 {
			t.Fatalf("read %d: %d pages handed over, want %d; %d stay RETIRED", k, len(got), len(pages), len(retired4168(ctx, t, h)))
		}
		if err := drop(ctx); err != nil {
			t.Fatal(err)
		}
		free4168(ctx, t, h)
	}
	t.Logf("%d reads failed, one in each release", tried)
	if left != tried {
		t.Errorf("%d of %d errors left pages behind", left, tried)
	}
}

// failMarked4168 runs a bulk load of es into tree id that fails at its end, and whose abort cannot
// mark its pages, because the first leaf looks damaged for a while.
func failMarked4168(ctx context.Context, t *testing.T, h *harness, id uint32, es []kv) {
	t.Helper()
	errSrc := errors.New("source failed")
	var leaf, owner uint64
	err := h.userTree(ctx, id).BulkLoad(ctx, func(yield func(Entry, error) bool) {
		for i, x := range es {
			if i == 1 {
				for _, a := range anchorSlots(ctx, t, h) {
					leaf = max(leaf, a)
				}
			}
			if !yield(Entry{Key: x.k, Value: x.v}, nil) {
				return
			}
		}
		owner = setOwner(ctx, t, h, leaf, ^uint64(0)>>1)
		yield(Entry{}, errSrc)
	})
	if !errors.Is(err, errSrc) || !errors.Is(err, pagefile.ErrCorrupt) {
		t.Fatalf("load with a failing abort: %v", err)
	}
	setOwner(ctx, t, h, leaf, owner)
}

// afterFirst4168 is ctx with one failed look, the first after pages have been handed over.
func afterFirst4168(ctx context.Context, h *harness, hit *atomic.Bool) ctx4168 {
	return ctx4168{Context: ctx, fail: func() error {
		if len(h.reclaim.list(pagefile.FileKindIndex)) > 0 && hit.CompareAndSwap(false, true) {
			return pagecache.ErrCacheExhausted
		}
		return nil
	}}
}

// TestLostAnchorIsNotWalkedAgain: the retirement of a failed bulk load stops while it hands its
// pages over. The pages before that are freed and hold another tree when the next load comes. That
// tree keeps its pages, and the rest of the load is handed over.
func TestLostAnchorIsNotWalkedAgain(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 2*time.Minute)
	h := newHarness(t, harnessOpts{frames: 512})
	es := bigBulkEntries(1100)
	failMarked4168(ctx, t, h, FirstUserTree, es)

	// The next load retires them. A read fails after the first pages are handed over.
	var hit atomic.Bool
	fault := afterFirst4168(ctx, h, &hit)
	if err := h.userTree(ctx, FirstUserTree+1).BulkLoad(fault, entriesOf(es[:3], -1, nil)); err != nil {
		t.Fatal(err)
	}
	freed := free4168(ctx, t, h)
	if !hit.Load() || len(freed) == 0 || len(retired4168(ctx, t, h)) == 0 {
		t.Fatalf("no hand-over was stopped: hit %t, %d freed", hit.Load(), len(freed))
	}

	// Another tree grows into the freed pages.
	live, lg := h.userTree(ctx, FirstUserTree+2), h.leafLogger()
	for _, x := range es {
		if err := live.Insert(ctx, Entry{Key: x.k, Value: x.v}, lg); err != nil {
			t.Fatal(err)
		}
	}
	reused := 0
	for _, p := range holds4168(ctx, t, h, live, es) {
		if slices.Contains(freed, p) {
			reused++
		}
	}
	if reused != len(freed) {
		t.Fatalf("%d of %d freed pages are in use again", reused, len(freed))
	}

	// The next load, and purge, come back to what is left.
	if err := h.userTree(ctx, FirstUserTree+3).BulkLoad(ctx, entriesOf(es[:3], -1, nil)); err != nil {
		t.Errorf("the next load: %v", err)
	}
	if err := h.dirs.FinishReleases(ctx); err != nil {
		t.Errorf("FinishReleases: %v", err)
	}
	holds4168(ctx, t, h, live, es)
	free4168(ctx, t, h)
	holds4168(ctx, t, h, live, es)
	if n := len(retired4168(ctx, t, h)); n != 0 {
		t.Errorf("%d pages stay RETIRED", n)
	}
	if err := auditIndexPages(ctx, h, []uint32{FirstUserTree, FirstUserTree + 1, FirstUserTree + 2, FirstUserTree + 3}); err != nil {
		t.Error(err)
	}
}

// TestAbortedLoadGoesOnHandingOver: the abort of a bulk load cannot read a page while it hands its
// pages over.
func TestAbortedLoadGoesOnHandingOver(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, time.Minute)
	h := newHarness(t, harnessOpts{frames: 512})
	es := bigBulkEntries(1100)
	errSrc := errors.New("source failed")
	var page, owner uint64 // a page not handed over yet, damaged for a while
	h.reclaim.after = func(handed []uint64) {
		if page != 0 {
			return
		}
		for _, p := range retired4168(ctx, t, h) {
			if !slices.Contains(handed, p) {
				page = p
			}
		}
		if page != 0 {
			owner = setOwner(ctx, t, h, page, ^uint64(0)>>1)
		}
	}
	tr := h.userTree(ctx, FirstUserTree)
	if err := tr.BulkLoad(ctx, entriesOf(es, len(es)-1, errSrc)); !errors.Is(err, errSrc) || !errors.Is(err, pagefile.ErrCorrupt) {
		t.Fatalf("BulkLoad = %v, want the error of the source and that of the abort", err)
	}
	if page == 0 {
		t.Fatal("the load has too few pages")
	}
	setOwner(ctx, t, h, page, owner)
	free4168(ctx, t, h)
	if err := h.dirs.FinishReleases(ctx); err != nil {
		t.Fatal(err)
	}
	free4168(ctx, t, h)
	if n := len(retired4168(ctx, t, h)); n != 0 {
		t.Errorf("%d pages stay RETIRED", n)
	}
	if err := auditIndexPages(ctx, h, []uint32{FirstUserTree}); err != nil {
		t.Error(err)
	}
}

// TestResumeReleasesHandsOverAllOrFails: after ResumeReleases returns nil no page waits, because
// the reclaimer then queues every RETIRED page it finds. An error in its last walk is reported, and
// the next call hands over the rest, each page once.
func TestResumeReleasesHandsOverAllOrFails(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, time.Minute)
	h := newHarness(t, harnessOpts{frames: 512})
	tr, pages := load4168(ctx, t, h, FirstUserTree, bigBulkEntries(1000))
	if err := h.dirs.Drop(ctx, tr.id); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.dirs.markReleasing(ctx, tr.id); err != nil {
		t.Fatal(err)
	}
	broken := true
	stop := ctx4168{Context: ctx, fail: func() error {
		if broken && len(h.reclaim.list(pagefile.FileKindIndex)) > 0 {
			return pagecache.ErrCacheExhausted
		}
		return nil
	}}
	if err := h.dirs.ResumeReleases(stop); !errors.Is(err, pagecache.ErrCacheExhausted) {
		t.Fatalf("ResumeReleases = %v, want the error of the read", err)
	}
	if n := len(h.reclaim.list(pagefile.FileKindIndex)); n == 0 || n == len(pages) {
		t.Fatalf("%d of %d pages handed over: the walk was not stopped in the middle", n, len(pages))
	}
	broken = false
	if err := h.dirs.ResumeReleases(stop); err != nil {
		t.Fatal(err)
	}
	slices.Sort(pages)
	if got := h.reclaim.list(pagefile.FileKindIndex); !slices.Equal(got, pages) {
		t.Errorf("%d pages handed over, want %d, each once", len(got), len(pages))
	}
}

// TestConcurrentReleasesHandOverOnce: trees are released at the same time, with errors, while
// others go on with what is left. Every page is handed over once.
func TestConcurrentReleasesHandOverOnce(t *testing.T) {
	env := testfw.Begin(t)
	ctx := testCtx(t, 2*time.Minute)
	h := newHarness(t, harnessOpts{frames: 512})
	var want []uint64
	const trees = 8
	for i := range uint32(trees) {
		_, pages := load4168(ctx, t, h, FirstUserTree+i, bigBulkEntries(300))
		want = append(want, pages...)
		if err := h.dirs.Drop(ctx, FirstUserTree+i); err != nil {
			t.Fatal(err)
		}
	}
	var stops atomic.Int64
	faulty := func(r *rand.Rand) context.Context {
		return ctx4168{Context: ctx, fail: func() error {
			if r.IntN(20) == 0 {
				stops.Add(1)
				return stops4168[r.IntN(len(stops4168))]
			}
			return nil
		}}
	}
	var wg sync.WaitGroup
	for i := range uint32(trees) {
		fctx := faulty(env.Fork())
		wg.Go(func() {
			for ctx.Err() == nil {
				if err := h.dirs.Release(fctx, FirstUserTree+i); err == nil || errors.Is(err, ErrTreeNotFound) {
					break
				}
			}
			for ctx.Err() == nil && h.dirs.FinishReleases(fctx) != nil { //nolint:revive // the loop is the retry
			}
		})
	}
	wg.Wait()
	if err := h.dirs.FinishReleases(ctx); err != nil {
		t.Fatal(err)
	}
	slices.Sort(want)
	if got := h.reclaim.list(pagefile.FileKindIndex); !slices.Equal(got, want) {
		t.Errorf("%d pages handed over, want %d, each once; %d errors", len(got), len(want), stops.Load())
	}
	if stops.Load() == 0 {
		t.Error("no error was injected")
	}
}

// TestCrashDuringHandOver cuts the log at records from the start of two hand-overs that an error
// stops: of a released tree, and of a failed load. Between the error and the end, the pages already
// handed over are freed and hold a new tree. At every cut the next open finds each page of the file
// in a tree or RETIRED, never both, and nothing handed over that is not RETIRED.
func TestCrashDuringHandOver(t *testing.T) {
	env := testfw.Begin(t)
	ctx := testCtx(t, 5*time.Minute)
	h := newHarness(t, harnessOpts{frames: 512})
	es := bigBulkEntries(1000)
	const id = FirstUserTree
	ids := []uint32{id, id + 1, id + 2}

	load4168(ctx, t, h, id, es)
	if err := h.dirs.Drop(ctx, id); err != nil {
		t.Fatal(err)
	}
	from := uint64(h.wal.InsertPos())
	var hit, hit2 atomic.Bool
	if err := h.dirs.Release(afterFirst4168(ctx, h, &hit), id); err != nil {
		t.Fatal(err)
	}
	free4168(ctx, t, h)
	load4168(ctx, t, h, id, es[:300]) // the same id, on the freed pages
	if err := h.dirs.FinishReleases(ctx); err != nil {
		t.Fatal(err)
	}
	free4168(ctx, t, h)

	failMarked4168(ctx, t, h, id+1, es)
	if err := h.userTree(ctx, id+2).BulkLoad(afterFirst4168(ctx, h, &hit2), entriesOf(es[:3], -1, nil)); err != nil {
		t.Fatal(err)
	}
	free4168(ctx, t, h)
	lg := h.leafLogger()
	tr, err := h.dirs.Open(ctx, id+2)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range es[3:300] {
		if err := tr.Insert(ctx, Entry{Key: x.k, Value: x.v}, lg); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.dirs.FinishReleases(ctx); err != nil {
		t.Fatal(err)
	}
	free4168(ctx, t, h)
	if !hit.Load() || !hit2.Load() {
		t.Fatal("no hand-over was stopped")
	}
	if err := h.wal.Sync(); err != nil {
		t.Fatal(err)
	}

	log, err := wal.OpenLogWithOptions(h.walPath, wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	step := 23
	if testfw.Layer() >= testfw.Soak {
		step = 1
	}
	sh := &shadow{pages: map[shadowKey]*[PageSize]byte{}}
	n, cuts, found := env.Rand().IntN(step), 0, 0
	for f := range log.Frames() {
		rv, err := wal.DecodeRecord(f.Payload)
		if err != nil {
			t.Fatal(err)
		}
		lsn := f.Pos + wal.PagedHeaderSize + uint64(len(f.Payload))
		if err := sh.apply(rv, lsn); err != nil {
			t.Fatal(err)
		}
		n++
		if lsn <= from || n%step != 0 {
			continue
		}
		cuts++
		cut := installShadow(ctx, t, sh.clone(), harnessOpts{frames: 512})
		if err := cut.dirs.ResumeReleases(ctx); err != nil {
			t.Fatalf("cut at %d: ResumeReleases: %v", lsn, err)
		}
		left := retired4168(ctx, t, cut) // what the scan of the reclaimer finds
		for _, p := range cut.reclaim.list(pagefile.FileKindIndex) {
			if !slices.Contains(left, p) {
				t.Fatalf("cut at %d: page %d is handed over and not RETIRED", lsn, p)
			}
		}
		if d := cut.reclaim.duplicates(); len(d) > 0 {
			t.Fatalf("cut at %d: handed over twice: %v", lsn, d)
		}
		found = max(found, len(left))
		freePages4168(ctx, t, cut, left)
		src := cut.liveSource(ctx)
		for _, id := range ids {
			_, flags, err := dirEntry(src, id)
			if err != nil {
				t.Fatal(err)
			}
			if flags&treeInUse == 0 {
				continue
			}
			_, pages, err := checkDirTree(src, cut.dirs.treeFor(id, Descriptor{Layout: LayoutSlotted, KeyFormat: KeyBytes}), cut.allocs[pagefile.FileKindIndex].Extent())
			if err == nil {
				err = checkAllocated(src, pagefile.FileKindIndex, pages, pagefile.SpaceAllocated)
			}
			if err != nil {
				t.Fatalf("cut at %d: tree %d: %v", lsn, id, err)
			}
		}
		if err := auditIndexPages(ctx, cut, ids); err != nil {
			t.Fatalf("cut at %d: %v", lsn, err)
		}
		cut.close()
	}
	t.Logf("%d cuts; an open found up to %d RETIRED pages", cuts, found)
	if cuts < 20 || found < 100 {
		t.Errorf("%d cuts, at most %d RETIRED pages: too few to show anything", cuts, found)
	}
}
