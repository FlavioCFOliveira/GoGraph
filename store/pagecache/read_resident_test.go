package pagecache

import (
	"errors"
	"testing"
)

// TestReadResident pins the combined fault-and-read of task 3610: on a
// resident, bound, unlatched page it copies what Fault followed by an
// optimistic section copies, counts one hit and returns a version that
// validates; in every other case it returns false having read and counted
// nothing, so the caller's fault path decides.
func TestReadResident(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 32})
	for _, no := range []uint64{5, 6} {
		c.file.putPage(no, nodePage(no, 1, no))
	}
	f, err := c.pager.Fault(ctxT(t), kNodes, 5)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("resident page", func(t *testing.T) {
		before := c.pager.Stats()
		var head [2]uint64
		var dst [3]uint64
		got, v, ok := c.pager.ReadResident(kNodes, 5, head[:], tagWord-1, dst[:])
		if !ok || got != f {
			t.Fatalf("ReadResident = %d, %v; want %d, true", got, ok, f)
		}
		var want [3]uint64
		c.arena.CopyWords(f, tagWord-1, want[:])
		var wantHead [2]uint64
		c.arena.CopyWords(f, 0, wantHead[:])
		if dst != want || head != wantHead || dst[1] != 5 {
			t.Fatalf("copy %v %v, want %v %v (tag 5 at index 1)", head, dst, wantHead, want)
		}
		if !c.frames.Validate(f, v) {
			t.Fatal("returned version does not validate")
		}
		if after := c.pager.Stats(); after.Hits != before.Hits+1 || after.PagesRead != before.PagesRead {
			t.Fatalf("stats %+v -> %+v: want one hit and no read", before, after)
		}
	})

	noRead := func(t *testing.T, page uint64, what string) {
		t.Helper()
		before := c.pager.Stats()
		var dst [2]uint64
		if _, _, ok := c.pager.ReadResident(kNodes, page, nil, 0, dst[:]); ok {
			t.Fatalf("%s: ReadResident ok", what)
		}
		if after := c.pager.Stats(); after != before {
			t.Fatalf("%s: stats %+v -> %+v: want no access", what, before, after)
		}
	}
	t.Run("page not resident", func(t *testing.T) {
		noRead(t, 6, "miss")
		if _, ok := c.pages.Lookup(uint8(kNodes), 6); ok {
			t.Fatal("ReadResident mapped a page")
		}
	})
	t.Run("page above MaxPageNo", func(t *testing.T) { noRead(t, MaxPageNo+1, "above MaxPageNo") })
	t.Run("exclusive latch held", func(t *testing.T) {
		if err := c.frames.ExclusiveAcquire(ctxT(t), f); err != nil {
			t.Fatal(err)
		}
		noRead(t, 5, "exclusively latched")
		c.frames.ExclusiveRelease(f)
		var dst [1]uint64
		if _, _, ok := c.pager.ReadResident(kNodes, 5, nil, tagWord, dst[:]); !ok || dst[0] != 5 {
			t.Fatalf("after release: %v, %v", dst, ok)
		}
	})
	t.Run("stale page-table entry", func(t *testing.T) {
		// Page 7 maps to f, which holds page 5: the entry eviction leaves for
		// an instant while it rebinds a frame.
		if _, installed, err := c.pages.Bind(uint8(kNodes), 7, f); err != nil || !installed {
			t.Fatalf("Bind = %v, %v", installed, err)
		}
		noRead(t, 7, "frame bound to another page")
		if !c.pages.Unbind(uint8(kNodes), 7, f) {
			t.Fatal("Unbind failed")
		}
	})
	t.Run("failed pager", func(t *testing.T) {
		if err := c.pager.Fail(errors.New("test")); !errors.Is(err, ErrFailed) {
			t.Fatalf("Fail = %v", err)
		}
		noRead(t, 5, "failed pager")
	})
}
