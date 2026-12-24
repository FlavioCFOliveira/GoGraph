package pagecache

import (
	"context"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestWriteBackOfZeroedPageForcesWAL writes back a page that cancelled
// allocations zeroed (rmp #3950): [Pager.NewPage] zeroes the resident dirty
// page and the caller releases it unlogged. The write destroys the page's
// earlier content, so the WAL must first be durable up to the last change of
// that content. The write-back forced it up to the LSN of the zeroed page,
// which is 0. The page must then read back as an empty page: written with a
// checksum it was not all zero, and the read stopped the store.
func TestWriteBackOfZeroedPageForcesWAL(t *testing.T) {
	r := testfw.Begin(t).Rand()
	const page = 5
	lsn := 2 + r.Uint64N(1<<20)
	c := newCache(t, cacheOpts{frames: 4})
	c.file.putPage(page, nodePage(page, 1, 7))
	ctx := ctxT(t)
	f, err := c.pager.Fault(ctx, kNodes, page)
	if err != nil {
		t.Fatal(err)
	}
	c.dirty(t, f, lsn-1, lsn)
	// The second allocation finds the page already zeroed.
	for range 2 {
		got, err := c.pager.NewPage(ctx, kNodes, page)
		if err != nil {
			t.Fatal(err)
		}
		if got != f {
			t.Fatalf("NewPage bound frame %d, want the resident frame %d", got, f)
		}
		c.frames.ExclusiveRelease(f)
	}
	if err := c.pager.WriteBack(ctx, f); err != nil {
		t.Fatal(err)
	}
	if got := c.wal.lsns(); !slices.Equal(got, []uint64{lsn}) {
		t.Errorf("the write-back forced the WAL up to %v, want [%d], the LSN of the discarded page", got, lsn)
	}

	if !c.ev.detach(f, Unbound, UsageMax) {
		t.Fatal("the written frame was not evicted")
	}
	c.frames.ExclusiveRelease(f)
	c.ev.ReleaseFree(f)
	f, err = c.pager.Fault(ctx, kNodes, page)
	if err != nil {
		t.Fatalf("read of the page of zeros: %v", err)
	}
	if w := c.word(f, tagWord); w != 0 {
		t.Errorf("the page reads back with tag %d, want an empty page", w)
	}

	// A later change of the page is forced up to its own LSN.
	c.dirty(t, f, lsn, lsn+1)
	if err := c.pager.WriteBack(ctx, f); err != nil {
		t.Fatal(err)
	}
	if got := c.wal.lsns(); got[len(got)-1] != lsn+1 {
		t.Errorf("the write-back of a page with LSN %d forced the WAL up to %d", lsn+1, got[len(got)-1])
	}
}

// BenchmarkNewPageResident measures [Pager.NewPage] on a resident dirty page,
// the case that keeps the discarded page LSN.
func BenchmarkNewPageResident(b *testing.B) {
	c := newCache(b, cacheOpts{frames: 4})
	ctx := context.Background()
	f, err := c.pager.NewPage(ctx, kNodes, 5)
	if err != nil {
		b.Fatal(err)
	}
	c.frames.MarkDirty(f, 1)
	c.frames.ExclusiveRelease(f)
	b.ReportAllocs()
	for b.Loop() {
		f, err := c.pager.NewPage(ctx, kNodes, 5)
		if err != nil {
			b.Fatal(err)
		}
		c.arena.StoreWords(f, 0, []uint64{7})
		c.frames.ExclusiveRelease(f)
	}
}

// BenchmarkNewPageWriteBack measures the allocation of a resident page, its
// change and its write-back.
func BenchmarkNewPageWriteBack(b *testing.B) {
	c := newCache(b, cacheOpts{frames: 4})
	ctx := context.Background()
	img := nodePage(5, 7, 1)
	var words [pagefile.PageSize / 8]uint64
	for i := range words {
		words[i] = binary.LittleEndian.Uint64(img[8*i:])
	}
	c.file.putPage(5, img)
	b.ReportAllocs()
	for b.Loop() {
		c.wal.calls = c.wal.calls[:0]
		f, err := c.pager.NewPage(ctx, kNodes, 5)
		if err != nil {
			b.Fatal(err)
		}
		c.frames.MarkDirty(f, 1)
		c.arena.StoreWords(f, 0, words[:])
		c.frames.ExclusiveRelease(f)
		if err := c.pager.WriteBack(ctx, f); err != nil {
			b.Fatal(err)
		}
	}
}
