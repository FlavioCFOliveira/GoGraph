package checkpoint_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// TestWaitForACheckpointEndsWithItsContext: a checkpoint hangs in a page write. A caller
// that waits for it goes when its context ends (rmp #3997).
func TestWaitForACheckpointEndsWithItsContext(t *testing.T) {
	s := newStore(t)
	commitNodes(t, s.g, 20, 2000)
	inWrite, goOn := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	s.fs.set(&ioHooks{onWrite: func(string, int64) {
		if once.CompareAndSwap(false, true) {
			close(inWrite)
			<-goOn
		}
	}})
	cp := ownCheckpointer(t, s, &checkpoint.PagedConfig{})
	first := make(chan error, 1)
	go func() { first <- cp.RunOnce(context.Background()) }()
	<-inWrite
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	second := make(chan error, 1)
	go func() { second <- cp.RunOnce(ctx) }()
	select {
	case err := <-second:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("RunOnce = %v, want the end of its context", err)
		}
		close(goOn)
	case <-time.After(20 * time.Second):
		t.Error("RunOnce waits for the other checkpoint although its context has ended")
		close(goOn)
		if err := <-second; err != nil {
			t.Log(err)
		}
	}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
}

// TestPacingStopsForAWaiter: a paced checkpoint that would take minutes ends at once when
// somebody waits for it.
func TestPacingStopsForAWaiter(t *testing.T) {
	ctx := context.Background()
	s := newStore(t)
	commitNodes(t, s.g, 50, 2000)
	var writes atomic.Int64
	s.fs.set(&ioHooks{onWrite: func(string, int64) { writes.Add(1) }})
	// One page in two seconds.
	cp := ownCheckpointer(t, s, &checkpoint.PagedConfig{WALBytes: 1, Interval: time.Millisecond, RateBytesPerSec: pagefile.PageSize / 2})
	if err := cp.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 20*time.Second, "the paced flush", func() bool { return writes.Load() >= 1 })
	done := make(chan error, 1)
	go func() { done <- cp.RunOnce(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Error("the checkpoint keeps its pace while somebody waits for it")
		cp.Stop()
		if err := <-done; err != nil {
			t.Log(err)
		}
	}
	if st := cp.Stats(); st.Checkpoints < 2 || st.Failures != 0 {
		t.Errorf("Stats %+v: want the paced checkpoint completed, not cancelled", st)
	}
}
