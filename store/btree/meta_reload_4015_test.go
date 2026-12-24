package btree

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestSubtreeReadWhileMetaFrameChanges_4015: the root layer of dense.bin keeps its
// root page number in the meta page. A reader opens that page optimistically, so the
// frame may be evicted and filled with another page before it loads the number. A 0
// it finds there is no answer until the frame validates. Taken as one, it made a
// dense node look as if it had no relationships, without an error (rmp #4015).
//
// The writer does to the frame what eviction and a new page do: it changes the
// content under the exclusive latch, whose release advances the frame's version.
func TestSubtreeReadWhileMetaFrameChanges_4015(t *testing.T) {
	testfw.Begin(t)
	h := newHarness(t, harnessOpts{})
	ctx := testCtx(t, time.Minute)
	const node = 7
	st := h.subtree(ctx, node)
	var key [24]byte
	le.PutUint64(key[8:], 9)
	if err := st.Insert(ctx, Entry{Key: key[:], Value: make([]byte, 24)}, h.leafLogger()); err != nil {
		t.Fatal(err)
	}

	var stop atomic.Bool
	var wg sync.WaitGroup
	defer wg.Wait()
	defer stop.Store(true)
	wg.Go(func() {
		w := metaRootWord()
		for !stop.Load() {
			f, err := h.pager.LatchExclusive(ctx, pagefile.FileKindDense, pagefile.MetaPageNo)
			if err != nil {
				t.Errorf("latch the meta page: %v", err)
				return
			}
			p := &h.arena.Words(f)[w]
			root := atomic.LoadUint64(p)
			atomic.StoreUint64(p, 0)
			for range 50 {
				_ = atomic.LoadUint64(p) // leave the readers time to load the 0
			}
			atomic.StoreUint64(p, root)
			h.frames.ExclusiveRelease(f)
			runtime.Gosched()
		}
	})

	for i := range 20_000 {
		var vb [24]byte
		if _, _, found, err := st.Get(ctx, key[:], vb[:0]); err != nil || !found {
			t.Fatalf("read %d: Get gives found %t, error %v; the entry is there", i, found, err)
		}
		c := st.Seek(ctx, nil, nil)
		found, err := c.Next(), c.Err()
		c.Close()
		if err != nil || !found {
			t.Fatalf("read %d: Seek gives found %t, error %v; the entry is there", i, found, err)
		}
	}
}
