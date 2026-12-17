package btree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// fixedKey returns a key of shape d whose first word is w.
func fixedKey(d Descriptor, w uint64) []byte {
	k := make([]byte, d.KeyWidth)
	le.PutUint64(k, w)
	return k
}

// fillFixed inserts keys 0..n-1 into t (value: zeros).
func fillFixed(ctx context.Context, t testing.TB, h *harness, tr *Tree, n int) {
	t.Helper()
	lg := h.leafLogger()
	v := make([]byte, tr.desc.EntryWidth-tr.desc.KeyWidth)
	for i := range n {
		if err := tr.Insert(ctx, Entry{Key: fixedKey(tr.desc, uint64(i)), Value: v}, lg); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
}

// subtreePages returns the pages of nodeID's sub-tree after verifying the
// whole forest.
func subtreePages(ctx context.Context, t testing.TB, h *harness, nodeID uint64) []uint64 {
	t.Helper()
	_, shapes, err := checkForest(h.liveSource(ctx), h.forest, h.allocs[pagefile.FileKindDense].Extent())
	if err != nil {
		t.Fatalf("forest: %v", err)
	}
	return shapes[nodeID].pages
}

// TestForestLifecycle covers the multi-root forest's sub-tree creation,
// drop, empty drop and their error contracts, with the structure and the
// space map verified after each step.
func TestForestLifecycle(t *testing.T) {
	ctx := testCtx(t, 2*time.Minute)
	h := newHarness(t, harnessOpts{frames: 512, sub: deepFixed})
	f := h.forest
	dense := pagefile.FileKindDense
	verify := func() map[uint64][]kv {
		t.Helper()
		all, _, err := checkForest(h.liveSource(ctx), f, h.allocs[dense].Extent())
		if err != nil {
			t.Fatalf("forest: %v", err)
		}
		return all
	}

	if err := f.Create(ctx, RootLayerOwner); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("Create(RootLayerOwner): %v, want ErrInvalidKey", err)
	}
	absent := f.Subtree(99)
	if err := absent.Insert(ctx, Entry{Key: fixedKey(deepFixed, 1), Value: make([]byte, 8)}, h.leafLogger()); !errors.Is(err, ErrTreeNotFound) {
		t.Fatalf("insert into an absent sub-tree: %v", err)
	}
	if _, _, _, err := absent.Get(ctx, fixedKey(deepFixed, 1), nil); !errors.Is(err, ErrTreeNotFound) {
		t.Fatalf("get from an absent sub-tree: %v", err)
	}
	if _, err := scanAll(ctx, &absent, nil, nil); !errors.Is(err, ErrTreeNotFound) {
		t.Fatalf("scan of an absent sub-tree: %v", err)
	}
	if err := f.Drop(ctx, 99); !errors.Is(err, ErrTreeNotFound) {
		t.Fatalf("drop of an absent sub-tree: %v", err)
	}
	if ok, err := f.DropEmpty(ctx, 99); ok || err != nil {
		t.Fatalf("DropEmpty of an absent sub-tree: %v, %v", ok, err)
	}

	small := h.subtree(ctx, 1)
	if err := f.Create(ctx, 1); !errors.Is(err, ErrTreeExists) {
		t.Fatalf("second Create: %v, want ErrTreeExists", err)
	}
	fillFixed(ctx, t, h, small, 30) // several levels, under MaxDropPages pages
	big := h.subtree(ctx, 2)
	fillFixed(ctx, t, h, big, 200) // more than MaxDropPages pages
	empty := h.subtree(ctx, 3)
	verify()

	// DropEmpty leaves a non-empty sub-tree alone.
	if ok, err := f.DropEmpty(ctx, 1); ok || err != nil {
		t.Fatalf("DropEmpty of a non-empty sub-tree: %v, %v", ok, err)
	}

	// Drop refuses a sub-tree over MaxDropPages pages and changes nothing.
	bigPages := subtreePages(ctx, t, h, 2)
	if len(bigPages) <= MaxDropPages {
		t.Fatalf("sub-tree 2 has %d pages, want > %d", len(bigPages), MaxDropPages)
	}
	before := verify()
	if err := f.Drop(ctx, 2); !errors.Is(err, ErrDropTooLarge) {
		t.Fatalf("Drop of %d pages: %v, want ErrDropTooLarge", len(bigPages), err)
	}
	if after := verify(); sameEntries(after[2], before[2]) != nil || len(h.reclaim.list(dense)) != 0 {
		t.Fatal("a refused drop changed the forest or retired pages")
	}

	// Drop of a multi-level sub-tree retires every page in one record.
	smallPages := subtreePages(ctx, t, h, 1)
	if len(smallPages) < 3 {
		t.Fatalf("sub-tree 1 has %d pages, want a multi-level tree", len(smallPages))
	}
	if err := f.Drop(ctx, 1); err != nil {
		t.Fatalf("Drop: %v", err)
	}
	all := verify()
	if _, ok := all[1]; ok {
		t.Fatal("dropped sub-tree still in the root layer")
	}
	slices.Sort(smallPages)
	if got := h.reclaim.list(dense); !slices.Equal(got, smallPages) {
		t.Fatalf("retired %v, want %v", got, smallPages)
	}
	if err := checkAllocated(h.liveSource(ctx), dense, smallPages, pagefile.SpaceRetired); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := small.Get(ctx, fixedKey(deepFixed, 1), nil); !errors.Is(err, ErrTreeNotFound) {
		t.Fatalf("get from a dropped sub-tree: %v", err)
	}

	// DropEmpty drops an empty root leaf.
	emptyPages := subtreePages(ctx, t, h, 3)
	if ok, err := f.DropEmpty(ctx, 3); !ok || err != nil {
		t.Fatalf("DropEmpty of an empty sub-tree: %v, %v", ok, err)
	}
	if _, ok := verify()[3]; ok {
		t.Fatal("empty sub-tree still in the root layer")
	}
	if err := checkAllocated(h.liveSource(ctx), dense, emptyPages, pagefile.SpaceRetired); err != nil {
		t.Fatal(err)
	}
	if err := empty.Insert(ctx, Entry{Key: fixedKey(deepFixed, 1), Value: make([]byte, 8)}, h.leafLogger()); !errors.Is(err, ErrTreeNotFound) {
		t.Fatalf("insert into a dropped empty sub-tree: %v", err)
	}

	// A sub-tree emptied by deletes shrinks back to one leaf (merges, root
	// shrinks) and is then dropped by DropEmpty.
	lg := h.leafLogger()
	for i := range 200 {
		if found, err := big.Delete(ctx, fixedKey(deepFixed, uint64(i)), lg); !found || err != nil {
			t.Fatalf("delete %d: %v, %v", i, found, err)
		}
	}
	if p := subtreePages(ctx, t, h, 2); len(p) != 1 {
		t.Fatalf("emptied sub-tree has %d pages, want 1 (merges and root shrinks)", len(p))
	}
	if ok, err := f.DropEmpty(ctx, 2); !ok || err != nil {
		t.Fatalf("DropEmpty after deletes: %v, %v", ok, err)
	}
	verify()
	if d := h.reclaim.duplicates(); len(d) > 0 {
		t.Fatalf("pages retired twice: %v", d)
	}
}

