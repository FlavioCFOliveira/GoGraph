package btree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Tests of the storage audit conditions of rmp #3744 (C3, F3, F7) and of the
// root-shrink latch order (rmp #3758).

// shrinkEntry returns entry (a, b) of the root-shrink tests: about 3 KB, so
// five fit a leaf.
func shrinkEntry(a, b int) Entry {
	k := append([]byte{byte(a), byte(b)}, bytes.Repeat([]byte{'k'}, 1000)...)
	return Entry{Key: k, Value: bytes.Repeat([]byte{'v'}, 2000)}
}

// latchPage takes the exclusive latch of index.bin page pg for the test,
// standing for another structure modification holding it.
func latchPage(ctx context.Context, t *testing.T, h *harness, pg uint64) uint32 {
	t.Helper()
	f, err := h.pager.LatchExclusive(ctx, pagefile.FileKindIndex, pg)
	if err != nil {
		t.Fatalf("latch index.bin page %d: %v", pg, err)
	}
	return f
}

// TestShrinkRootLatchOrder reproduces the latch-order inversion of rmp #3758
// deterministically. A root split or bulk-load publish of a directory tree
// latches the space-map page, then the root-directory page (ascending, §15.1).
// The test holds the space-map page, as such a modification does, while a
// root shrink of another directory tree runs, waits until the shrink is
// parked on that page, then requests the root-directory page with a deadline
// — the second half of the grow. Before the fix the shrink held the
// root-directory page while it waited for the space-map page, so the request
// timed out: with a real grow in place of the test, both wait for ever.
func TestShrinkRootLatchOrder(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 2*time.Minute)
	h := newHarness(t, harnessOpts{frames: 256})
	tr := h.userTree(ctx, FirstUserTree)
	h.userTree(ctx, FirstUserTree+1) // a second entry on root-directory page 3
	lg := h.leafLogger()
	src := h.liveSource(ctx)
	page := func(pg uint64) *[PageSize]byte {
		t.Helper()
		img, err := src(pagefile.FileKindIndex, pg)
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	count := func(pg uint64) int { return int(le.Uint16(page(pg)[offCount:])) }
	for i := range 6 {
		if err := tr.Insert(ctx, shrinkEntry(0, 10*(i+1)), lg); err != nil {
			t.Fatal(err)
		}
	}
	root, _, err := dirEntry(src, tr.id)
	if err != nil {
		t.Fatal(err)
	}
	rimg := page(root)
	n := imgNode(rimg)
	if n.level != 1 || n.count != 1 {
		t.Fatalf("root %d: level %d with %d separators, want 1 and 1", root, n.level, n.count)
	}
	leftLeaf := n.leftmost
	rightLeaf, ok := tr.childAt(rimg, &n, 0)
	if !ok {
		t.Fatal("root has no right child")
	}
	// Fill the left leaf to five entries and empty the right one down to
	// one, so the leaves no longer fit one page and no delete merges them.
	for b := 1; count(leftLeaf) < 5; b++ {
		if err := tr.Insert(ctx, shrinkEntry(0, b), lg); err != nil {
			t.Fatal(err)
		}
	}
	for b := 60; count(rightLeaf) > 1; b -= 10 {
		if _, err := tr.Delete(ctx, shrinkEntry(0, b).Key, lg); err != nil {
			t.Fatal(err)
		}
	}
	// A left leaf of four entries is not underfull: this delete merges
	// nothing, but the two leaves now fit one page.
	if found, err := tr.Delete(ctx, shrinkEntry(0, 1).Key, lg); err != nil || !found {
		t.Fatalf("delete from the left leaf: %v, %v", found, err)
	}
	if count(root) != 1 {
		t.Fatalf("a delete merged the leaves (root has %d separators)", count(root))
	}
	// One merge, without the root shrink the merge loop would run next.
	if _, err := tr.mergeOnce(ctx, shrinkEntry(0, 1).Key, 0); err != nil {
		t.Fatalf("merge of the leaves: %v", err)
	}
	if r2, _, _ := dirEntry(src, tr.id); r2 != root || count(root) != 0 {
		t.Fatalf("no root without separator to shrink: root %d (was %d), %d separators", r2, root, count(root))
	}
	dirPage, _ := dirLocation(tr.id)
	_, mapPage, _, _ := pagefile.SpaceMapLocate(pagefile.FileKindIndex, root)

	f2 := latchPage(ctx, t, h, mapPage)
	done := make(chan error, 1)
	go func() {
		_, err := tr.mergeOnce(ctx, shrinkEntry(0, 2).Key, 1)
		done <- err
	}()
	parked := false
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		if st := h.frames.State(f2); st.ExclusivePending() || st.Waiters() {
			parked = true
			break
		}
		time.Sleep(time.Millisecond)
	}
	if !parked {
		h.frames.ExclusiveRelease(f2)
		t.Fatal("the root shrink never waited for the space-map page")
	}
	pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	f3, err := h.pager.LatchExclusive(pctx, pagefile.FileKindIndex, dirPage)
	cancel()
	if err == nil {
		h.frames.ExclusiveRelease(f3)
	}
	h.frames.ExclusiveRelease(f2)
	if serr := <-done; serr != nil {
		t.Fatalf("root shrink: %v", serr)
	}
	if err != nil {
		t.Fatalf("deadlock: the root shrink holds root-directory page %d while it waits for space-map page %d: %v", dirPage, mapPage, err)
	}
	if r3, _, _ := dirEntry(src, tr.id); r3 == root {
		t.Fatalf("root %d was not shrunk", root)
	}
	if _, _, err := checkDirTree(src, tr, h.allocs[pagefile.FileKindIndex].Extent()); err != nil {
		t.Fatal(err)
	}
}

