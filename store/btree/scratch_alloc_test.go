package btree

import (
	"runtime"
	"testing"
	"time"
)

// TestWriteScratchPooled guards task 3527 FINDING 5636: Insert and Update
// encoded their entry into a stack [maxEditStack]byte that escaped through the
// ValueFiller interface, so every write allocated ~4 KiB whatever its entry's
// size (86 % of example 26's build allocation). The scratch is now pooled; a
// write through a ValueFiller logger must allocate far less than one buffer.
func TestWriteScratchPooled(t *testing.T) {
	if scratchRaceEnabled {
		t.Skip("sync.Pool drops items at random under the race detector")
	}
	ctx := testCtx(t, time.Minute)
	h := newHarness(t, harnessOpts{})
	tr := h.userTree(ctx, FirstUserTree)
	fl := &fillLogger{inner: h.leafLogger(), marker: 'x'}
	key := []byte{1, 0, 0, 0, 0, 0, 0, 0}
	e := Entry{Key: key, Value: make([]byte, 16)}
	if err := tr.Insert(ctx, e, fl); err != nil {
		t.Fatal(err)
	}
	const ops = 256
	for range 8 { // warm the pools
		if err := tr.Update(ctx, e, fl); err != nil {
			t.Fatal(err)
		}
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range ops {
		if err := tr.Update(ctx, e, fl); err != nil {
			t.Fatal(err)
		}
	}
	runtime.ReadMemStats(&after)
	per := (after.TotalAlloc - before.TotalAlloc) / ops
	if per >= maxEditStack/4 {
		t.Fatalf("Update allocates %d B/op, want < %d (the entry scratch escapes again?)", per, maxEditStack/4)
	}
	t.Logf("Update: %d B/op", per)
}
