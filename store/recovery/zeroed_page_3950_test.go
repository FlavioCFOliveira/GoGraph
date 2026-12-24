package recovery_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Crash tests of rmp #3950. A record unlinks a page of a B+tree, the page is
// freed, a split of another tree allocates it and is cancelled, which leaves
// the frame zeroed and dirty, and the evictor writes it. The write destroys
// the page's earlier content, so it must wait until the page's last change is
// durable: the WAL then holds an image of the page and every change after it,
// or the record that unlinked it. It did not wait: a crash before the WAL was
// forced recovered the tree from before the page was unlinked, naming a page
// of zeros.
//
// The schedule is fixed: the split is stopped on the latch of its right
// sibling, which the test holds, and cancelled there.

const (
	victim3950   = btree.FirstUserTree     // the tree that loses a page
	splitter3950 = btree.FirstUserTree + 1 // the tree whose split takes it

	entries3950  = 300 // about four leaves
	valueLen3950 = 200
)

func key3950(i int) []byte { return fmt.Appendf(nil, "k%06d", i) }

func TestZeroedPageWriteWaitsForItsLastChange(t *testing.T) {
	for _, tc := range []struct {
		name    string
		release bool
	}{
		// The merge is the last change of the page it unlinks.
		{name: "merge"},
		// A release leaves the tree's pages as they are: the last change of
		// each is older than the records that unlink it.
		{name: "release", release: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			root := t.TempDir()
			src, img := filepath.Join(root, "src"), filepath.Join(root, "crash")
			o := mustOpenPaged(t, src, pagedOpts(0))
			e := &env3950{c: o.Paged().Components()}
			e.build(ctx, t, victim3950)
			e.build(ctx, t, splitter3950)
			pages := e.pagesOf(ctx, t, victim3950)
			// Redo starts here, after the records that built the trees.
			if err := e.c.Checkpoint.RunOnce(ctx); err != nil {
				t.Fatal(err)
			}

			deleted := 0
			if tc.release {
				e.releaseVictim(ctx, t)
			} else {
				deleted = e.mergeFirstLeaf(ctx, t)
			}
			lsns := map[uint64]int64{}
			for _, p := range pages {
				h, _ := e.page(ctx, t, p)
				lsns[p] = int64(h.LSN)
			}
			waitFor3950(t, "the retired pages to be freed", func() bool {
				s := e.c.Reclaimer.Stats()
				return s.Retired > 0 && s.Freed == s.Retired
			})
			e.cancelSplit(ctx, t)
			p, f := e.zeroedPage(ctx, t, pages)
			if d := e.c.WAL.DurablePos(); d >= lsns[p] {
				t.Fatalf("the WAL is durable up to %d before the write-back; the schedule needs less than %d", d, lsns[p])
			}
			if err := e.c.Pager.WriteBack(ctx, f); err != nil {
				t.Fatal(err)
			}
			if d := e.c.WAL.DurablePos(); d < lsns[p] {
				t.Errorf("page %d was written over with the WAL durable up to %d; its last change ends at %d", p, d, lsns[p])
			}

			crashCopy(t, src, img)
			r := &env3950{c: mustOpenPaged(t, img, pagedOpts(0)).Paged().Components()}
			r.checkVictim(ctx, t, deleted, tc.release)
		})
	}
}

// env3950 works on the B+trees of one open store.
type env3950 struct{ c *paged.Components }

func (e *env3950) logger() *btree.RecordLogger {
	return &btree.RecordLogger{Logger: e.c.Logger, Type: wal.RecSys, Main: wal.AppendSysMain(nil, wal.SysStatsPut, nil)}
}