// TestForestRootLayerSplitAndMerge creates enough sub-trees to split the
// root layer (1 020 entries per page), then drops them all: the layer merges
// back and stays a valid tree throughout.
func TestForestRootLayerSplitAndMerge(t *testing.T) {
	ctx := testCtx(t, 2*time.Minute)
	// The cache holds every page: this test is about the layer's SMOs, not
	// eviction (concurrency_test.go covers eviction pressure).
	h := newHarness(t, harnessOpts{frames: 4096})
	const n = 2500
	for i := range uint64(n) {
		if err := h.forest.Create(ctx, i+1); err != nil {
			t.Fatalf("create %d: %v", i+1, err)
		}
	}
	root, err := forestRoot(h.liveSource(ctx))
	if err != nil {
		t.Fatal(err)
	}
	layer, sh, err := checkTreeShape(h.liveSource(ctx), pagefile.FileKindDense, &h.forest.layer, root, h.allocs[pagefile.FileKindDense].Extent())
	if err != nil {
		t.Fatal(err)
	}
	if len(layer) != n || sh.height < 2 {
		t.Fatalf("root layer: %d entries, height %d; want %d, >= 2", len(layer), sh.height, n)
	}
	for i := range uint64(n) {
		if ok, err := h.forest.DropEmpty(ctx, i+1); !ok || err != nil {
			t.Fatalf("drop %d: %v, %v", i+1, ok, err)
		}
	}
	all, _, err := checkForest(h.liveSource(ctx), h.forest, h.allocs[pagefile.FileKindDense].Extent())
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 0 {
		t.Fatalf("%d sub-trees left", len(all))
	}
	if root, _ = forestRoot(h.liveSource(ctx)); root == 0 {
		t.Fatal("root layer lost its root")
	}
	if _, sh, err = checkTreeShape(h.liveSource(ctx), pagefile.FileKindDense, &h.forest.layer, root, h.allocs[pagefile.FileKindDense].Extent()); err != nil || sh.height != 1 {
		t.Fatalf("empty root layer: height %d, %v; want one leaf", sh.height, err)
	}
	if d := h.reclaim.duplicates(); len(d) > 0 {
		t.Fatalf("pages retired twice: %v", d)
	}
}

