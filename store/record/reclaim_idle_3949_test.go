package record_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Regression tests of rmp #3949. A pass of the page reclaimer frees every
// queued page when no reader is registered. It sampled that condition before
// it locked the queue, so a page retired after the sample was freed although a
// reader had registered in between, before the page was unlinked, and could
// still hold its number. The tests place the reader and the retirement at that
// point through the scan hook, on the goroutine of the pass.

// env3949 is one page cache with one B+tree whose reclaimer has no worker, so
// that only the test runs passes.
type env3949 struct {
	cache   *paged.Cache
	horizon *mvcc.Horizon
	clock   *mvcc.Clock
	wal     *wal.Writer
	tree    *btree.Tree
	pad     []byte // value of every entry
}

// leaves3949 is the number of leaves the tree is built to exceed: the leaf the
// cursor copies, its right sibling and one more, so that the parent stays.
const (
	leaves3949    = 3
	valueLen3949  = 200
	entries3949   = leaves3949 * pagefile.PageSize / valueLen3949
	pageCache3949 = 4 << 20
)

// key3949 returns the key of entry i; half selects a key between i and i+1.
func key3949(i int, half bool) []byte {
	if half {
		return fmt.Appendf(nil, "k%06d5", i)
	}
	return fmt.Appendf(nil, "k%06d", i)
}

func newEnv3949(ctx context.Context, t *testing.T) *env3949 {
	t.Helper()
	te := testfw.Begin(t)
	dir := t.TempDir()
	e := &env3949{horizon: new(mvcc.Horizon), clock: new(mvcc.Clock), pad: make([]byte, valueLen3949)}
	for i := range e.pad {
		e.pad[i] = byte(te.Rand().Uint32())
	}
	var err error
	e.wal, err = wal.OpenWithOptions(filepath.Join(dir, "wal"), wal.Options{FrameVersion: wal.PagedVersion})
	must3940(t, err)
	t.Cleanup(func() { must3940(t, e.wal.Close()) })
	must3940(t, pagefile.Create(dir, pagefile.CreateOptions{StoreID: e.wal.StoreID()}))
	files, err := pagefile.OpenAll(dir, pagefile.OpenOptions{StoreID: e.wal.StoreID()})
	must3940(t, err)
	t.Cleanup(func() { must3940(t, files.Close()) })
	budget, err := memtrack.NewBudget(4*pageCache3949, pageCache3949)
	must3940(t, err)
	e.cache, err = paged.NewCache(&paged.CacheConfig{
		Files: files, WAL: e.wal, Budget: budget, Account: "cache",
		PageCacheBytes: pageCache3949, Horizon: e.horizon, Clock: e.clock,
	})
	must3940(t, err)
	t.Cleanup(func() { must3940(t, e.cache.Close(context.Background())) })
	d := btree.Descriptor{Layout: btree.LayoutSlotted, KeyFormat: btree.KeyBytes}
	must3940(t, e.cache.Directory.Create(ctx, btree.FirstUserTree, d))
	e.tree, err = e.cache.Directory.Open(ctx, btree.FirstUserTree)
	must3940(t, err)
	for i := range entries3949 {
		e.insert(ctx, t, key3949(i, false))
	}
	return e
}

// logger returns the logger of a redo-only record.
func (e *env3949) logger() *btree.RecordLogger {
	return &btree.RecordLogger{Logger: e.cache.Logger, Type: wal.RecSys, Main: wal.AppendSysMain(nil, wal.SysStatsPut, nil)}
}

func (e *env3949) insert(ctx context.Context, t *testing.T, key []byte) {
	t.Helper()
	must3940(t, e.tree.Insert(ctx, btree.Entry{Key: key, Value: e.pad}, e.logger()))
}

// mergeFirstLeaf deletes entries from the start of the tree until its first
// leaf merges with its right sibling, which is then retired.
func (e *env3949) mergeFirstLeaf(ctx context.Context, t *testing.T) {
	t.Helper()
	before := e.cache.Reclaimer.Stats().Retired
	for i := range entries3949 {
		found, err := e.tree.Delete(ctx, key3949(i, false), e.logger())
		must3940(t, err)
		if !found {
			t.Fatalf("entry %d is not in the tree", i)
		}
		if e.cache.Reclaimer.Stats().Retired == before+1 {
			return
		}
	}
	t.Fatal("no merge retired a page")
}

