package mvcc

// purge_progress_3959_test.go — a writer that finds every ring full waits for as
// long as purge goes on freeing entries, and is refused once purge has freed none for
// the acquisition bound (rmp #3959). Before, the bound counted from the start of the
// wait: writers that were faster than purge were refused although it progressed.

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestCommitStatus_WaitsWhilePurgeProgresses(t *testing.T) {
	testfw.Begin(t)
	synctest.Test(t, func(t *testing.T) {
		const (
			bound   = 2 * time.Second
			writers = 4
		)
		cs, err := NewCommitStatus(CommitStatusConfig{Streams: 1, AcquireWait: bound})
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		ring := make([]uint64, CommitRingSlots)
		for i := range ring {
			ring[i] = begin(t, cs, 0)
			commit(t, cs, ring[i], uint64(i+1))
		}
		granted := make(chan uint64, writers)
		for range writers {
			go func() {
				txid, _, err := cs.Begin(context.Background(), 0)
				if err != nil {
					t.Errorf("a writer was refused while purge progressed: %v", err)
				}
				granted <- txid
			}()
		}
		// Purge frees an entry a little before the bound passes, again and again.
		for i := range writers {
			time.Sleep(bound - 100*time.Millisecond)
			if err := cs.Forget(ring[i]); err != nil {
				t.Fatal(err)
			}
			if txid := <-granted; txid != 0 {
				commit(t, cs, txid, uint64(CommitRingSlots+i+1))
			}
		}
		// Purge has stopped: the next writer is refused after the bound.
		start := time.Now()
		if _, _, err := cs.Begin(context.Background(), 0); !errors.Is(err, ErrNoUndoStream) {
			t.Errorf("Begin with every ring full and no purge = %v, want ErrNoUndoStream", err)
		}
		if d := time.Since(start); d < bound || d > bound+bound/2 {
			t.Errorf("refused after %v, want about %v", d, bound)
		}
	})
}