// TestRootShrinkGrowConcurrent drives two directory trees through repeated
// root grows (splits) and root shrinks (merges) at once, bounded by a
// context deadline: every operation completes and both trees stay valid.
func TestRootShrinkGrowConcurrent(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 2*time.Minute)
	h := newHarness(t, harnessOpts{frames: 512})
	trees := []*Tree{h.userTree(ctx, FirstUserTree), h.userTree(ctx, FirstUserTree+1)}
	const rounds = 25
	var wg sync.WaitGroup
	errs := make([]error, len(trees))
	for g, tr := range trees {
		wg.Go(func() {
			lg := h.leafLogger()
			for r := range rounds {
				for i := range 6 {
					if err := tr.Insert(ctx, shrinkEntry(r, i), lg); err != nil {
						errs[g] = fmt.Errorf("round %d insert %d: %w", r, i, err)
						return
					}
				}
				for i := range 6 {
					if _, err := tr.Delete(ctx, shrinkEntry(r, i).Key, lg); err != nil {
						errs[g] = fmt.Errorf("round %d delete %d: %w", r, i, err)
						return
					}
				}
			}
		})
	}
	wg.Wait()
	for g, err := range errs {
		if err != nil {
			t.Fatalf("tree %d: %v", trees[g].id, err)
		}
	}
	for _, tr := range trees {
		got, _, err := checkDirTree(h.liveSource(ctx), tr, h.allocs[pagefile.FileKindIndex].Extent())
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 0 {
			t.Fatalf("tree %d holds %d entries, want 0", tr.id, len(got))
		}
	}
}

// anchorSlots reads the index.bin bulk-load anchor slots.
func anchorSlots(ctx context.Context, t *testing.T, h *harness) [pagefile.MetaBulkAnchorSlots]uint64 {
	t.Helper()
	meta, err := h.readPage(ctx, pagefile.FileKindIndex, pagefile.MetaPageNo)
	if err != nil {
		t.Fatal(err)
	}
	var out [pagefile.MetaBulkAnchorSlots]uint64
	for i := range out {
		w, _ := pagefile.MetaSlotWord(pagefile.MetaSlotBulkAnchorFirst + i)
		out[i] = le.Uint64(meta[8*w:])
	}
	return out
}

// setOwner stores owner in the header of index.bin page pg under its
// exclusive latch and returns the previous owner.
func setOwner(ctx context.Context, t *testing.T, h *harness, pg, owner uint64) uint64 {
	t.Helper()
	f := latchPage(ctx, t, h, pg)
	w := h.arena.Words(f)
	prev := atomic.LoadUint64(&w[wOwner])
	atomic.StoreUint64(&w[wOwner], owner)
	h.frames.ExclusiveRelease(f)
	return prev
}

