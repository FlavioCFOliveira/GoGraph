package pagecache

// context_panic_3969_test.go — rmp #3969: a method of a caller's context that
// panics while the cache waits leaves nothing behind: no frame in filling, no
// waiter in a queue, no pending mark that holds shared acquirers back.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// panicDone is a context whose Done panics. Err is quiet, so that the panic comes
// at the wait itself.
type panicDone struct{ context.Context } //nolint:containedctx // it is a context

func (panicDone) Done() <-chan struct{} { panic("context panic") }
func (panicDone) Err() error            { return nil }

// mustPanic runs fn and fails the test when it returns.
func mustPanic(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		t.Helper()
		if recover() == nil {
			t.Fatal("no panic: the call did not wait, and the test proves nothing")
		}
	}()
	fn()
}

func TestContextPanicWhileAPageIsFilled(t *testing.T) {
	testfw.Begin(t)
	c := newCache(t, cacheOpts{frames: 16, maxIO: 1})
	c.file.putPage(5, nodePage(5, 1, 5))
	slot := <-c.pager.slots // the read below waits for the only I/O slot
	mustPanic(t, func() { _, _ = c.pager.Fault(panicDone{t.Context()}, kNodes, 5) })
	c.pager.releaseSlot(slot)
	for f := range c.frames.NumFrames() {
		if s := c.frames.State(f); s.Exclusive() || s.Shared() != 0 || s.FrameState() == FrameFilling {
			t.Errorf("frame %d left latched or filling: %#x", f, uint64(s))
		}
	}
	within(t, "a fault of the same page", func() {
		if _, err := c.pager.Fault(ctxT(t), kNodes, 5); err != nil {
			t.Error(err)
		}
	})
}

func TestContextPanicWhileAWriterWaitsForALatch(t *testing.T) {
	testfw.Begin(t)
	_, ft := smallTable(t, 4)
	const f = 1
	if !ft.SharedTryAcquire(f) {
		t.Fatal("the latch is not free")
	}
	mustPanic(t, func() { _ = ft.ExclusiveAcquire(panicDone{t.Context()}, f) })
	// The writer that is gone holds no reader back, and is woken by nobody.
	if !ft.SharedTryAcquire(f) {
		t.Fatal("a shared acquirer waits behind a writer that is gone")
	}
	ft.SharedRelease(f)
	ft.SharedRelease(f)
	within(t, "the next writer", func() {
		if err := ft.ExclusiveAcquire(ctxT(t), f); err != nil {
			t.Error(err)
		}
	})
	ft.ExclusiveRelease(f)
	sh := &ft.waits.shards[f&(waitShards-1)]
	if sh.head != nil {
		t.Error("a waiter is still queued")
	}
}