// TestDirectoryLifecycle covers tree-id validation, create, open, drop,
// release and id reuse.
func TestDirectoryLifecycle(t *testing.T) {
	ctx := testCtx(t, time.Minute)
	h := newHarness(t, harnessOpts{})
	d := h.dirs
	slotted := Descriptor{Layout: LayoutSlotted, KeyFormat: KeyBytes}
	for _, tc := range []struct {
		name string
		id   uint32
		desc Descriptor
		want error
	}{
		{"id-zero", 0, slotted, ErrTreeNotFound},
		{"id-gap", TreeFreeRelIDs + 1, slotted, ErrTreeNotFound},
		{"id-gap-end", FirstUserTree - 1, slotted, ErrTreeNotFound},
		{"id-too-large", MaxTrees, slotted, ErrTreeNotFound},
		{"system-wrong-shape", TreeCounts, slotted, ErrInvalidDescriptor},
		{"user-fixed", FirstUserTree, RootLayerDescriptor(), ErrInvalidDescriptor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := d.Create(ctx, tc.id, tc.desc); !errors.Is(err, tc.want) {
				t.Fatalf("Create: %v, want %v", err, tc.want)
			}
		})
	}
	if _, err := d.Open(ctx, FirstUserTree); !errors.Is(err, ErrTreeNotFound) {
		t.Fatalf("Open of an unused id: %v", err)
	}
	tr := h.userTree(ctx, FirstUserTree)
	if err := d.Create(ctx, FirstUserTree, slotted); !errors.Is(err, ErrTreeExists) {
		t.Fatalf("second Create: %v", err)
	}
	if err := d.Release(ctx, FirstUserTree); !errors.Is(err, ErrTreeExists) {
		t.Fatalf("Release of a live tree: %v, want ErrTreeExists", err)
	}
	lg := h.leafLogger()
	for i := range 300 {
		k := append([]byte{byte(i >> 8), byte(i)}, make([]byte, 900)...)
		if err := tr.Insert(ctx, Entry{Key: k, Value: make([]byte, 600)}, lg); err != nil {
			t.Fatal(err)
		}
	}
	_, pages, err := checkDirTree(h.liveSource(ctx), tr, h.allocs[pagefile.FileKindIndex].Extent())
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Drop(ctx, FirstUserTree); err != nil {
		t.Fatal(err)
	}
	if err := d.Drop(ctx, FirstUserTree); !errors.Is(err, ErrTreeDropped) {
		t.Fatalf("second Drop: %v", err)
	}
	if _, err := d.Open(ctx, FirstUserTree); !errors.Is(err, ErrTreeDropped) {
		t.Fatalf("Open of a dropped tree: %v", err)
	}
	if _, _, _, err := tr.Get(ctx, []byte{0, 1}, nil); !errors.Is(err, ErrTreeDropped) {
		t.Fatalf("Get through a handle of a dropped tree: %v", err)
	}
	if err := tr.Insert(ctx, Entry{Key: []byte("z")}, lg); !errors.Is(err, ErrTreeDropped) {
		t.Fatalf("Insert into a dropped tree: %v", err)
	}
	if err := d.Create(ctx, FirstUserTree, slotted); !errors.Is(err, ErrTreeExists) {
		t.Fatalf("Create over a dropped, unreleased id: %v", err)
	}
	if err := d.Release(ctx, FirstUserTree); err != nil {
		t.Fatal(err)
	}
	slices.Sort(pages)
	if got := h.reclaim.list(pagefile.FileKindIndex); !slices.Equal(got, pages) {
		t.Fatalf("released pages %v, want %v", got, pages)
	}
	if err := checkAllocated(h.liveSource(ctx), pagefile.FileKindIndex, pages, pagefile.SpaceRetired); err != nil {
		t.Fatal(err)
	}
	if err := d.Release(ctx, FirstUserTree); !errors.Is(err, ErrTreeNotFound) {
		t.Fatalf("second Release: %v, want ErrTreeNotFound", err)
	}
	reused := h.userTree(ctx, FirstUserTree)
	if got, err := scanAll(ctx, reused, nil, nil); err != nil || len(got) != 0 {
		t.Fatalf("reused id holds %d entries, %v", len(got), err)
	}
	// An empty dropped tree (no root page) releases without pages.
	empty := h.userTree(ctx, FirstUserTree+1)
	if err := d.Drop(ctx, empty.id); err != nil {
		t.Fatal(err)
	}
	if err := d.Release(ctx, empty.id); err != nil {
		t.Fatal(err)
	}
	if d := h.reclaim.duplicates(); len(d) > 0 {
		t.Fatalf("pages retired twice: %v", d)
	}
}

