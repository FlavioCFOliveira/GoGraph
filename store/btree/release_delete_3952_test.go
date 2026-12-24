package btree

import (
	"context"
	"encoding/binary"
	"errors"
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

// Regression tests of rmp #3952. A rollback on the background pool deletes an
// index or dense entry; it holds no slot of the reader horizon, so purge may
// release or drop the same tree meanwhile and its pages be freed. The delete
// then took the freed pages for a corrupt tree, and the store stopped. The
// tests pause the delete's merge between its descent and its first latch, and
// let the release run there.

// freeRetired frees every retired page of file k in the space map, as the page
// reclaimer does when no reader is registered.
func (h *harness) freeRetired(ctx context.Context, t *testing.T, e *env, k pagefile.FileKind) {
	t.Helper()
	for _, p := range h.reclaim.list(k) {
		s, err := e.newSMO(ctx)
		if err != nil {
			t.Error(err)
			return
		}
		err = e.alloc.Free(p, func(al pagefile.Allocation) error {
			pe, err := e.lockPage(ctx, s, al.MapPage)
			if err != nil {
				return err
			}
			w, shift, _ := pagefile.SpaceMapField(al.PageInGroup)
			word := le.Uint64(pe.img[8*w:])
			if c := pagefile.SpaceCodeAt(word, shift); c != pagefile.SpaceRetired {
				t.Errorf("page %d handed to the reclaimer is in state %d, want RETIRED", p, c)
			}
			le.PutUint64(pe.img[8*w:], pagefile.WithSpaceCode(word, shift, pagefile.SpaceFree))
			pe.dirty.add(8*w, 8*w+8)
			pe.ops.MapSet(al.PageInGroup, uint8(pagefile.SpaceFree))
			return e.commitRecord(s, wal.RecSys, wal.AppendSysMain(s.main[:0], wal.SysPageFree, nil))
		})
		e.release(s)
		if err != nil {
			t.Error(err)
			return
		}
	}
}

// duringSMO arranges that release starts while the next merge or split of tr is
// paused after its descent. The modification resumes when release has returned
// or waits for it. The returned function reports, once the operation that made
// the modification has returned, release's error and whether the pause was
// reached.
func duringSMO(tr *Tree, release func() error) (result func() (err error, reached bool)) {
	done := make(chan error, 1)
	var reached atomic.Bool
	gate := tr.env.releaseGate(tr.owner)
	hook := func() {
		if !reached.CompareAndSwap(false, true) {
			return
		}
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			done <- release()
		}()
		for len(gate.turn) == 0 { // a release takes the turn, then waits
			select {
			case <-ended:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}
	tr.env.smoDescended.Store(&hook)
	return func() (error, bool) {
		tr.env.smoDescended.Store(nil)
		if !reached.Load() {
			return nil, false
		}
		return <-done, true
	}
}

// deleteUnmerged deletes keys from tr and leaves every merge undone, as purge
// does when it finds a latch busy: the deletes only try latches, and the test
// holds the space-map page a merge needs.
func (h *harness) deleteUnmerged(ctx context.Context, t *testing.T, k pagefile.FileKind, tr *Tree, keys [][]byte) {
	t.Helper()
	f, err := h.pager.LatchExclusive(ctx, k, pagefile.SpaceMapPageOf(0))
	if err != nil {
		t.Fatal(err)
	}
	defer h.frames.ExclusiveRelease(f)
	for _, key := range keys {
		if found, err := tr.Delete(pagecache.TryOnly(ctx), key, h.leafLogger()); err != nil || !found {
			t.Fatalf("delete: found %v, error %v", found, err)
		}
	}
}

// TestDeleteExcludesTreeRelease releases an index tree while a delete of one
// of its entries merges two leaves.
func TestDeleteExcludesTreeRelease(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{})
	const k = pagefile.FileKindIndex
	tr := h.userTree(ctx, FirstUserTree)
	const entries = 300
	keys := make([][]byte, 0, entries)
	for i := range uint32(entries) {
		keys = append(keys, binary.BigEndian.AppendUint32(nil, i))
		if err := tr.Insert(ctx, Entry{Key: keys[i], Value: make([]byte, 200)}, h.leafLogger()); err != nil {
			t.Fatal(err)
		}
	}
	h.deleteUnmerged(ctx, t, k, tr, keys[1:])
	_, pages, err := checkDirTree(h.liveSource(ctx), tr, h.allocs[k].Extent())
	if err != nil {
		t.Fatal(err)
	}
	result := duringSMO(tr, func() error {
		if err := h.dirs.Drop(ctx, tr.id); err != nil {
			return err
		}
		if err := h.dirs.Release(ctx, tr.id); err != nil {
			return err
		}
		h.freeRetired(ctx, t, tr.env, k)
		return nil
	})
	if found, err := tr.Delete(ctx, keys[0], h.leafLogger()); err != nil || !found {
		t.Errorf("delete during the release: found %v, error %v", found, err)
	}
	err, reached := result()
	if !reached {
		t.Fatal("the delete merged no leaf: the case is not exercised")
	}
	if err != nil {
		t.Errorf("drop and release: %v", err)
	}
	h.checkRetiredOnce(t, k, pages)
}

// TestDeleteExcludesDropEmpty drops a dense sub-tree of three levels while the
// delete of its last entry merges two leaves. The drop's record leaves the
// internal page under the root unchanged, so the merge's check of its parent
// passed after the pages were freed.
func TestDeleteExcludesDropEmpty(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{sub: deepFixed})
	const k = pagefile.FileKindDense
	tr := h.subtree(ctx, 1)
	const entries = 24
	fillFixed(ctx, t, h, tr, entries)
	keys := make([][]byte, 0, entries)
	for i := range uint64(entries) {
		keys = append(keys, fixedKey(deepFixed, i))
	}
	h.deleteUnmerged(ctx, t, k, tr, keys[1:])
	pages := subtreePages(ctx, t, h, tr.node)
	if _, height, err := h.checkSubtree(ctx, tr.node); err != nil || height < 3 || len(pages) > MaxDropPages {
		t.Fatalf("sub-tree of %d levels and %d pages (error %v), want at least 3 and at most %d", height, len(pages), err, MaxDropPages)
	}
	var dropped bool
	result := duringSMO(tr, func() (err error) {
		if dropped, err = h.forest.DropEmpty(ctx, tr.node); dropped {
			h.freeRetired(ctx, t, tr.env, k)
		}
		return err
	})
	if found, err := tr.Delete(ctx, keys[0], h.leafLogger()); err != nil || !found {
		t.Errorf("delete of the last entry during the drop: found %v, error %v", found, err)
	}
	err, reached := result()
	if !reached {
		t.Fatal("the delete merged no leaf: the case is not exercised")
	}
	if err != nil || !dropped {
		t.Errorf("DropEmpty of an empty sub-tree: dropped %v, error %v", dropped, err)
	}
	h.checkRetiredOnce(t, k, pages)
}

