package btree

import (
	"bytes"
	"fmt"
	"testing"
	"time"
)

// latchedLeaf fills a user tree with entries and returns the X-latched edit of
// the leaf holding key "k000", its whole image loaded (rmp #3597 fixtures). The caller abandons it.
func latchedLeaf(t *testing.T) (*Tree, *pageEdit) {
	t.Helper()
	h := newHarness(t, harnessOpts{})
	ctx := testCtx(t, time.Minute)
	tr := h.userTree(ctx, 1)
	lg := h.leafLogger()
	for i := range 40 {
		e := Entry{Key: fmt.Appendf(nil, "k%03d", i), Value: bytes.Repeat([]byte{byte(i)}, 24)}
		if err := tr.Insert(ctx, e, lg); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	pe, err := tr.lockLeaf(ctx, []byte("k000"))
	if err != nil {
		t.Fatalf("lockLeaf: %v", err)
	}
	pe.load() // the edit of one entry has no image before
	return tr, pe
}

// TestEditImageEqualsAtomicCopy_3597 pins edit's plain frame copy to the image
// the per-word atomic loads produce (format §1.3 copy): the page an X-latch
// holder edits starts from exactly the bytes optimistic readers decode.
func TestEditImageEqualsAtomicCopy_3597(t *testing.T) {
	tr, pe := latchedLeaf(t)
	defer tr.abandon(pe)
	if hostLittleEndian && pe.frame == nil {
		t.Fatal("little-endian host: edit kept no plain frame view")
	}
	var want [PageSize]byte
	copyFrame(&pe.r, &want)
	if pe.img != want {
		t.Fatal("edit image differs from the atomic-load copy of the frame")
	}
	if pe.orig != want {
		t.Fatal("edit orig differs from the atomic-load copy of the frame")
	}
	if n := pe.node(); n.count == 0 {
		t.Fatal("fixture leaf is empty: the comparison proves nothing")
	}
}

// TestStoreFromLeavesFrameEqualToImage_3597 checks that publish and restore
// leave every word of the frame equal to the image they store, with and
// without the plain frame view: changes on block boundaries, in a final
// partial block, a dirty range much wider than the changes, and a second
// publish whose image reverts a word to its original value (a compare against
// orig instead of the frame would skip that word and leave the first
// publish's value behind).
func TestStoreFromLeavesFrameEqualToImage_3597(t *testing.T) {
	for _, view := range []bool{true, false} {
		t.Run(fmt.Sprintf("frameView=%v", view), func(t *testing.T) {
			tr, pe := latchedLeaf(t)
			defer tr.abandon(pe)
			if !view {
				pe.frame = nil
			}
			frame := func() [PageSize]byte {
				var img [PageSize]byte
				copyFrame(&pe.r, &img)
				return img
			}
			orig := pe.orig
			// Byte offsets: first byte of block 2, last byte of block 2, a
			// byte deep in the gap, and the last byte of a partial final block.
			offs := []int{8 * 16, 8*24 - 1, 8*200 + 3, 8*1001 + 7}
			for _, o := range offs {
				pe.img[o] ^= 0xA5
			}
			pe.dirty = span{lo: 8 * 16, hi: 8*1001 + 8} // 986 words, 4 changed
			pe.publish()
			if got := frame(); got != pe.img {
				t.Fatal("after publish: frame differs from the image")
			}
			pe.img[offs[2]] = orig[offs[2]] // revert one change, keep the rest
			pe.publish()
			if got := frame(); got != pe.img {
				t.Fatal("after the second publish: frame differs from the image (reverted word not stored)")
			}
			pe.restore()
			if got := frame(); got != orig {
				t.Fatal("after restore: frame differs from the original image")
			}
			pe.img = orig
		})
	}
}