func (e *env3950) open(ctx context.Context, t *testing.T, id uint32) *btree.Tree {
	t.Helper()
	tr, err := e.c.Directory.Open(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

// build creates tree id with entries3950 entries.
func (e *env3950) build(ctx context.Context, t *testing.T, id uint32) {
	t.Helper()
	d := btree.Descriptor{Layout: btree.LayoutSlotted, KeyFormat: btree.KeyBytes}
	if err := e.c.Directory.Create(ctx, id, d); err != nil {
		t.Fatal(err)
	}
	tr := e.open(ctx, t, id)
	for i := range entries3950 {
		if err := tr.Insert(ctx, btree.Entry{Key: key3950(i), Value: make([]byte, valueLen3950)}, e.logger()); err != nil {
			t.Fatal(err)
		}
	}
}

// mergeFirstLeaf deletes entries of the victim from the first until its first
// leaf merges with its right sibling, and returns how many it deleted.
func (e *env3950) mergeFirstLeaf(ctx context.Context, t *testing.T) int {
	t.Helper()
	tr := e.open(ctx, t, victim3950)
	for i := range entries3950 {
		if _, err := tr.Delete(ctx, key3950(i), e.logger()); err != nil {
			t.Fatal(err)
		}
		if e.c.Reclaimer.Stats().Retired > 0 {
			return i + 1
		}
	}
	t.Fatal("no merge retired a page")
	return 0
}

// releaseVictim changes every leaf of the victim, then drops and releases it.
func (e *env3950) releaseVictim(ctx context.Context, t *testing.T) {
	t.Helper()
	tr := e.open(ctx, t, victim3950)
	for i := range entries3950 {
		if err := tr.Update(ctx, btree.Entry{Key: key3950(i), Value: make([]byte, valueLen3950)}, e.logger()); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(e.c.Directory.Drop(ctx, victim3950), e.c.Directory.Release(ctx, victim3950)); err != nil {
		t.Fatal(err)
	}
}

// page reads page p of index.bin.
func (e *env3950) page(ctx context.Context, t *testing.T, p uint64) (pagefile.PageHeader, *[pagefile.PageSize / 8]uint64) {
	t.Helper()
	img := new([pagefile.PageSize / 8]uint64)
	if err := e.c.Pager.ReadPage(ctx, pagefile.FileKindIndex, p, img); err != nil {
		t.Fatal(err)
	}
	return pagefile.HeaderFromWords([4]uint64(img[:4])), img
}

// pagesOf returns the resident pages of tree id: all of them, since the cache
// is large enough that no page was evicted.
func (e *env3950) pagesOf(ctx context.Context, t *testing.T, id uint32) []uint64 {
	t.Helper()
	var out []uint64
	for p := range e.c.Allocs[pagefile.FileKindIndex].Extent() {
		if _, resident := e.c.Pages.Lookup(uint8(pagefile.FileKindIndex), p); !resident {
			continue
		}
		h, _ := e.page(ctx, t, p)
		if (h.Type == pagefile.PageTypeBTreeLeaf || h.Type == pagefile.PageTypeBTreeInternal) && h.Owner == uint64(id) {
			out = append(out, p)
		}
	}
	return out
}

// cancelSplit inserts into the first leaf of the splitter until it splits, and
// cancels the split once it has allocated its page and waits for the latch of
// the leaf's right sibling, which cancelSplit holds.
func (e *env3950) cancelSplit(ctx context.Context, t *testing.T) {
	t.Helper()
	const rightWord, leftWord = 4, 5 // sibling links (format §11.1)
	var sibling uint64
	for _, p := range e.pagesOf(ctx, t, splitter3950) {
		if h, img := e.page(ctx, t, p); h.Type == pagefile.PageTypeBTreeLeaf && img[leftWord] == 0 {
			sibling = img[rightWord]
		}
	}
	if sibling == 0 {
		t.Fatal("the splitter's first leaf has no right sibling")
	}
	f, err := e.c.Pager.LatchExclusive(ctx, pagefile.FileKindIndex, sibling)
	if err != nil {
		t.Fatal(err)
	}
	defer e.c.Frames.ExclusiveRelease(f)
	tr := e.open(ctx, t, splitter3950)
	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		for i := 0; ; i++ {
			key := fmt.Appendf(nil, "k%06d-%04d", 0, i) // sorts into the first leaf
			if err := tr.Insert(sctx, btree.Entry{Key: key, Value: make([]byte, valueLen3950)}, e.logger()); err != nil {
				done <- err
				return
			}
		}
	}()
	waitFor3950(t, "the split to wait for the sibling's latch", func() bool { return e.c.Frames.State(f).Waiters() })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("the cancelled split returned %v", err)
	}
}

// zeroedPage returns the one page of pages that the cancelled split zeroed, and
// its dirty frame.
func (e *env3950) zeroedPage(ctx context.Context, t *testing.T, pages []uint64) (page uint64, frame uint32) {
	t.Helper()
	for _, p := range pages {
		if h, _ := e.page(ctx, t, p); h != (pagefile.PageHeader{}) {
			continue
		}
		f, err := e.c.Pager.Fault(ctx, pagefile.FileKindIndex, p)
		if err != nil {
			t.Fatal(err)
		}
		if !e.c.Frames.State(f).Dirty() {
			t.Fatalf("the zeroed page %d is clean: nothing writes it", p)
		}
		return p, f
	}
	t.Fatalf("the cancelled split zeroed none of the victim's pages %v", pages)
	return 0, 0
}

// checkVictim checks the recovered victim: every entry from the first not
// deleted is there. With released the tree may instead be dropped or gone.
func (e *env3950) checkVictim(ctx context.Context, t *testing.T, deleted int, released bool) {
	t.Helper()
	tr, err := e.c.Directory.Open(ctx, victim3950)
	if released && (errors.Is(err, btree.ErrTreeNotFound) || errors.Is(err, btree.ErrTreeDropped)) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	cur := tr.Seek(ctx, nil, nil)
	defer cur.Close()
	for cur.Next() {
		found[string(cur.Key())] = true
	}
	if err := cur.Err(); err != nil {
		t.Errorf("scan of the recovered tree: %v", err)
	}
	missing := 0
	for i := deleted; i < entries3950; i++ {
		if !found[string(key3950(i))] {
			missing++
		}
	}
	if missing > 0 {
		t.Errorf("the recovered tree lost %d of %d entries", missing, entries3950-deleted)
	}
}

// waitFor3950 polls cond for at most ten seconds.
func waitFor3950(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}
