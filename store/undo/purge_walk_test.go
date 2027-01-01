package undo_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// errAbort makes a write transaction roll back.
var errAbort = errors.New("abort the transaction")

// TestPurge_BusyPageAfterReleaseNeverReleasesTwice forces the interleaving of
// task 3498's id-reuse defect: purge releases the id of a rolled-back node
// insert, then a page load of the same walk finds its latch busy
// (pagecache.ErrWouldBlock under TryOnly); an allocator takes the released id
// before the next pass. The next pass must resume after the released record:
// handing it to the record purger again would find the slot free and the free
// bit clear (the allocator took it) and set the bit a second time, so the id
// would be handed out twice.
func TestPurge_BusyPageAfterReleaseNeverReleasesTwice(t *testing.T) {
	t.Parallel()
	g, err := paged.OpenInMemory[string, int64](t.Context(), paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{PageCacheBytes: 4 << 20, Streams: 2, CheckpointInterval: time.Hour, CheckpointWALBytes: 1 << 40})
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	c := g.Components()
	p := c.Purger

	// The fault: the first page load after the release fails once as a busy
	// latch; the load after it waits until the test has taken the id.
	var (
		mu      sync.Mutex
		phase   int
		failed  = make(chan struct{})
		resumed = make(chan struct{})
	)
	undo.SetPurgeLoadFault(p, func(uint64) error {
		if p.Stats().IDsReleased == 0 {
			return nil
		}
		mu.Lock()
		ph := phase
		phase++
		mu.Unlock()
		switch ph {
		case 0:
			close(failed)
			return pagecache.ErrWouldBlock
		case 1:
			<-resumed
		}
		return nil
	})
	t.Cleanup(func() { undo.SetPurgeLoadFault(p, nil) })

	var created uint64
	err = g.Update(t.Context(), func(tx *paged.Tx[string, int64]) error {
		id, err := tx.CreateNode(t.Context(), nil, nil)
		if err != nil {
			return err
		}
		created = id
		return errAbort
	})
	if !errors.Is(err, errAbort) {
		t.Fatalf("Update = %v, want the abort", err)
	}
	wait(t, failed, "purge to release the id and fail a page load")

	ctx := t.Context()
	first, err := c.NodeIDs.Allocate(ctx, 0)
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if first != created {
		t.Fatalf("first allocation = %d, want the released id %d", first, created)
	}
	close(resumed)
	deadline := time.Now().Add(10 * time.Second)
	for p.Stats().Transactions == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("purge did not finish the rolled-back transaction: %+v", p.Stats())
		}
		time.Sleep(time.Millisecond)
	}
	if st := p.Stats(); st.IDsReleased != 1 || st.Actions != 1 {
		t.Fatalf("purge released %d ids in %d record actions, want 1 and 1", st.IDsReleased, st.Actions)
	}
	second, err := c.NodeIDs.Allocate(ctx, 0)
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if second == created {
		t.Fatalf("node id %d handed out twice", created)
	}
}

// wait fails the test when ch is not closed within a bound.
func wait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}
