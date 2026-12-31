package undo_test

// purge_count_test.go — a purged transaction is counted although its pass ends
// on a busy latch (sprint 382 task 3488, regression test of its FINDING on
// examples/37 TestCatalogue hz04/se03).
//
// A pass added the transactions it purged to PurgeStats.Transactions only
// after its loop; a page load that found its latch busy (pagecache.ErrWouldBlock
// under TryOnly) after a head was purged — the refresh of that head's stream —
// ended the pass early, and the transaction was never counted although its
// purge was complete.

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

// TestPurge_BusyAfterPurgeStillCounts: the first look for the next transaction after
// T is purged — the refresh of T's stream in the same pass — fails as a busy
// latch. Once T is purged, PurgeStats.Transactions must have grown by exactly
// the one transaction T appended to undo.
func TestPurge_BusyAfterPurgeStillCounts(t *testing.T) {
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
	var n uint64
	setup, err := g.UpdateTS(ctx, func(tx *paged.Tx[string, int64]) error {
		n, err = tx.CreateNode(ctx, nil, nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "purge of the setup transaction", func() bool {
		c.Purger.Notify()
		return c.Purger.PurgedThrough() >= setup && c.Purger.Stats().History == 0
	})
	u0, p0 := c.Undo.Stats().Transactions, c.Purger.Stats().Transactions

	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // committed on the passing path
	if err := tx.SetNodeProperty(ctx, n, "p", lpg.Int64Value(1)); err != nil {
		t.Fatal(err)
	}
	id := tx.TxID()

	var armed atomic.Bool
	fired := make(chan struct{})
	undo.SetPurgeLoadFault(c.Purger, func(uint64) error {
		// The first look after T is forgotten: the refresh that follows the
		// purge of T, in the same pass.
		if st, _ := c.Status.Resolve(id); st == mvcc.StatusAbsent && armed.CompareAndSwap(false, true) {
			close(fired)
			return pagecache.ErrWouldBlock
		}
		return nil
	})
	t.Cleanup(func() { undo.SetPurgeLoadFault(c.Purger, nil) })
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	c.Purger.Notify()
	wait(t, fired, "the look after the purge of T to fail on a busy latch")
	waitFor(t, "purge of T", func() bool {
		c.Purger.Notify()
		if err := c.Purger.Err(); err != nil {
			t.Fatalf("purge failed: %v", err)
		}
		st, _ := c.Status.Resolve(id)
		return st == mvcc.StatusAbsent && c.Purger.Stats().History == 0
	})
	du, dp := c.Undo.Stats().Transactions-u0, c.Purger.Stats().Transactions-p0
	if du != 1 || dp != du {
		t.Fatalf("undo appended %d transaction(s), purge counted %d purged: a transaction purged in a pass that ended on a busy latch was not counted", du, dp)
	}
}
