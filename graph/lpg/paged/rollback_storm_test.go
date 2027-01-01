package paged_test

// rollback_storm_test.go — a sustained stream of rolled-back writers must not
// exhaust the commit-status rings (task 3488). An ABORTED entry is reclaimable
// only once every registered reader began after its rollback ended (3390 C10),
// and a rollback did not move the visible frontier: with no commit in between,
// every later transaction started at the rollback's freeTS and pinned its
// entry, so after Streams x CommitRingSlots rollbacks (1 024 here) every
// stream's next slot was taken and the next writer waited out the acquisition
// bound and failed with mvcc.ErrNoUndoStream.
//
// A snapshot older than Streams x CommitRingSlots ended transactions does refuse
// the writers, by contract: it pins every slot. The writers of the storm hold
// snapshots too, and a host may stop one of them for as long as the others need for
// that many rollbacks (task 3954). So they run in rounds, each shorter than one ring.
// That a waiter is not overtaken without a bound is tested in graph/mvcc
// (TestCommitStatus_WaitersAreServedInOrder).

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

func TestRollbackStormDoesNotExhaustStreams(t *testing.T) {
	t.Parallel()
	const (
		// rounds of rolled-back writers per goroutine; with 4 streams of 256
		// ring slots, each arm rolls back several times the ring capacity.
		serialRounds = 4 * 4 * mvcc.CommitRingSlots
		writers      = 8
		perWriter    = 2 * mvcc.CommitRingSlots
		// perRound keeps the rollbacks that end while one snapshot is open,
		// (writers-1) x perRound, below the slots of a single stream.
		perRound = mvcc.CommitRingSlots / writers
	)
	ctx := t.Context()
	o := openDurable(t, filepath.Join(t.TempDir(), "db"))
	defer mustCloseOpened(t, o)
	pg := o.Paged()
	id := d570Node(ctx, t, pg)

	rollbackOne := func(i int) error {
		tx, err := pg.Begin(ctx)
		if err != nil {
			return err
		}
		werr := tx.SetNodeProperty(ctx, id, "x", lpg.Int64Value(int64(i)))
		if errors.Is(werr, mvcc.ErrSerializationConflict) {
			werr = nil // a concurrent writer holds the node: still a rollback
		}
		return errors.Join(werr, tx.Rollback(context.WithoutCancel(ctx)))
	}

	t.Run("serial", func(t *testing.T) {
		for i := range serialRounds {
			if err := rollbackOne(i); err != nil {
				t.Fatalf("rollback %d of %d: %v (commit-status %+v)", i, serialRounds, err, pg.Components().Status.Stats())
			}
		}
	})
	t.Run("concurrent", func(t *testing.T) {
		errs := make([]error, writers)
		for from := 0; from < perWriter && errors.Join(errs...) == nil; from += perRound {
			var wg sync.WaitGroup
			for w := range writers {
				wg.Go(func() {
					for i := range perRound {
						if err := rollbackOne(w*perWriter + from + i); err != nil {
							errs[w] = err
							return
						}
					}
				})
			}
			wg.Wait()
		}
		if err := errors.Join(errs...); err != nil {
			t.Fatalf("rollback storm: %v (commit-status %+v)", err, pg.Components().Status.Stats())
		}
	})
	if st := pg.Components().Status.Stats(); st.AcquireFailures != 0 {
		t.Fatalf("writers gave up on a stream %d times during the storm (%+v)", st.AcquireFailures, st)
	}
}
