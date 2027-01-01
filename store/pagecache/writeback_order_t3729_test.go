package pagecache

import (
	"encoding/binary"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// stallFirstGate parks the first EnsureDurable call of c's WAL gate until the
// returned release channel is closed; later calls pass. entered is closed when
// the first call has parked (the write-back holds its copy and no latch).
func stallFirstGate(c *cache) (entered, release chan struct{}) {
	entered, release = make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	c.wal.hook = func(uint64) {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
	}
	return entered, release
}

// writtenLSN returns the page LSN (bytes 0-7, storage format §4.1) of page no
// of c's nodes file.
func writtenLSN(t *testing.T, c *cache, no uint64) uint64 {
	t.Helper()
	return binary.LittleEndian.Uint64(c.file.page(no)[0:8])
}

// TestWriteBackStaleCopyNeverOverwritesNewer is the regression test of rmp
// #3729: write-back W1 copies version 1 and parks in the WAL force; the page
// becomes version 2; write-back W2 writes version 2 and cleans the frame; W1
// then resumes. W1 must not write its older copy: the frame is clean, so the
// file must hold version 2 (§15.1). At the parent commit W1 wrote version 1
// over version 2 and the frame stayed clean (a lost write).
func TestWriteBackStaleCopyNeverOverwritesNewer(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	lsn1 := 1 + r.Uint64N(1<<20)
	lsn2 := lsn1 + 1 + r.Uint64N(1<<20)
	c := newCache(t, cacheOpts{frames: 4})
	ctx := ctxT(t)
	f, err := c.pager.Fault(ctx, kNodes, 5)
	if err != nil {
		t.Fatal(err)
	}
	c.dirty(t, f, lsn1-1, lsn1)
	entered, release := stallFirstGate(c)
	first := make(chan error, 1)
	go func() { first <- c.pager.WriteBack(ctx, f) }()
	<-entered
	c.dirty(t, f, lsn1-1, lsn2) // version 2; the frame stays dirty
	within(t, "the second write-back while the first waits for the WAL", func() {
		if err := c.pager.WriteBack(ctx, f); err != nil {
			t.Errorf("second write-back: %v", err)
		}
	})
	if got := writtenLSN(t, c, 5); got != lsn2 || c.frames.State(f).Dirty() {
		t.Fatalf("after the second write-back: file LSN %d (want %d), dirty %v", got, lsn2, c.frames.State(f).Dirty())
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first write-back: %v", err)
	}
	if got, dirty := writtenLSN(t, c, 5), c.frames.State(f).Dirty(); !dirty && got != lsn2 {
		t.Fatalf("the stale write-back overwrote the newer image: file LSN %d, want %d, and the frame is clean", got, lsn2)
	}
	if n := c.file.writes.Load(); n != 1 {
		t.Fatalf("%d data-file writes, want 1 (the stale copy must be skipped)", n)
	}
	if s := c.frames.State(f); s.Pins() != 0 || s.Shared() != 0 || s.Exclusive() || c.pager.Stats().IOSlotsInUse != 0 {
		t.Fatalf("write-backs left pins %d, shared %d, exclusive %v, slots %d", s.Pins(), s.Shared(), s.Exclusive(), c.pager.Stats().IOSlotsInUse)
	}
}

// TestWriteBackPinsFrameWhileInFlight is the eviction half of rmp #3729: two
// write-backs copy the same version; W1 parks in the WAL force, W2 writes and
// cleans the frame. While W1 is in flight the clean frame must stay pinned,
// so no eviction can rebind it and let W1's copy land over a newer image of
// the page written from another frame. W1 then finds a newer copy written and
// skips its write.
func TestWriteBackPinsFrameWhileInFlight(t *testing.T) {
	env := testfw.Begin(t)
	lsn := 1 + env.Rand().Uint64N(1<<20)
	c := newCache(t, cacheOpts{frames: 4})
	ctx := ctxT(t)
	f, err := c.pager.Fault(ctx, kNodes, 5)
	if err != nil {
		t.Fatal(err)
	}
	c.dirty(t, f, lsn-1, lsn)
	entered, release := stallFirstGate(c)
	first := make(chan error, 1)
	go func() { first <- c.pager.WriteBack(ctx, f) }()
	<-entered
	within(t, "the second write-back while the first waits for the WAL", func() {
		if err := c.pager.WriteBack(ctx, f); err != nil {
			t.Errorf("second write-back: %v", err)
		}
	})
	s := c.frames.State(f)
	reclaimed := c.ev.Reclaim(f, MakeBinding(uint8(kNodes), 5))
	if s.Dirty() || s.Pins() != 1 || reclaimed {
		close(release)
		firstErr := <-first
		t.Fatalf("clean frame with a write-back in flight: dirty %v, pins %d (want 1), reclaimed %v (want false); first write-back: %v", s.Dirty(), s.Pins(), reclaimed, firstErr)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatalf("first write-back: %v", err)
	}
	if n := c.file.writes.Load(); n != 1 {
		t.Fatalf("%d data-file writes, want 1 (the copy of an already written ticket is skipped)", n)
	}
	if s := c.frames.State(f); s.Pins() != 0 || s.Dirty() {
		t.Fatalf("after both write-backs: pins %d, dirty %v", s.Pins(), s.Dirty())
	}
	if got := writtenLSN(t, c, 5); got != lsn {
		t.Fatalf("file LSN %d, want %d", got, lsn)
	}
}
