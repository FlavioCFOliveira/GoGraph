package pagecache

// evict_progress_3905_test.go — a fault waits while write-back advances, and
// write-back advances while faults wait (rmp #3905).

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// newDirtyPage creates page and leaves it dirty and unlatched.
func (c *cache) newDirtyPage(ctx context.Context, page uint64) error {
	f, err := c.pager.NewPage(ctx, kNodes, page)
	if err != nil {
		return err
	}
	c.frames.MarkDirty(f, page)
	c.arena.StoreWords(f, 0, []uint64{page})
	c.frames.ExclusiveRelease(f)
	return nil
}

// TestManyWritersOutpacingWriteBack: 128 writers create dirty pages faster than
// write-back cleans them, over 512 frames. Each completed write-back frees one frame and
// wakes every waiting fault, so a fault loses many more than maxIdleRounds races; none
// may give up. [TestWriterOutpacingWriteBack] is the case of one writer.
func TestManyWritersOutpacingWriteBack(t *testing.T) {
	testfw.Begin(t)
	const frames, writers, perWriter = 512, 128, 16
	c := newCache(t, cacheOpts{frames: frames, start: true})
	c.file.writeHook = func(int64) error {
		time.Sleep(200 * time.Microsecond) // write-back slower than page creation
		return nil
	}
	ctx := ctxT(t)
	var last atomic.Uint64
	last.Store(1)
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			for range perWriter {
				if err := c.newDirtyPage(ctx, last.Add(1)); err != nil {
					t.Errorf("%v; evictor %+v; census %+v", err, c.ev.Stats(), c.frames.Census())
					return
				}
			}
		})
	}
	wg.Wait()
	if st := c.ev.Stats(); st.WriteBacks == 0 || st.BlockedAcquires < writers || st.Exhausted != 0 {
		t.Fatalf("evictor %+v: want write-backs, at least %d blocked faults and none exhausted", st, writers)
	}
}

// TestWriteBackPassesOverLatchedFrame: a frame is latched after it was queued for
// write-back, and its holder then faults, as a structure change of the B+tree does. The
// only write-back worker must pass over that frame and clean another one for the fault;
// a worker that waited for the latch would wait for the fault that waits for it.
func TestWriteBackPassesOverLatchedFrame(t *testing.T) {
	testfw.Begin(t)
	const frames = 8
	c := newCache(t, cacheOpts{frames: frames, reserve: 1, writers: 1})
	fs := fillCache(t, c, frames)
	for i, f := range fs {
		c.dirty(t, f, uint64(i+1), uint64(i+1))
	}
	writing, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	defer release() // the worker must run on, or closing the cache waits for it
	var once sync.Once
	c.file.writeHook = func(int64) error {
		once.Do(func() { close(writing); <-resume })
		return nil
	}
	if err := c.ev.Start(c.pager); err != nil {
		t.Fatal(err)
	}
	<-writing // the worker is inside its first write
	waitFor(t, "every dirty frame to be queued", func() bool { return c.ev.Stats().WriteBacksInFlight == frames })
	// Latch every queued frame but the last, which the worker reaches after the others,
	// and pin the frame being written, so that its write-back does not free it.
	var held []uint32
	var pinned uint32
	for f := range uint32(frames - 1) { // the evictor queues in the order of the frames
		if c.frames.State(f).Pins() != 0 {
			c.frames.Pin(f)
			pinned = f
		} else if c.frames.ExclusiveTryAcquire(f) {
			held = append(held, f)
		}
	}
	if len(held) != frames-2 {
		t.Fatalf("latched %d frames, want %d", len(held), frames-2)
	}
	release()
	if _, err := c.pager.Fault(ctxT(t), kNodes, 100); err != nil {
		t.Fatalf("fault of the latch holder: %v; evictor %+v; census %+v", err, c.ev.Stats(), c.frames.Census())
	}
	c.frames.Unpin(pinned)
	for _, f := range held {
		if !c.frames.State(f).Dirty() {
			t.Errorf("frame %d was written back while it was latched", f)
		}
		c.frames.ExclusiveRelease(f)
	}
	// They are written back on a later lap.
	for page := uint64(101); page < 101+frames; page++ {
		if _, err := c.pager.Fault(ctxT(t), kNodes, page); err != nil {
			t.Fatalf("fault of page %d after the latches were released: %v", page, err)
		}
	}
}