// TestResumeReleases interrupts a Release after each of its durable steps
// (entry RELEASING; part of the pages RETIRED; every page RETIRED) and
// checks that ResumeReleases completes it exactly once.
func TestResumeReleases(t *testing.T) {
	for _, tc := range []struct {
		name string
		mark func(pages []uint64) []uint64 // pages marked RETIRED before the crash
	}{
		{"after-releasing", func([]uint64) []uint64 { return nil }},
		{"after-some-retired", func(p []uint64) []uint64 { return p[:len(p)/2] }},
		{"after-all-retired", func(p []uint64) []uint64 { return p }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := testCtx(t, time.Minute)
			h := newHarness(t, harnessOpts{})
			tr := h.userTree(ctx, FirstUserTree)
			keep := h.userTree(ctx, FirstUserTree+1)
			lg := h.leafLogger()
			for i := range 200 {
				k := append([]byte{byte(i)}, make([]byte, 1200)...)
				if err := tr.Insert(ctx, Entry{Key: k, Value: []byte("v")}, lg); err != nil {
					t.Fatal(err)
				}
				if err := keep.Insert(ctx, Entry{Key: k, Value: []byte("w")}, lg); err != nil {
					t.Fatal(err)
				}
			}
			_, pages, err := checkDirTree(h.liveSource(ctx), tr, h.allocs[pagefile.FileKindIndex].Extent())
			if err != nil {
				t.Fatal(err)
			}
			if err := h.dirs.Drop(ctx, tr.id); err != nil {
				t.Fatal(err)
			}
			// The interrupted release: step 1, then part of step 2.
			if _, _, err := h.dirs.markReleasing(ctx, tr.id); err != nil {
				t.Fatal(err)
			}
			if m := tc.mark(slices.Clone(pages)); len(m) > 0 {
				if err := h.dirs.env.markRetired(ctx, m); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.dirs.ResumeReleases(ctx); err != nil {
				t.Fatalf("ResumeReleases: %v", err)
			}
			root, flags, err := dirEntry(h.liveSource(ctx), tr.id)
			if err != nil || root != 0 || flags != 0 {
				t.Fatalf("entry after resume: root %d flags %#x, %v", root, flags, err)
			}
			slices.Sort(pages)
			if got := h.reclaim.list(pagefile.FileKindIndex); !slices.Equal(got, pages) {
				t.Fatalf("retired %v, want %v", got, pages)
			}
			if err := checkAllocated(h.liveSource(ctx), pagefile.FileKindIndex, pages, pagefile.SpaceRetired); err != nil {
				t.Fatal(err)
			}
			if _, _, err := checkDirTree(h.liveSource(ctx), keep, h.allocs[pagefile.FileKindIndex].Extent()); err != nil {
				t.Fatalf("other tree after resume: %v", err)
			}
			// Nothing left to resume.
			if err := h.dirs.ResumeReleases(ctx); err != nil {
				t.Fatal(err)
			}
			if d := h.reclaim.duplicates(); len(d) > 0 {
				t.Fatalf("pages retired twice: %v", d)
			}
		})
	}
}