// failedAbortLoad runs a bulk load of es into tr whose source fails after
// two leaves and two levels are built, and whose abort cannot retire its
// pages: just before the source fails, the first leaf's owner is changed,
// so the abort's walk finds a page of another tree and stops (a corruption
// error, standing for any retirement failure that does not stop the store).
// It returns the first leaf and its real owner.
func failedAbortLoad(ctx context.Context, t *testing.T, h *harness, tr *Tree, es []kv) (leaf, owner uint64) {
	t.Helper()
	errSrc := errors.New("source failed")
	src := func(yield func(Entry, error) bool) {
		var before [pagefile.MetaBulkAnchorSlots]uint64
		for i, x := range es {
			switch i {
			case 0:
				before = anchorSlots(ctx, t, h)
			case 1:
				// The first page's record set a slot: it is the first leaf.
				for j, a := range anchorSlots(ctx, t, h) {
					if a != 0 && before[j] == 0 {
						leaf = a
					}
				}
			case 9:
				// The first leaf is complete and released; a second leaf
				// and an internal level exist.
				owner = setOwner(ctx, t, h, leaf, ^uint64(0)>>1)
				yield(Entry{}, errSrc)
				return
			}
			if !yield(Entry{Key: x.k, Value: x.v}, nil) {
				return
			}
		}
	}
	err := tr.BulkLoad(ctx, src)
	if !errors.Is(err, errSrc) || !errors.Is(err, pagefile.ErrCorrupt) {
		t.Fatalf("load with a failing abort: %v, want the source error and the abort's corruption", err)
	}
	if leaf == 0 {
		t.Fatal("no anchor slot was set by the load")
	}
	return leaf, owner
}

// TestLostAnchorSlotReclaimed loses every anchor slot to aborts whose
// retirement fails without stopping the store (audit F3). Once the cause is
// gone, the next bulk load retires the pages every lost slot names, frees
// the slots and takes one; before the fix it waited for ever for a slot. No
// page leaks and no slot stays set.
func TestLostAnchorSlotReclaimed(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 2*time.Minute)
	h := newHarness(t, harnessOpts{frames: 512})
	es := bigBulkEntries(20)
	ids := make([]uint32, 0, pagefile.MetaBulkAnchorSlots+1)
	type damaged struct{ leaf, owner uint64 }
	dmg := make([]damaged, 0, pagefile.MetaBulkAnchorSlots)
	for i := range pagefile.MetaBulkAnchorSlots {
		tr := h.userTree(ctx, FirstUserTree+uint32(i))
		ids = append(ids, tr.id)
		leaf, owner := failedAbortLoad(ctx, t, h, tr, es)
		dmg = append(dmg, damaged{leaf, owner})
	}
	for _, d := range dmg {
		setOwner(ctx, t, h, d.leaf, d.owner)
	}
	tr := h.userTree(ctx, FirstUserTree+pagefile.MetaBulkAnchorSlots)
	ids = append(ids, tr.id)
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := tr.BulkLoad(lctx, entriesOf(es, -1, nil)); err != nil {
		t.Fatalf("bulk load with every slot lost: %v", err)
	}
	got, _, err := checkDirTree(h.liveSource(ctx), tr, h.allocs[pagefile.FileKindIndex].Extent())
	if err != nil {
		t.Fatal(err)
	}
	if err := sameEntries(got, es); err != nil {
		t.Fatal(err)
	}
	if retired := h.reclaim.list(pagefile.FileKindIndex); len(retired) == 0 {
		t.Fatal("the lost slots' pages were not handed to the Reclaimer")
	}
	if err := auditIndexPages(ctx, h, ids); err != nil {
		t.Fatal(err)
	}
}

// TestNoAnchorSlotWhenAllLost loses every anchor slot to aborts whose pages
// stay unretirable: BulkLoad fails at once with ErrNoAnchorSlot, wrapping the
// retirement error, rather than waiting for a slot no load can free.
func TestNoAnchorSlotWhenAllLost(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 2*time.Minute)
	h := newHarness(t, harnessOpts{frames: 512})
	es := bigBulkEntries(20)
	for i := range pagefile.MetaBulkAnchorSlots {
		failedAbortLoad(ctx, t, h, h.userTree(ctx, FirstUserTree+uint32(i)), es)
	}
	tr := h.userTree(ctx, FirstUserTree+pagefile.MetaBulkAnchorSlots)
	lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	err := tr.BulkLoad(lctx, entriesOf(es, -1, nil))
	if !errors.Is(err, ErrNoAnchorSlot) || !errors.Is(err, pagefile.ErrCorrupt) {
		t.Fatalf("BulkLoad with every slot lost: %v, want ErrNoAnchorSlot wrapping the retirement error", err)
	}
}

