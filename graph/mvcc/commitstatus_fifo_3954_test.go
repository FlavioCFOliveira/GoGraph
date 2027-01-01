package mvcc

// commitstatus_fifo_3954_test.go — a released undo stream goes to the writer that has
// waited longest (tasks 3488, 3954).

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestCommitStatus_WaitersAreServedInOrder fills the ring of the only stream, queues
// waiters one by one and frees one slot at a time. Each slot must go to the oldest
// waiter, also when a newcomer asks for a stream before that waiter looks again: a
// waiter that newer writers overtake pins, with its snapshot, the slots it waits for.
func TestCommitStatus_WaitersAreServedInOrder(t *testing.T) {
	testfw.Begin(t)
	synctest.Test(t, func(t *testing.T) {
		const waiters = 6
		cs, err := NewCommitStatus(CommitStatusConfig{Streams: 1, AcquireWait: time.Hour})
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		ring := make([]uint64, CommitRingSlots)
		for i := range ring {
			ring[i] = begin(t, cs, 0)
			commit(t, cs, ring[i], uint64(i+1))
		}
		type grant struct {
			waiter int
			txid   uint64
		}
		grants := make(chan grant, waiters)
		ask := func(i int) {
			go func() {
				txid, _, err := cs.Begin(context.Background(), 0)
				if err != nil {
					t.Errorf("waiter %d: %v", i, err)
				}
				grants <- grant{i, txid}
			}()
			synctest.Wait()
		}
		// The clock of the bubble moves only when every goroutine is blocked, so the
		// waiters that sleep between two looks do not look before the newcomer asked.
		const early = waiters / 2
		for i := range early {
			ask(i)
		}
		for i := range waiters {
			if err := cs.Forget(ring[i]); err != nil {
				t.Fatal(err)
			}
			if n := early + i; n < waiters {
				ask(n)
			}
			g := <-grants
			if g.waiter != i {
				t.Errorf("slot %d went to waiter %d, want the oldest, %d", i, g.waiter, i)
			}
			commit(t, cs, g.txid, uint64(CommitRingSlots+i+1))
		}
	})
}