// TestDropEmptySeesRootShrink drops an empty sub-tree while the delete of its
// last entry merges its two leaves and then replaces its root. The drop must
// read the root after the delete: it found the old root, left the sub-tree in
// place, and nothing drops it later.
func TestDropEmptySeesRootShrink(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{sub: deepFixed})
	const k = pagefile.FileKindDense
	tr := h.subtree(ctx, 1)
	const entries = 5 // one more than a leaf holds
	fillFixed(ctx, t, h, tr, entries)
	keys := make([][]byte, 0, entries)
	for i := range uint64(entries) {
		keys = append(keys, fixedKey(deepFixed, i))
	}
	h.deleteUnmerged(ctx, t, k, tr, keys[1:])
	pages := subtreePages(ctx, t, h, tr.node)
	if len(pages) != 3 {
		t.Fatalf("sub-tree of %d pages, want a root and two leaves", len(pages))
	}
	var dropped bool
	result := duringSMO(tr, func() (err error) {
		dropped, err = h.forest.DropEmpty(ctx, tr.node)
		return err
	})
	if found, err := tr.Delete(ctx, keys[0], h.leafLogger()); err != nil || !found {
		t.Errorf("delete of the last entry: found %v, error %v", found, err)
	}
	if err, reached := result(); err != nil || !reached || !dropped {
		t.Errorf("DropEmpty during the merge: dropped %v, error %v, merge reached %v", dropped, err, reached)
	}
	h.checkRetiredOnce(t, k, pages)
}

// TestReleaseWaitIsCancellable cancels a release and a drop that wait for a
// change inside the tree: purge runs them, and a store that closes waits for
// purge. While they wait, no other change may enter, or a busy tree would keep
// them waiting; after the cancellation the tree is as it was.
func TestReleaseWaitIsCancellable(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{})
	user, sub := h.userTree(ctx, FirstUserTree), h.subtree(ctx, 1)
	if err := h.dirs.Drop(ctx, user.id); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		tr      *Tree
		release func(ctx context.Context) error
	}{
		{"release", user, func(ctx context.Context) error { return h.dirs.Release(ctx, user.id) }},
		{"drop", sub, func(ctx context.Context) error { _, err := h.forest.DropEmpty(ctx, sub.node); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			gate, err := tc.tr.excludeRelease(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			leave := sync.OnceFunc(gate.leave)
			defer leave()
			rctx, cancel := context.WithCancel(ctx)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- tc.release(rctx) }()
			if !waitFor(10*time.Second, func() bool { return len(gate.turn) == 1 }) {
				t.Error("the release does not wait for the change inside the tree")
			}
			if gate.tryEnter() {
				gate.leave()
				t.Error("another change entered the tree while a release waits")
			}
			cancel()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Errorf("cancelled wait: %v, want context.Canceled", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("the wait did not end with its context")
				leave()
				if err := <-done; err != nil {
					t.Logf("the wait ended with the change: %v", err)
				}
			}
			if g, err := tc.tr.excludeRelease(ctx, nil); err != nil {
				t.Errorf("a change after the cancelled release: %v", err)
			} else {
				g.leave()
			}
			leave()
			if err := tc.release(ctx); err != nil {
				t.Errorf("release after the cancelled one: %v", err)
			}
		})
	}
}

// checkRetiredOnce checks that exactly pages were handed to the reclaimer,
// each once.
func (h *harness) checkRetiredOnce(t *testing.T, k pagefile.FileKind, pages []uint64) {
	t.Helper()
	slices.Sort(pages)
	if got, dup := h.reclaim.list(k), h.reclaim.duplicates(); !slices.Equal(got, pages) || len(dup) != 0 {
		t.Errorf("pages handed to the reclaimer %v (twice: %v), want each page of the tree once: %v", got, dup, pages)
	}
}
