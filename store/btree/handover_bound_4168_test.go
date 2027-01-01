package btree

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
)

// TestStoppedHandOversAreBounded: the walks that wait do not grow without bound.
func TestStoppedHandOversAreBounded(t *testing.T) {
	testfw.Begin(t)
	ctx := testCtx(t, time.Minute)
	h := newHarness(t, harnessOpts{})
	e := h.dirs.env
	tr, pages := load4168(ctx, t, h, FirstUserTree, bigBulkEntries(3))
	for range maxHandOvers + 3 {
		var looks atomic.Int64
		if err := e.handOver(at4168(ctx, 1, pagecache.ErrWouldBlock, &looks), pageWalk{tree: tr, at: pages[0], lvl: -1}); !errors.Is(err, pagecache.ErrWouldBlock) {
			t.Fatal(err)
		}
	}
	if len(e.handing) != maxHandOvers {
		t.Errorf("%d walks wait, want %d", len(e.handing), maxHandOvers)
	}
}
