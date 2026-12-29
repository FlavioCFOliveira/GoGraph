package btree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Bulk-load anchor tests (rmp #3744): a bulk load cut at any record — a
// crash, or a fail-stop that refuses every later record — leaves no
// index.bin page ALLOCATED and named by nothing once ResumeReleases has run,
// and the anchor slots are free again.

// bigBulkEntries returns n SLOTTED entries of about 2 KB in ascending order:
// seven per leaf, so 120 entries make three levels.
func bigBulkEntries(n int) []kv {
	es := make([]kv, n)
	for i := range es {
		k := append([]byte{byte(i >> 8), byte(i)}, bytes.Repeat([]byte{'k'}, 1000)...)
		es[i] = kv{k: k, v: bytes.Repeat([]byte{'v'}, 1000)}
	}
	return es
}

// auditIndexPages verifies, on the page source of h, that every ALLOCATED
// page of index.bin is a page of one of the directory trees ids, and that
// every index.bin meta slot above the last slot v1 used (6) is zero.
func auditIndexPages(ctx context.Context, h *harness, ids []uint32) error {
	src := h.liveSource(ctx)
	k := pagefile.FileKindIndex
	extent := h.allocs[k].Extent()
	reachable := map[uint64]uint32{}
	for _, id := range ids {
		root, flags, err := dirEntry(src, id)
		if err != nil {
			return err
		}
		if flags&treeInUse == 0 {
			continue
		}
		d, system := SystemDescriptor(id)
		if !system {
			d = Descriptor{Layout: LayoutSlotted, KeyFormat: KeyBytes}
		}
		pages, err := checkTreeLoose(src, k, h.dirs.treeFor(id, d), root, extent)
		if err != nil {
			return fmt.Errorf("tree %d: %w", id, err)
		}
		for _, p := range pages {
			reachable[p] = id
		}
	}
	for p := uint64(1); p < extent; p++ {
		if pagefile.IsReservedPage(k, p) {
			continue
		}
		code, err := spaceCode(src, k, p)
		if err != nil {
			return err
		}
		if _, ok := reachable[p]; code == pagefile.SpaceAllocated && !ok {
			img, err := src(k, p)
			if err != nil {
				return err
			}
			return fmt.Errorf("index.bin page %d is ALLOCATED and reachable from no tree (page type %d, owner %d)",
				p, img[offType], le.Uint64(img[offOwner:]))
		}
	}
	meta, err := src(k, pagefile.MetaPageNo)
	if err != nil {
		return err
	}
	for slot := 7; slot < pagefile.MetaSlots; slot++ {
		if slot == pagefile.MetaSlotMapGroups {
			continue
		}
		w, _ := pagefile.MetaSlotWord(slot)
		if v := le.Uint64(meta[8*w:]); v != 0 {
			return fmt.Errorf("index.bin meta slot %d holds %d", slot, v)
		}
	}
	return nil
}

// TestBulkLoadCutLeavesNoAllocatedPage runs three bulk loads — a SLOTTED load
// its source aborts, a SLOTTED load and a FIXED system-tree load that
// complete — then replays their WAL record by record. At every cut the crash
// state is installed in a fresh cache and ResumeReleases runs: no index.bin
// page may stay ALLOCATED outside the trees, and the anchor slots must be
// free. Before rmp #3744 every cut between a load's first page and its
// publish (or its abort's retirement) leaked the pages built so far.
func TestBulkLoadCutLeavesNoAllocatedPage(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 5*time.Minute)
	h := newHarness(t, harnessOpts{frames: 512})
	es := bigBulkEntries(120)
	errSrc := errors.New("source failed")

	aborted := h.userTree(ctx, FirstUserTree)
	done := h.userTree(ctx, FirstUserTree+1)
	fixed := h.sysTree(ctx, TreeLabelIndex)
	if err := aborted.BulkLoad(ctx, entriesOf(es, 110, errSrc)); !errors.Is(err, errSrc) {
		t.Fatalf("aborted load: %v, want the source error", err)
	}
	if err := done.BulkLoad(ctx, entriesOf(es, -1, nil)); err != nil {
		t.Fatal(err)
	}
	fes := make([]kv, 1500) // three leaves and a root
	for i := range fes {
		fes[i] = kv{k: fixedKey(fixed.desc, uint64(i)), v: make([]byte, fixed.desc.EntryWidth-fixed.desc.KeyWidth)}
	}
	if err := fixed.BulkLoad(ctx, entriesOf(fes, -1, nil)); err != nil {
		t.Fatal(err)
	}
	ids := []uint32{aborted.id, done.id, fixed.id}
	if err := auditIndexPages(ctx, h, ids); err != nil {
		t.Fatalf("live store: %v", err)
	}
	if err := h.wal.Sync(); err != nil {
		t.Fatal(err)
	}

	log, err := wal.OpenLogWithOptions(h.walPath, wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	sh := &shadow{pages: map[shadowKey]*[PageSize]byte{}}
	records, bulkRecords := 0, 0
	for f := range log.Frames() {
		rv, err := wal.DecodeRecord(f.Payload)
		if err != nil {
			t.Fatalf("record at %d: %v", f.Pos, err)
		}
		lsn := f.Pos + wal.PagedHeaderSize + uint64(len(f.Payload))
		if err := sh.apply(rv, lsn); err != nil {
			t.Fatalf("redo of record %d (type %d): %v", records, rv.Type(), err)
		}
		records++
		if records <= len(ids) {
			continue // the three Directory.Create records
		}
		bulkRecords++
		cut := installShadow(ctx, t, sh.clone(), harnessOpts{frames: 256})
		if err := cut.dirs.ResumeReleases(ctx); err != nil {
			t.Fatalf("cut after record %d (type %d, LSN %d): ResumeReleases: %v", records, rv.Type(), lsn, err)
		}
		if err := auditIndexPages(ctx, cut, ids); err != nil {
			t.Fatalf("cut after record %d (type %d, LSN %d): %v", records, rv.Type(), lsn, err)
		}
		cut.close()
	}
	if err := log.TailError(); err != nil && !errors.Is(err, wal.ErrTornFrame) {
		t.Fatalf("WAL tail: %v", err)
	}
	if bulkRecords < 30 {
		t.Fatalf("workload too small: %d bulk-load records", bulkRecords)
	}
	t.Logf("%d records; every one of %d cuts inside the loads left no allocated page outside the trees", records, bulkRecords)
}

// TestBulkLoadAnchorSlotsBounded runs more concurrent bulk loads of
// index.bin trees than there are anchor slots, then a failed load and a load
// into a non-empty tree: every load ends with its documented result, every
// slot is free afterwards (a second round of concurrent loads completes), and
// no page leaks.
func TestBulkLoadAnchorSlotsBounded(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 2*time.Minute)
	h := newHarness(t, harnessOpts{frames: 1024})
	es := bigBulkEntries(30)
	var ids []uint32
	round := func(first uint32, n int) {
		t.Helper()
		trees := make([]*Tree, n)
		for i := range trees {
			trees[i] = h.userTree(ctx, first+uint32(i))
			ids = append(ids, trees[i].id)
		}
		var wg sync.WaitGroup
		errs := make([]error, n)
		for i, tr := range trees {
			wg.Go(func() { errs[i] = tr.BulkLoad(ctx, entriesOf(es, -1, nil)) })
		}
		wg.Wait()
		for i, tr := range trees {
			if errs[i] != nil {
				t.Fatalf("load of tree %d: %v", tr.id, errs[i])
			}
			got, _, err := checkDirTree(h.liveSource(ctx), tr, h.allocs[pagefile.FileKindIndex].Extent())
			if err != nil {
				t.Fatal(err)
			}
			if err := sameEntries(got, es); err != nil {
				t.Fatalf("tree %d: %v", tr.id, err)
			}
		}
	}
	round(FirstUserTree, 12)

	failed := h.userTree(ctx, FirstUserTree+12)
	ids = append(ids, failed.id)
	errSrc := errors.New("source failed")
	if err := failed.BulkLoad(ctx, entriesOf(es, 20, errSrc)); !errors.Is(err, errSrc) {
		t.Fatalf("failed load: %v, want the source error", err)
	}
	full, err := h.dirs.Open(ctx, FirstUserTree)
	if err != nil {
		t.Fatal(err)
	}
	if err := full.BulkLoad(ctx, entriesOf(es, -1, nil)); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("load into a non-empty tree: %v, want ErrNotEmpty", err)
	}
	round(FirstUserTree+13, 12)
	if err := auditIndexPages(ctx, h, ids); err != nil {
		t.Fatal(err)
	}
}