// emptiedMultiLevel builds nodeID's deep sub-tree from the keys of a seeded
// permutation and deletes them all in key order. With seeds 356 and 370
// (found by search) the shape left is several levels of empty leaves:
// merges join siblings of one parent only.
func emptiedMultiLevel(ctx context.Context, t *testing.T, h *harness, nodeID, seed uint64) *Tree {
	t.Helper()
	tr := h.subtree(ctx, nodeID)
	lg := h.leafLogger()
	rng := rand.New(rand.NewPCG(seed, 1)) //nolint:gosec // G404: a reproducible tree shape, not a secret
	n := 1 + rng.IntN(80)
	v := make([]byte, 8)
	for _, k := range rng.Perm(n) {
		if err := tr.Insert(ctx, Entry{Key: fixedKey(deepFixed, uint64(k)), Value: v}, lg); err != nil {
			t.Fatal(err)
		}
	}
	for i := range n {
		if found, err := tr.Delete(ctx, fixedKey(deepFixed, uint64(i)), lg); !found || err != nil {
			t.Fatalf("delete %d: %v, %v", i, found, err)
		}
	}
	return tr
}

// multiLevelSeeds are permutation seeds whose emptied tree keeps levels.
var multiLevelSeeds = []uint64{356, 370}

// TestDropEmptyMultiLevel is the regression of the coordinator decision on
// NOTE 5073 (option b): a sub-tree whose leaves are all empty but which kept
// several levels is dropped by DropEmpty, every page RETIRED in the drop
// record and handed to the Reclaimer once; a sub-tree holding one entry, or
// above MaxDropPages pages, is left alone.
func TestDropEmptyMultiLevel(t *testing.T) {
	ctx := testCtx(t, time.Minute)
	h := newHarness(t, harnessOpts{frames: 1024, sub: deepFixed})
	dense := pagefile.FileKindDense
	var tr *Tree
	var pages []uint64
	for i, seed := range multiLevelSeeds {
		if tr != nil {
			break
		}
		cand := emptiedMultiLevel(ctx, t, h, uint64(i+1), seed)
		_, height, err := h.checkSubtree(ctx, cand.node)
		if err != nil {
			t.Fatal(err)
		}
		if p := subtreePages(ctx, t, h, cand.node); height > 1 && len(p) <= MaxDropPages {
			tr, pages = cand, p
		}
	}
	if tr == nil {
		t.Fatal("no emptied sub-tree kept more than one level: the case is not exercised")
	}
	before := len(h.reclaim.list(dense))
	if ok, err := h.forest.DropEmpty(ctx, tr.node); !ok || err != nil {
		t.Fatalf("DropEmpty of an emptied %d-page multi-level sub-tree: %v, %v", len(pages), ok, err)
	}
	all, _, err := checkForest(h.liveSource(ctx), h.forest, h.allocs[dense].Extent())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := all[tr.node]; ok {
		t.Fatal("dropped sub-tree still in the root layer")
	}
	if err := checkAllocated(h.liveSource(ctx), dense, pages, pagefile.SpaceRetired); err != nil {
		t.Fatal(err)
	}
	if got := len(h.reclaim.list(dense)) - before; got != len(pages) {
		t.Fatalf("%d pages handed over, want %d", got, len(pages))
	}
	if d := h.reclaim.duplicates(); len(d) > 0 {
		t.Fatalf("pages retired twice: %v", d)
	}

	// One entry left: not dropped.
	kept := emptiedMultiLevel(ctx, t, h, 1000, multiLevelSeeds[1])
	if err := kept.Insert(ctx, Entry{Key: fixedKey(deepFixed, 7), Value: make([]byte, 8)}, h.leafLogger()); err != nil {
		t.Fatal(err)
	}
	if ok, err := h.forest.DropEmpty(ctx, kept.node); ok || err != nil {
		t.Fatalf("DropEmpty of a sub-tree holding an entry: %v, %v", ok, err)
	}
	// Above MaxDropPages pages, all empty: not dropped.
	big := h.subtree(ctx, 2000)
	fillFixed(ctx, t, h, big, 200)
	if p := subtreePages(ctx, t, h, big.node); len(p) <= MaxDropPages {
		t.Fatalf("sub-tree has %d pages, want > %d", len(p), MaxDropPages)
	}
	if ok, err := h.forest.DropEmpty(ctx, big.node); ok || err != nil {
		t.Fatalf("DropEmpty of a non-empty large sub-tree: %v, %v", ok, err)
	}
	if _, _, err := checkForest(h.liveSource(ctx), h.forest, h.allocs[dense].Extent()); err != nil {
		t.Fatal(err)
	}
}