// TestRetireAnchoredRefusesLiveRoot names a published tree's root in an
// anchor slot (audit F7): the retirement refuses it as corruption and the
// tree keeps every page.
func TestRetireAnchoredRefusesLiveRoot(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, time.Minute)
	h := newHarness(t, harnessOpts{})
	tr := h.userTree(ctx, FirstUserTree)
	es := bigBulkEntries(20)
	if err := tr.BulkLoad(ctx, entriesOf(es, -1, nil)); err != nil {
		t.Fatal(err)
	}
	src := h.liveSource(ctx)
	root, _, err := dirEntry(src, tr.id)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.dirs.env.retireAnchored(ctx, pagefile.MetaSlotBulkAnchorFirst, root); !errors.Is(err, pagefile.ErrCorrupt) {
		t.Fatalf("retire an anchor naming the live root: %v, want corruption", err)
	}
	got, pages, err := checkDirTree(src, tr, h.allocs[pagefile.FileKindIndex].Extent())
	if err != nil {
		t.Fatal(err)
	}
	if err := sameEntries(got, es); err != nil {
		t.Fatal(err)
	}
	if err := checkAllocated(src, pagefile.FileKindIndex, pages, pagefile.SpaceAllocated); err != nil {
		t.Fatal(err)
	}
}

// resumeState summarises a crash state for the cut selection of
// TestResumeReleasesCutIdempotent.
type resumeState struct {
	anchors   int  // set bulk-load anchor slots
	releasing bool // the released tree's entry is RELEASING
}

func stateOf(t *testing.T, sh *shadow, released uint32) resumeState {
	t.Helper()
	src := sh.source()
	meta, err := src(pagefile.FileKindIndex, pagefile.MetaPageNo)
	if err != nil {
		t.Fatal(err)
	}
	var st resumeState
	for i := range pagefile.MetaBulkAnchorSlots {
		w, _ := pagefile.MetaSlotWord(pagefile.MetaSlotBulkAnchorFirst + i)
		if le.Uint64(meta[8*w:]) != 0 {
			st.anchors++
		}
	}
	_, flags, err := dirEntry(src, released)
	if err != nil {
		t.Fatal(err)
	}
	st.releasing = flags&treeReleasing != 0
	return st
}

