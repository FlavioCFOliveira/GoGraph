package paged_test

// visible_d577_test.go — regression test of sprint decision D577 (task 3445):
// paged.Graph.Update returns only once its commit is visible to new
// snapshots, so two sequential Updates of one record succeed without
// AwaitVisible even while an earlier commit timestamp is still in flight.
//
// Before D577 Update returned as soon as its commit was published; the
// frontier stays below an in-flight lower timestamp, so the next Update's
// snapshot did not see the first commit and its write of the same node was
// refused as a write-write conflict with a committed version.

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

func TestD577SequentialUpdatesSeeEachOther(t *testing.T) {
	ctx := t.Context()
	o := openDurable(t, filepath.Join(t.TempDir(), "db"))
	defer mustCloseOpened(t, o)
	pg := o.Paged()
	clock := pg.Components().Clock

	var id uint64
	if err := pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		var err error
		id, err = tx.CreateNode(ctx, []string{"K"}, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// A commit timestamp allocated and not yet published: the frontier stays
	// below it until it is. It is published once a caller waits for
	// visibility (or, on the old code, which never waits, at the test's end).
	inflight := clock.NextCommitTS()
	published := make(chan struct{})
	stop := make(chan struct{})
	go func() {
		defer close(published)
		for clock.AwaitingVisible() == 0 {
			select {
			case <-stop:
				clock.PublishCommitTS(inflight)
				return
			case <-time.After(time.Millisecond):
			}
		}
		clock.PublishCommitTS(inflight)
	}()
	defer func() {
		close(stop)
		<-published
	}()

	for i, v := range []int64{1, 2} {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			return tx.SetNodeProperty(ctx, id, "v", lpg.Int64Value(v))
		})
		cancel()
		if err != nil {
			t.Fatalf("Update %d of node %d without AwaitVisible: %v", i+1, id, err)
		}
	}
	if v, _ := d570Prop(ctx, t, pg, mvcc.Snapshot{StartTS: clock.ReadTS()}, id, "v"); v != lpg.Int64Value(2) {
		t.Errorf("value after the two Updates: %v, want 2", v)
	}
}