// TestReclaimPassKeepsPageRetiredAfterSample registers a reader and retires a
// page between the pass's horizon sample and its scan. The pass must leave the
// page queued; once the reader ended, the next pass frees it.
func TestReclaimPassKeepsPageRetiredAfterSample(t *testing.T) {
	ctx := t.Context()
	e := newEnv3949(ctx, t)
	r := e.cache.Reclaimer
	var slot int
	record.SetBeforeReclaimScan(r, func() {
		slot = e.horizon.Enter(e.clock.ReadTS())
		e.mergeFirstLeaf(ctx, t)
	})
	n, err := record.ReclaimPass(ctx, r)
	must3940(t, err)
	record.SetBeforeReclaimScan(r, nil)
	if q := r.Stats().Queued; n != 0 || q != 1 {
		t.Errorf("a pass with a registered reader freed %d pages and left %d queued, want 0 and 1", n, q)
	}
	e.horizon.Leave(slot)
	if n, err = record.ReclaimPass(ctx, r); err != nil || n != 1 {
		t.Errorf("the pass after the reader ended freed %d pages (error %v), want 1", n, err)
	}
}

// TestCursorKeepsEntriesAcrossReclaimPass is the effect of the defect on a
// reader. A cursor returned every entry of the first leaf L and next follows
// the link it copied to L's right sibling R. L and R merge, R is retired, and the pass in progress must not free it. Splitting L
// again took R as the new right sibling, whose left link names L: the cursor
// followed its old link to it and skipped, without an error, the entries of
// the old R that stayed in L.
func TestCursorKeepsEntriesAcrossReclaimPass(t *testing.T) {
	ctx := t.Context()
	e := newEnv3949(ctx, t)
	r := e.cache.Reclaimer
	var cur *btree.Cursor
	var slot, first int
	record.SetBeforeReclaimScan(r, func() {
		slot = e.horizon.Enter(e.clock.ReadTS())
		cur = e.tree.Seek(ctx, nil, nil)
		first = e.items(ctx, t, pagefile.PageTypeBTreeLeaf)
		for range first {
			if !cur.Next() {
				t.Fatalf("cursor on a full tree: %v", cur.Err())
			}
		}
		e.mergeFirstLeaf(ctx, t)
	})
	_, err := record.ReclaimPass(ctx, r)
	must3940(t, err)
	record.SetBeforeReclaimScan(r, nil)
	defer func() {
		cur.Close()
		e.horizon.Leave(slot)
	}()

	// Fill the merged leaf among the entries of the old R until it splits.
	before := e.items(ctx, t, pagefile.PageTypeBTreeInternal)
	for i := first; e.items(ctx, t, pagefile.PageTypeBTreeInternal) == before; i++ {
		if i == entries3949 {
			t.Fatal("the merged leaf did not split")
		}
		e.insert(ctx, t, key3949(i, true))
	}

	seen := map[string]bool{}
	for cur.Next() {
		seen[string(cur.Key())] = true
	}
	must3940(t, cur.Err())
	missing := 0
	for i := first; i < entries3949; i++ {
		if !seen[string(key3949(i, false))] {
			missing++
		}
	}
	if missing > 0 {
		t.Errorf("the cursor skipped %d of %d entries that were in the tree throughout, without an error", missing, entries3949-first)
	}
}

// items returns the number of entries of the tree's leftmost page of type typ:
// of its first leaf, or of its root, the only internal page, which holds one
// entry less than the tree has leaves.
func (e *env3949) items(ctx context.Context, t *testing.T, typ pagefile.PageType) int {
	t.Helper()
	// The header words, then the right and left sibling links (format §11.1).
	const right, left = 4, 5
	var img [pagefile.PageSize / 8]uint64
	for p := range e.cache.Allocs[pagefile.FileKindIndex].Extent() {
		if _, resident := e.cache.Pages.Lookup(uint8(pagefile.FileKindIndex), p); !resident {
			continue // the cache is large enough that no tree page was evicted
		}
		must3940(t, e.cache.Pager.ReadPage(ctx, pagefile.FileKindIndex, p, &img))
		h := pagefile.HeaderFromWords([4]uint64(img[:4]))
		if h.Type != typ || h.Owner != uint64(btree.FirstUserTree) || img[left] != 0 {
			continue
		}
		if typ == pagefile.PageTypeBTreeInternal || img[right] != 0 { // a retired leaf has no links
			return int(h.ItemCount)
		}
	}
	t.Fatalf("the tree has no leftmost page of type %d", typ)
	return 0
}
