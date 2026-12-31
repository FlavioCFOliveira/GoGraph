package btree

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// The change of one entry copies the ranges it changes and no others ([env.editLeaf]).

// partsTree returns a tree whose one leaf holds n entries with the keys k(0), k(2), ….
func partsTree(t *testing.T, h *harness, layout Layout, n int) (tr *Tree, k func(int) []byte, val func(b byte, size int) []byte) {
	t.Helper()
	ctx := testCtx(t, time.Minute)
	if layout == LayoutFixed {
		tr = h.subtree(ctx, 1)
		vw := int(tr.desc.EntryWidth - tr.desc.KeyWidth)
		k = func(i int) []byte { return fixedKey(tr.desc, uint64(i)+1) }
		val = func(b byte, _ int) []byte { return bytes.Repeat([]byte{b}, vw) }
	} else {
		tr = h.userTree(ctx, FirstUserTree)
		k = func(i int) []byte { return fmt.Appendf(nil, "k%05d", i) }
		val = func(b byte, size int) []byte { return bytes.Repeat([]byte{b}, size) }
	}
	for i := range n {
		if err := tr.Insert(ctx, Entry{Key: k(2 * i), Value: val(byte(i), 24)}, h.leafLogger()); err != nil {
			t.Fatal(err)
		}
	}
	return tr, k, val
}

func frameOf(pe *pageEdit) (img [PageSize]byte) {
	copyFrame(&pe.r, &img)
	return img
}

// TestEntryEditCopiesItsRanges runs each change of an entry on the edit that the write path
// takes. It counts the bytes copied, compares the published page with the one that redo makes
// of the same op, and restores the page. An edit that copies the page fails the bound.
func TestEntryEditCopiesItsRanges(t *testing.T) {
	const n = 40
	for _, layout := range []Layout{LayoutSlotted, LayoutFixed} {
		h := newHarness(t, harnessOpts{})
		tr, k, val := partsTree(t, h, layout, n)
		ent := func(i, size int) []byte { return tr.encodeLeaf(nil, Entry{Key: k(i), Value: val(0xEE, size)}) }
		width := len(ent(0, 24))
		// moved is what an op on entry i moves besides the entry: slots, or the entries behind.
		moved := func(i int) int {
			if layout == LayoutFixed {
				return (n + 1 - i) * width
			}
			return 2*(n+1-i) + 16
		}
		type step struct {
			name  string
			bound int
			op    func(pe *pageEdit) error
			redo  func(img *[PageSize]byte) error
		}
		var steps []step
		for _, i := range []int{0, n / 2, n - 1} {
			e := ent(2*i-1, 24)
			if i == 0 {
				e = ent(0, 24) // the tree is not asked: the op takes any entry
			}
			at := func(name string) string { return fmt.Sprintf("%s at %d", name, i) }
			if layout == LayoutFixed {
				v := e[tr.desc.KeyWidth:]
				steps = append(steps,
					step{at("insert"), moved(i), func(pe *pageEdit) error { return pe.fixedInsert(i, e) }, func(img *[PageSize]byte) error { _, err := applyFixedInsert(img, i, e); return err }},
					step{at("delete"), moved(i), func(pe *pageEdit) error { return pe.fixedDelete(i) }, func(img *[PageSize]byte) error { _, err := applyFixedDelete(img, i); return err }},
					step{at("value"), len(v) + 16, func(pe *pageEdit) error { return pe.fixedPut(i, int(tr.desc.KeyWidth), v) }, func(img *[PageSize]byte) error { _, err := applyFixedPut(img, i, int(tr.desc.KeyWidth), v); return err }},
				)
				continue
			}
			steps = append(steps,
				step{at("insert"), moved(i) + len(e), func(pe *pageEdit) error { return pe.slotInsert(i, e) }, func(img *[PageSize]byte) error { _, err := applySlotInsert(img, i, e); return err }},
				step{at("delete"), moved(i), func(pe *pageEdit) error { return pe.slotDelete(i) }, func(img *[PageSize]byte) error { _, err := applySlotDelete(img, i); return err }},
			)
			for _, size := range []int{24, 8, 100} { // as long, shorter, longer
				r := ent(2*i, size)
				steps = append(steps, step{at(fmt.Sprintf("value of %d bytes", size)), moved(i) + len(r), func(pe *pageEdit) error { return pe.slotReplace(i, r) }, func(img *[PageSize]byte) error { _, err := applySlotReplace(img, i, r); return err }})
			}
		}
		for _, s := range steps {
			t.Run(fmt.Sprintf("layout %d/%s", layout, s.name), func(t *testing.T) {
				pe, err := tr.lockLeaf(testCtx(t, time.Minute), k(0))
				if err != nil {
					t.Fatal(err)
				}
				defer tr.abandon(pe)
				if !hostLittleEndian {
					t.Skip("the edit of one entry is a whole one on this host")
				}
				before := frameOf(pe)
				if err := s.op(pe); err != nil {
					t.Fatal(err)
				}
				copied := HeaderBytes
				for _, p := range pe.parts[:pe.nparts] {
					copied += p.hi - p.lo
				}
				if !pe.partial || copied > HeaderBytes+8+s.bound {
					t.Errorf("whole page copied: %v; %d bytes copied, want at most %d", !pe.partial, copied, HeaderBytes+8+s.bound)
				}
				if frameOf(pe) != before {
					t.Fatal("the op changed the page before its publication")
				}
				want := before
				if err := s.redo(&want); err != nil {
					t.Fatal(err)
				}
				pe.publish()
				if frameOf(pe) != want {
					t.Error("the published page is not the one redo makes of the op")
				}
				pe.restore()
				if frameOf(pe) != before {
					t.Error("the restored page is not the one before the op")
				}
			})
		}
	}
}