// TestDropEmptyRefusesChangedPage forces a change between DropEmpty's
// unlatched walk and its latches. The WAL credit pool is held nearly full by
// the test, so DropEmpty, its walk done, waits for its SMO credits
// (observed in its goroutine's stack); the test then inserts an entry into
// the sub-tree (a logged change, new page LSN) and frees the credits.
// DropEmpty must leave the sub-tree, entry included, in place.
func TestDropEmptyRefusesChangedPage(t *testing.T) {
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{frames: 1024, sub: deepFixed, walBuffer: wal.MinBufferBytes})
	var tr *Tree
	for i, seed := range multiLevelSeeds {
		if tr != nil {
			break
		}
		cand := emptiedMultiLevel(ctx, t, h, uint64(i+1), seed)
		if _, height, _ := h.checkSubtree(ctx, cand.node); height > 1 && len(subtreePages(ctx, t, h, cand.node)) <= MaxDropPages {
			tr = cand
		}
	}
	if tr == nil {
		t.Fatal("no emptied multi-level sub-tree")
	}
	var block wal.Credits
	if err := h.wal.AcquireCredits(ctx, &block, wal.MinBufferBytes/2-smoCredits+1); err != nil {
		t.Fatal(err)
	}
	released := false
	defer func() {
		if !released {
			h.wal.ReleaseCredits(&block)
		}
	}()
	done := make(chan error, 1)
	var dropped bool
	go func() {
		var err error
		dropped, err = h.forest.DropEmpty(ctx, tr.node)
		done <- err
	}()
	if !waitFor(5*time.Second, func() bool { return stackHas("(*Forest).drop", "(*env).newSMO") }) {
		t.Fatal("DropEmpty never waited for its SMO credits after its walk")
	}
	key := fixedKey(deepFixed, 5)
	if err := tr.Insert(ctx, Entry{Key: key, Value: make([]byte, 8)}, h.leafLogger()); err != nil {
		t.Fatal(err)
	}
	h.wal.ReleaseCredits(&block)
	released = true
	if err := <-done; err != nil || dropped {
		t.Fatalf("DropEmpty over a changed page: %v, %v; want false, nil", dropped, err)
	}
	got, _, err := h.checkSubtree(ctx, tr.node)
	if err != nil {
		t.Fatalf("sub-tree after the refused drop: %v", err)
	}
	if len(got) != 1 || !bytes.Equal(got[0].k, key) {
		t.Fatalf("sub-tree holds %d entries, want the inserted one", len(got))
	}
}

