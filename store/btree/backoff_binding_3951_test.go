package btree

import (
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestBackoffEndsWhenFrameIsRebound is the regression test of rmp #3951. A
// unique insert holds the leaf where its prefix starts and reads the leaves to
// the right. It fails its optimistic attempts on the frame of the next leaf
// and waits for the frame's latch. Eviction then gives the frame to another
// page, and the goroutine that latched it for that page asks for the first
// leaf, as a split does. The insert must stop waiting: the frame no longer
// holds the leaf it reads. It waited on, and neither goroutine advanced.
func TestBackoffEndsWhenFrameIsRebound(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, 30*time.Second)
	h := newHarness(t, harnessOpts{})
	const k = pagefile.FileKindIndex
	tr := h.userTree(ctx, FirstUserTree)
	key := func(i uint32) []byte { return binary.BigEndian.AppendUint32([]byte("u"), i) }
	for i := range uint32(200) { // one prefix run over three leaves
		if err := tr.Insert(ctx, Entry{Key: key(2 * i), Value: make([]byte, 200)}, h.leafLogger()); err != nil {
			t.Fatal(err)
		}
	}
	first, next := firstLeaves(ctx, t, h, tr)

	f, err := h.pager.LatchExclusive(ctx, k, next)
	if err != nil {
		t.Fatal(err)
	}
	h.frames.ExclusiveRelease(f)
	// An evicted frame is clean: its page is read again from the file.
	if err := h.pager.WriteBack(ctx, f); err != nil {
		t.Fatal(err)
	}
	if f, err = h.pager.LatchExclusive(ctx, k, next); err != nil {
		t.Fatal(err)
	}
	inserted := make(chan error, 1)
	go func() {
		all := func(Entry) UniqueVerdict { return UniqueOK }
		inserted <- tr.InsertUnique(ctx, Entry{Key: key(1), Value: []byte("v")}, 1, all, h.leafLogger())
	}()
	if !waitFor(10*time.Second, func() bool { return h.frames.State(f).Waiters() }) {
		h.frames.ExclusiveRelease(f)
		t.Fatalf("the insert never waited for the leaf's frame: %v", <-inserted)
	}

	// The frame passes to a page no tree uses, still latched.
	const other = 900
	h.pages.Unbind(uint8(k), next, f)
	if _, ok, err := h.pages.Bind(uint8(k), other, f); err != nil || !ok {
		t.Fatalf("bind page %d: installed %v, %v", other, ok, err)
	}
	h.frames.Bind(f, pagecache.MakeBinding(uint8(k), other))

	lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	lf, err := h.pager.LatchExclusive(lctx, k, first)
	if err != nil {
		t.Errorf("latch of the first leaf by the frame's new holder: %v; the insert waits on that holder", err)
	} else {
		h.frames.ExclusiveRelease(lf)
	}
	h.frames.ExclusiveRelease(f)
	if err := <-inserted; err != nil {
		t.Errorf("unique insert: %v", err)
	}
	if _, _, found, err := tr.Get(ctx, key(1), nil); err != nil || !found {
		t.Errorf("the inserted entry is found = %v, error %v", found, err)
	}
}

// firstLeaves returns the pages of tr's first two leaves.
func firstLeaves(ctx context.Context, t *testing.T, h *harness, tr *Tree) (first, next uint64) {
	t.Helper()
	page := mustRoot(ctx, t, h, tr)
	for {
		img, err := h.readPage(ctx, pagefile.FileKindIndex, page)
		if err != nil {
			t.Fatal(err)
		}
		n := imgNode(img)
		if !n.isLeaf() {
			page = n.leftmost
			continue
		}
		if n.right == 0 {
			t.Fatal("the tree has one leaf")
		}
		return page, n.right
	}
}
