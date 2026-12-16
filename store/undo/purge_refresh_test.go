package undo_test

// purge_refresh_test.go — a stream whose refresh failed is not lost from the
// purge heap (sprint 382 task 3428, regression test of its FINDING on
// store/txn/pagedcommit TestBackend_ConcurrentCommits).
//
// Purge refreshes a stream — reads its head TXHDR and files it in the heap —
// when the stream's generation changed. The refresh took the stream out of the
// heap and marked it idle before reading any page; a page load that then found
// its latch busy (pagecache.ErrWouldBlock under TryOnly) ended the pass with
// the stream idle and its generation already recorded, so no later pass
// refreshed it until its next commit. Later commits of other streams were
// purged meanwhile, out of commit order: their undo pages were freed while the
// skipped transaction's versions sat below theirs in the same chains, and its
// purge walk then read a freed page ("undo record size out of range").

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestPurge_FailedRefreshKeepsCommitOrder: the first page load after an
// earlier commit (T1) fails as a busy latch — the load of T1's stream refresh,
// the only refresh due while a reader holds the horizon — and a later commit
// (T2) on another stream follows. Once the reader ends, T1 must be purged no
// later than T2: when T2's commit-status entry is gone, T1's is gone too.
func TestPurge_FailedRefreshKeepsCommitOrder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	g, err := paged.OpenInMemory[string, int64](ctx, paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{PageCacheBytes: 4 << 20, Streams: 4, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := g.Close(cctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	c := g.Components()
	var n1, n2 uint64
	var setup uint64
	if setup, err = g.UpdateTS(ctx, func(tx *paged.Tx[string, int64]) error {
		if n1, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		n2, err = tx.CreateNode(ctx, nil, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Purge the setup first, so the only refresh due below is T1's stream's.
	waitFor(t, "purge of the setup transaction", func() bool { return c.Purger.PurgedThrough() >= setup })

	reader, err := g.Begin(ctx) // holds the horizon: nothing below is purged yet
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback(context.Background()) }() // ended already on the passing path
	t1, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = t1.Rollback(context.Background()) }() // committed on the passing path
	if err := t1.SetNodeProperty(ctx, n1, "p", lpg.Int64Value(1)); err != nil {
		t.Fatal(err)
	}
	// T2 writes while T1 holds its stream, so it takes another one.
	t2, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = t2.Rollback(context.Background()) }() // committed on the passing path
	if err := t2.SetNodeProperty(ctx, n2, "p", lpg.Int64Value(2)); err != nil {
		t.Fatal(err)
	}
	if mvcc.TxIDStream(t1.TxID()) == mvcc.TxIDStream(t2.TxID()) {
		t.Fatalf("T1 and T2 share stream %d", mvcc.TxIDStream(t1.TxID()))
	}
	id1, id2 := t1.TxID(), t2.TxID()

	var hits atomic.Int32
	fired := make(chan struct{})
	undo.SetPurgeLoadFault(c.Purger, func(uint64) error {
		if hits.Add(1) == 1 {
			close(fired)
			return pagecache.ErrWouldBlock
		}
		return nil
	})
	t.Cleanup(func() { undo.SetPurgeLoadFault(c.Purger, nil) })
	if err := t1.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wait(t, fired, "the refresh of T1's stream to fail on a busy latch")
	if err := t2.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "purge of T2", func() bool {
		c.Purger.Notify()
		if err := c.Purger.Err(); err != nil {
			t.Fatalf("purge failed: %v", err)
		}
		st, _ := c.Status.Resolve(id2)
		return st == mvcc.StatusAbsent
	})
	if st, _ := c.Status.Resolve(id1); st != mvcc.StatusAbsent {
		t.Fatalf("T2 %#x purged while the earlier commit T1 %#x is not (status %v): purge lost T1's stream after its refresh failed", id2, id1, st)
	}
}

// waitFor polls cond every millisecond and fails the test after 10 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}
