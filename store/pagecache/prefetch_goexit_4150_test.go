package pagecache

import (
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestPrefetchEndedByTheHost_4150: a read of the host's file system ends the only prefetch goroutine
// with runtime.Goexit. The page that it was reading can be read, the next hints are served, and
// Close ends.
func TestPrefetchEndedByTheHost_4150(t *testing.T) {
	testfw.Begin(t)
	c, pf, r := prefetchCache(t, 1, 8)
	var ended atomic.Bool
	c.file.readHook = func(int64) {
		if ended.CompareAndSwap(false, true) {
			runtime.Goexit()
		}
	}
	if err := pf.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !r.Prefetch(kNodes, 2, 1) {
		t.Fatal("hint refused")
	}
	waitFor(t, "the end of the goroutine", ended.Load)
	within(t, "a fault of the same page", func() {
		if _, err := c.pager.Fault(ctxT(t), kNodes, 2); err != nil {
			t.Error(err)
		}
	})
	if !r.Prefetch(kNodes, 3, 4) {
		t.Fatal("hint refused")
	}
	waitFor(t, "the next hint", func() bool { return pf.Stats().Pages == 4 })
	if s := pf.Stats(); s.Goroutines != 1 || s.Errors != 1 {
		t.Errorf("%d goroutines and %d errors, want 1 and 1", s.Goroutines, s.Errors)
	}
}