// stackHas reports whether one goroutine's stack holds every one of frames.
func stackHas(frames ...string) bool {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	for _, g := range bytes.Split(buf, []byte("\n\n")) {
		all := true
		for _, f := range frames {
			if !bytes.Contains(g, []byte(f)) {
				all = false
				break
			}
		}
		if all {
			return true
		}
	}
	return false
}

// TestDropEmptyRacesInserters runs inserters into a sub-tree emptied to
// several levels while another goroutine calls DropEmpty in a loop. An
// inserter that finds the sub-tree gone re-creates it and retries. Each
// inserter then deletes its key: an insert that returned nil must still be
// there (Delete finds it), so a drop that swallowed a concurrent insert is
// caught; the tree keeps emptying, so the dropper keeps dropping.
//
// Whether a drop lands while inserters run is up to the scheduler, so the
// test runs in rounds. Each round starts on an empty sub-tree (or none) and
// releases the dropper together with the writers; the dropper calls
// DropEmpty until the round's writers are done, then waits for the next
// round. Rounds repeat until minRacing drops have succeeded while writers
// ran; maxRounds and the context deadline only bound a run that never gets
// there.
func TestDropEmptyRacesInserters(t *testing.T) {
	ctx := testCtx(t, time.Minute)
	h := newHarness(t, harnessOpts{frames: 2048, sub: deepFixed, latency: true})
	const node = 77
	emptiedMultiLevel(ctx, t, h, node, multiLevelSeeds[0])
	st := h.forest.Subtree(node)
	const writers, per = 8, 16
	const minRacing, maxRounds = 2, 64
	// active counts the round's writers still running; racing counts the
	// drops that succeeded with active non-zero when they started.
	var racing, active atomic.Int32
	start := make(chan struct{})
	dropDone := make(chan error, 1)
	go func() {
		for range start {
			for active.Load() > 0 {
				ok, err := h.forest.DropEmpty(ctx, node)
				if err != nil {
					dropDone <- err
					return
				}
				if ok {
					racing.Add(1)
				}
			}
			dropDone <- nil
		}
	}()
	writer := func(w int) error {
		lg := h.leafLogger()
		for i := range per {
			k := fixedKey(deepFixed, uint64(1000+w*per+i))
			for {
				err := st.Insert(ctx, Entry{Key: k, Value: make([]byte, 8)}, lg)
				if errors.Is(err, ErrTreeNotFound) {
					if cerr := h.forest.Create(ctx, node); cerr != nil && !errors.Is(cerr, ErrTreeExists) {
						return cerr
					}
					continue
				}
				if err != nil {
					return err
				}
				break
			}
			found, err := st.Delete(ctx, k, lg)
			if err != nil || !found {
				return fmt.Errorf("key %d inserted, then delete: found %v, %w (a drop lost the insert)", 1000+w*per+i, found, err)
			}
		}
		return nil
	}
	var failed error
	rounds := 0
	for ; rounds < maxRounds && racing.Load() < minRacing && failed == nil; rounds++ {
		errs := make(chan error, writers)
		active.Store(writers)
		start <- struct{}{}
		for w := range writers {
			go func() {
				err := writer(w)
				active.Add(-1)
				errs <- err
			}()
		}
		for range writers {
			if err := <-errs; err != nil && failed == nil {
				failed = err
			}
		}
		if err := <-dropDone; err != nil {
			close(start)
			t.Fatal(err)
		}
	}
	close(start)
	if failed != nil {
		t.Fatal(failed)
	}
	if n := racing.Load(); n < minRacing {
		t.Fatalf("%d drops ran beside inserters in %d rounds: the race is not exercised", n, rounds)
	}
	if _, _, err := checkForest(h.liveSource(ctx), h.forest, h.allocs[pagefile.FileKindDense].Extent()); err != nil {
		t.Fatal(err)
	}
	if d := h.reclaim.duplicates(); len(d) > 0 {
		t.Fatalf("pages retired twice: %v", d)
	}
}