// replayWAL redoes the records of the WAL at path onto base, calling fn
// after each record with the shadow, the record's type and its number (from
// 1). fn may clone the shadow; it must not keep it.
func replayWAL(t *testing.T, path string, base *shadow, fn func(sh *shadow, typ wal.RecordType, n int)) {
	t.Helper()
	log, err := wal.OpenLogWithOptions(path, wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	n := 0
	for f := range log.Frames() {
		rv, err := wal.DecodeRecord(f.Payload)
		if err != nil {
			t.Fatalf("record at %d: %v", f.Pos, err)
		}
		if err := base.apply(rv, f.Pos+wal.PagedHeaderSize+uint64(len(f.Payload))); err != nil {
			t.Fatalf("redo of record %d (type %d): %v", n+1, rv.Type(), err)
		}
		n++
		fn(base, rv.Type(), n)
	}
	if err := log.TailError(); err != nil && !errors.Is(err, wal.ErrTornFrame) {
		t.Fatalf("WAL tail: %v", err)
	}
}

// TestResumeReleasesCutIdempotent proves ResumeReleases restartable after a
// crash inside itself (audit C3). Crash states of a workload hold
// unfinished work: the last cut of a completed load before its publish (an
// anchor naming a three-level chain), the last cut of an aborted load before
// its slot is cleared (an anchor naming RETIRED pages), and the first and
// last cuts of a tree release (RELEASING, before and after its pages are
// marked RETIRED). For each, the state
// is installed and ResumeReleases runs; then its own WAL is replayed onto the
// state record by record, and at every cut ResumeReleases runs again in a
// fresh cache: it must complete, leave no anchor set and no RELEASING entry,
// and leave no index.bin page ALLOCATED outside the trees.
func TestResumeReleasesCutIdempotent(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 5*time.Minute)
	h := newHarness(t, harnessOpts{frames: 512})
	es := bigBulkEntries(120)
	errSrc := errors.New("source failed")
	done := h.userTree(ctx, FirstUserTree)
	aborted := h.userTree(ctx, FirstUserTree+1)
	released := h.userTree(ctx, FirstUserTree+2)
	if err := done.BulkLoad(ctx, entriesOf(es, -1, nil)); err != nil {
		t.Fatal(err)
	}
	if err := aborted.BulkLoad(ctx, entriesOf(es, 110, errSrc)); !errors.Is(err, errSrc) {
		t.Fatalf("aborted load: %v", err)
	}
	if err := released.BulkLoad(ctx, entriesOf(es, -1, nil)); err != nil {
		t.Fatal(err)
	}
	if err := h.dirs.Drop(ctx, released.id); err != nil {
		t.Fatal(err)
	}
	if err := h.dirs.Release(ctx, released.id); err != nil {
		t.Fatal(err)
	}
	if err := h.wal.Sync(); err != nil {
		t.Fatal(err)
	}
	ids := []uint32{done.id, aborted.id, released.id}

	var states []resumeState
	var shadows []*shadow
	replayWAL(t, h.walPath, &shadow{pages: map[shadowKey]*[PageSize]byte{}}, func(sh *shadow, _ wal.RecordType, _ int) {
		states = append(states, stateOf(t, sh, released.id))
		shadows = append(shadows, sh.clone())
	})
	var bases []int
	firstReleasing, lastReleasing := -1, -1
	for i := range states {
		if i+1 < len(states) && states[i].anchors > states[i+1].anchors {
			bases = append(bases, i) // the next record clears a slot
		}
		if states[i].releasing {
			if firstReleasing < 0 {
				firstReleasing = i
			}
			lastReleasing = i
		}
	}
	if len(bases) < 2 || firstReleasing < 0 || firstReleasing == lastReleasing {
		t.Fatalf("crash states not found: anchor cuts %v, releasing cuts %d..%d", bases, firstReleasing, lastReleasing)
	}
	bases = append(bases, firstReleasing, lastReleasing)

	cuts := 0
	for _, bi := range bases {
		base := shadows[bi]
		first := installShadow(ctx, t, base.clone(), harnessOpts{frames: 256})
		if err := first.dirs.ResumeReleases(ctx); err != nil {
			t.Fatalf("state %d: ResumeReleases: %v", bi, err)
		}
		if err := checkResumed(ctx, first, ids, released.id); err != nil {
			t.Fatalf("state %d after ResumeReleases: %v", bi, err)
		}
		if err := first.wal.Sync(); err != nil {
			t.Fatal(err)
		}
		records := 0
		replayWAL(t, first.walPath, base.clone(), func(sh *shadow, typ wal.RecordType, n int) {
			records++
			cuts++
			again := installShadow(ctx, t, sh.clone(), harnessOpts{frames: 256})
			defer again.close()
			if err := again.dirs.ResumeReleases(ctx); err != nil {
				t.Fatalf("state %d, crash after resume record %d (type %d): ResumeReleases again: %v", bi, n, typ, err)
			}
			if err := checkResumed(ctx, again, ids, released.id); err != nil {
				t.Fatalf("state %d, crash after resume record %d (type %d): %v", bi, n, typ, err)
			}
		})
		first.close()
		if records < 1 {
			t.Fatalf("state %d: resume wrote no record", bi)
		}
	}
	t.Logf("%d crash states, %d cuts inside ResumeReleases, every resume completed", len(bases), cuts)
}

// checkResumed verifies a store after ResumeReleases: no anchor set, the
// released tree's entry not RELEASING, no page ALLOCATED outside the trees
// ids.
func checkResumed(ctx context.Context, h *harness, ids []uint32, released uint32) error {
	_, flags, err := dirEntry(h.liveSource(ctx), released)
	if err != nil {
		return err
	}
	if flags&treeReleasing != 0 {
		return fmt.Errorf("tree %d still RELEASING (flags %#x)", released, flags)
	}
	return auditIndexPages(ctx, h, ids)
}