// TestEntryEditThatCompacts: an insert and a longer value that need the page compacted give the
// page that redo makes, from the whole image.
func TestEntryEditThatCompacts(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	ctx := testCtx(t, time.Minute)
	tr, k, val := partsTree(t, h, LayoutSlotted, 8)
	lg := h.leafLogger()
	for i := range 8 { // 8 × 1,920 bytes: the hole that is left has room for none of the entries below
		if err := tr.Update(ctx, Entry{Key: k(2 * i), Value: val(1, 1900)}, lg); err != nil {
			t.Fatal(err)
		}
	}
	if found, err := tr.Delete(ctx, k(4), lg); err != nil || !found {
		t.Fatal(found, err)
	}
	for name, size := range map[string]int{"insert": 1900, "replace": 3600} {
		pe, err := tr.lockLeaf(ctx, k(0))
		if err != nil {
			t.Fatal(err)
		}
		before := frameOf(pe)
		want := before
		if name == "insert" {
			e := tr.encodeLeaf(nil, Entry{Key: k(1), Value: val(2, size)})
			err = errors.Join(pe.slotInsert(1, e), second(applySlotInsert(&want, 1, e)))
		} else {
			e := tr.encodeLeaf(nil, Entry{Key: k(0), Value: val(3, size)})
			err = errors.Join(pe.slotReplace(0, e), second(applySlotReplace(&want, 0, e)))
		}
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if pe.partial {
			t.Errorf("%s: the page had room, nothing was compacted", name)
		}
		pe.publish()
		if frameOf(pe) != want {
			t.Errorf("%s: the published page is not the one redo makes", name)
		}
		pe.restore()
		if frameOf(pe) != before {
			t.Errorf("%s: the restored page is not the one before", name)
		}
		tr.abandon(pe)
	}
}

func second(_ span, err error) error { return err }

// TestFailedLogLeavesLeaf: a write whose record is not logged leaves the leaf byte for byte.
func TestFailedLogLeavesLeaf(t *testing.T) {
	for _, layout := range []Layout{LayoutSlotted, LayoutFixed} {
		h := newHarness(t, harnessOpts{})
		tr, k, val := partsTree(t, h, layout, 40)
		ctx := testCtx(t, time.Minute)
		image := func() [PageSize]byte {
			pe, err := tr.lockLeaf(ctx, k(0))
			if err != nil {
				t.Fatal(err)
			}
			defer tr.abandon(pe)
			return frameOf(pe)
		}
		refused := errors.New("refused")
		changed := false
		before := image()
		lg := &fillLogger{inner: h.leafLogger(), marker: 'x', failLog: refused}
		for name, write := range map[string]func() error{
			"insert": func() error { return tr.Insert(ctx, Entry{Key: k(11), Value: val(9, 24)}, lg) },
			"unique insert": func() error {
				return tr.InsertUnique(ctx, Entry{Key: k(13), Value: val(9, 24)}, len(k(13)), func(Entry) UniqueVerdict { return UniqueOK }, lg)
			},
			"value":        func() error { return tr.Update(ctx, Entry{Key: k(10), Value: val(9, 24)}, lg) },
			"longer value": func() error { return tr.Update(ctx, Entry{Key: k(10), Value: val(9, 90)}, lg) },
			"delete":       func() error { _, err := tr.Delete(ctx, k(10), lg); return err },
		} {
			logs := lg.logs
			if err := write(); !errors.Is(err, refused) {
				t.Fatalf("%s: %v, want the error of the log", name, err)
			}
			changed = changed || lg.logs > logs
			if image() != before {
				t.Errorf("layout %d, %s: the leaf is not what it was before the write", layout, name)
			}
		}
		if !changed {
			t.Error("no write reached the log")
		}
	}
}

// TestFailedLogLeavesPagesOfSMO: the edits of a split (a new page, a truncated one) and of a
// merge (a page that takes the entries of another) go back when their one record is not logged.
func TestFailedLogLeavesPagesOfSMO(t *testing.T) {
	h := newHarness(t, harnessOpts{})
	ctx := testCtx(t, time.Minute)
	tr, k, _ := partsTree(t, h, LayoutSlotted, 400) // some leaves
	e := tr.env
	left, err := tr.lockLeaf(ctx, k(0))
	if err != nil {
		t.Fatal(err)
	}
	ln := left.node()
	leftPage := left.r.page
	tr.abandon(left)
	if ln.right == 0 {
		t.Fatal("the tree has one leaf")
	}
	s, err := e.newSMO(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer e.release(s)
	lpe, err := e.lockPage(ctx, s, leftPage)
	if err != nil {
		t.Fatal(err)
	}
	rpe, err := e.lockPage(ctx, s, ln.right)
	if err != nil {
		t.Fatal(err)
	}
	lb, rb := frameOf(lpe), frameOf(rpe)
	for i := range 3 { // as a merge moves entries, and a split cuts them off
		off, kl, vl, _, ok := imgSlotted(&lpe.img, &ln, i)
		if !ok {
			t.Fatal("entry of the left leaf")
		}
		entry := bytes.Clone(lpe.img[off : off+slottedEntrySize(kl, vl)])
		if err := rpe.slotInsert(i, entry); err != nil {
			t.Fatal(err)
		}
	}
	if err := lpe.slotTruncate(3); err != nil {
		t.Fatal(err)
	}
	if err := h.wal.Close(); err != nil {
		t.Fatal(err)
	}
	if err := e.commit(s, tr.id, wal.SMOSplit); err == nil {
		t.Fatal("a closed log took the record")
	}
	if frameOf(lpe) != lb || frameOf(rpe) != rb {
		t.Error("a page is not what it was before the modification")
	}
}