// dropOnYield is a leaf logger whose HeldCredits runs drop once. Tree.Delete
// calls HeldCredits after its leaf change, holding no latch, right before the
// merge of an underfull leaf: drop runs exactly in that window.
type dropOnYield struct {
	*RecordLogger
	drop func()
}

// HeldCredits implements [CreditHolder]: it runs drop the first time and
// yields no credits.
func (l *dropOnYield) HeldCredits() *wal.Credits {
	if l.drop != nil {
		l.drop()
		l.drop = nil
	}
	return nil
}

// TestDeleteMergeAfterConcurrentDrop is the regression of task 3608: a
// Delete that empties a multi-level sub-tree, which a concurrent DropEmpty
// drops between the leaf change and the merge, reports the delete with no
// error — the merge finds nothing left to merge.
func TestDeleteMergeAfterConcurrentDrop(t *testing.T) {
	ctx := testCtx(t, time.Minute)
	h := newHarness(t, harnessOpts{frames: 1024, sub: deepFixed})
	const node = 5
	tr := h.subtree(ctx, node)
	lg := h.leafLogger()
	// The key set and insert order of emptiedMultiLevel's first seed, whose
	// emptied tree keeps levels: every leaf is a non-root leaf.
	rng := rand.New(rand.NewPCG(multiLevelSeeds[0], 1)) //nolint:gosec // G404: a reproducible tree shape, not a secret
	n := 1 + rng.IntN(80)
	v := make([]byte, 8)
	for _, k := range rng.Perm(n) {
		if err := tr.Insert(ctx, Entry{Key: fixedKey(deepFixed, uint64(k)), Value: v}, lg); err != nil {
			t.Fatal(err)
		}
	}
	for i := range n - 1 {
		if found, err := tr.Delete(ctx, fixedKey(deepFixed, uint64(i)), lg); !found || err != nil {
			t.Fatalf("delete %d: %v, %v", i, found, err)
		}
	}
	var dropped bool
	var derr error
	hook := &dropOnYield{RecordLogger: h.leafLogger(), drop: func() {
		dropped, derr = h.forest.DropEmpty(ctx, node)
	}}
	found, err := tr.Delete(ctx, fixedKey(deepFixed, uint64(n-1)), hook)
	if derr != nil {
		t.Fatal(derr)
	}
	if !dropped {
		t.Fatal("no drop between the leaf change and the merge: the scenario was not reached")
	}
	if !found || err != nil {
		t.Fatalf("Delete of the last key = %v, %v; want true, nil", found, err)
	}
	if _, _, err := checkForest(h.liveSource(ctx), h.forest, h.allocs[pagefile.FileKindDense].Extent()); err != nil {
		t.Fatal(err)
	}
	if d := h.reclaim.duplicates(); len(d) > 0 {
		t.Fatalf("pages retired twice: %v", d)
	}
}
