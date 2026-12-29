//go:build gograph_testpoint

package btree

import (
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/tpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestSubtreeReadWhileMetaPageIsEvicted_4015 is TestSubtreeReadWhileMetaFrameChanges_4015
// with one real eviction, exactly between the opening of the meta page and the load
// of the root page number.
func TestSubtreeReadWhileMetaPageIsEvicted_4015(t *testing.T) {
	var key [24]byte
	le.PutUint64(key[8:], 9)
	const node = 7
	for _, c := range []struct {
		name string
		read func(h *harness, st *Tree) (bool, error)
	}{
		{"get", func(h *harness, st *Tree) (bool, error) {
			_, _, found, err := st.Get(testCtx(h.t, time.Minute), key[:], nil)
			return found, err
		}},
		{"seek", func(h *harness, st *Tree) (bool, error) {
			c := st.Seek(testCtx(h.t, time.Minute), nil, nil)
			defer c.Close()
			return c.Next(), c.Err()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := testfw.Begin(t)
			h := newHarness(t, harnessOpts{frames: 64})
			ctx := testCtx(t, time.Minute)
			st := h.subtree(ctx, node)
			if err := st.Insert(ctx, Entry{Key: key[:], Value: make([]byte, 24)}, h.leafLogger()); err != nil {
				t.Fatal(err)
			}
			evicted := false
			tpoint.Install(t, env, tpoint.FailAt(testPointMetaOpened, 1, func() { evicted = h.evictMeta(t) }))
			found, err := c.read(h, st)
			if !evicted {
				t.Fatal("the meta page was not evicted: the test proves nothing")
			}
			if err != nil || !found {
				t.Errorf("found %t, error %v; the entry is there", found, err)
			}
		})
	}
}

// evictMeta reads other pages until the frame of dense.bin's meta page holds one with
// a 0 in the place of the root page number, and reports whether it does. Pages past
// the end of a file read as zeros.
func (h *harness) evictMeta(t *testing.T) bool {
	ctx := testCtx(t, time.Minute)
	f, ok := h.pages.Lookup(uint8(pagefile.FileKindDense), pagefile.MetaPageNo)
	if !ok {
		t.Error("the meta page has no frame")
		return false
	}
	meta := pagecache.MakeBinding(uint8(pagefile.FileKindDense), pagefile.MetaPageNo)
	for page := uint64(1 << 20); page < 1<<20+10_000; page++ {
		if _, err := h.pager.Fault(ctx, pagefile.FileKindNodes, page); err != nil {
			t.Errorf("read page %d: %v", page, err)
			return false
		}
		b := h.frames.Binding(f)
		if b != meta && b != pagecache.Unbound && h.frames.Holds(f, b) && h.arena.Words(f)[metaRootWord()] == 0 {
			return true
		}
	}
	return false
}
