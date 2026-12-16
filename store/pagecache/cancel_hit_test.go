package pagecache

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestCancelledContextOnResidentPage pins where the Pager observes
// cancellation (task 3607): a Fault or Ring.Fault that finds its page
// resident returns it without checking ctx; a miss, a wait on a page being
// filled, ReadPage and LatchExclusive all fail with ctx's error and read
// nothing.
func TestCancelledContextOnResidentPage(t *testing.T) {
	c := newCache(t, cacheOpts{frames: 32})
	for _, no := range []uint64{5, 6, 7} {
		c.file.putPage(no, nodePage(no, 1, no))
	}
	f, err := c.pager.Fault(ctxT(t), kNodes, 5)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctxT(t))
	cancel()

	t.Run("hit returns the resident page", func(t *testing.T) {
		before := c.pager.Stats()
		got, err := c.pager.Fault(cancelled, kNodes, 5)
		if err != nil || got != f {
			t.Fatalf("Fault = %d, %v; want %d, nil", got, err, f)
		}
		r, err := NewRing(&RingConfig{Pager: c.pager, Evictor: c.ev, Strategy: BulkRead})
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		if got, err := r.Fault(cancelled, kNodes, 5); err != nil || got != f {
			t.Fatalf("Ring.Fault = %d, %v; want %d, nil", got, err, f)
		}
		after := c.pager.Stats()
		if after.Hits != before.Hits+2 || after.PagesRead != before.PagesRead {
			t.Fatalf("stats %+v -> %+v: want two hits and no read", before, after)
		}
	})

	t.Run("ReadPage and LatchExclusive check ctx on a resident page", func(t *testing.T) {
		var dst [pagefile.PageSize / 8]uint64
		if err := c.pager.ReadPage(cancelled, kNodes, 5, &dst); !errors.Is(err, context.Canceled) {
			t.Fatalf("ReadPage: %v, want context.Canceled", err)
		}
		if _, err := c.pager.LatchExclusive(cancelled, kNodes, 5); !errors.Is(err, context.Canceled) {
			t.Fatalf("LatchExclusive: %v, want context.Canceled", err)
		}
		if s := c.frames.State(f); s.Exclusive() || s.Shared() != 0 {
			t.Fatalf("frame left latched: %#x", uint64(s))
		}
	})

	t.Run("miss reads nothing", func(t *testing.T) {
		before := c.pager.Stats()
		if _, err := c.pager.Fault(cancelled, kNodes, 6); !errors.Is(err, context.Canceled) {
			t.Fatalf("Fault of a missing page: %v, want context.Canceled", err)
		}
		if _, ok := c.pages.Lookup(uint8(kNodes), 6); ok {
			t.Fatal("a cancelled miss mapped the page")
		}
		if after := c.pager.Stats(); after.PagesRead != before.PagesRead || after.Faults != before.Faults {
			t.Fatalf("stats %+v -> %+v: a cancelled miss read a page", before, after)
		}
	})

	t.Run("wait on a filling page", func(t *testing.T) {
		gate := make(chan struct{})
		var started atomic.Bool
		c.file.readHook = func(int64) {
			started.Store(true)
			<-gate
		}
		done := make(chan error, 1)
		go func() {
			_, err := c.pager.Fault(ctxT(t), kNodes, 7)
			done <- err
		}()
		waitFor(t, "the read to start", started.Load)
		within(t, "a cancelled fault of a filling page", func() {
			if _, err := c.pager.Fault(cancelled, kNodes, 7); !errors.Is(err, context.Canceled) {
				t.Errorf("Fault of a filling page: %v, want context.Canceled", err)
			}
		})
		close(gate)
		if err := <-done; err != nil {
			t.Fatalf("filling fault: %v", err)
		}
		c.file.readHook = nil
	})
}
