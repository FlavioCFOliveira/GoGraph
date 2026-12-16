package undo_test

// purge_order_test.go — purge keeps commit order across streams (sprint 382
// task 3474, regression test of its FINDING on task 3428 "Implement undo
// purge").
//
// A committed head whose transaction has published its commit but not yet
// released its stream is not ready to purge. Purge used to take it out of the
// heap and go on with later commits of other streams. Those later
// transactions' versions sit above it in the same version chains; purging
// them first freed their undo pages while a newer version still linked to
// them (a superseded purge that frees nothing does not cut the link), and the
// superseded walk of the earlier transaction then followed that link into a
// freed page: "undo record size out of range", a fail-stop of the store
// (reproduced by store/txn/pagedcommit TestBackend_ConcurrentCommits under
// -race).

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestPurge_CommittedUnreleasedHeadBlocksLaterCommits: while the earliest
// committed transaction is not ready (held by the readiness seam), no later
// commit is purged — their commit-status entries stay and the purged-through
// timestamp stays below the held commit; once it is ready, everything is
// purged in order without a fail-stop.
func TestPurge_CommittedUnreleasedHeadBlocksLaterCommits(t *testing.T) {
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
	var id uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		id, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "p", Value: lpg.Int64Value(0)}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	reader, err := g.Begin(ctx) // holds the horizon below every write below
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Rollback(context.Background()) }() // ended already on the passing path
	// Three commits on three streams: after each, an explicit transaction
	// that wrote another node holds the stream the commit used, so the next
	// commit takes another one.
	others := make([]uint64, 3)
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		for i := range others {
			if others[i], err = tx.CreateNode(ctx, nil, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	txids := make([]uint64, 3)
	blockers := make([]*paged.Tx[string, int64], 0, len(txids))
	defer func() {
		for _, b := range blockers {
			_ = b.Rollback(context.Background()) // ended already on the passing path
		}
	}()
	for i := range txids {
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			err := tx.SetNodeProperty(ctx, id, "p", lpg.Int64Value(int64(i+1)))
			txids[i] = tx.TxID()
			return err
		}); err != nil {
			t.Fatal(err)
		}
		b, err := g.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		blockers = append(blockers, b)
		if err := b.SetNodeProperty(ctx, others[i], "q", lpg.Int64Value(int64(i))); err != nil {
			t.Fatal(err)
		}
		if mvcc.TxIDStream(b.TxID()) != mvcc.TxIDStream(txids[i]) {
			t.Fatalf("blocker on stream %d, commit %d on stream %d: the next commit may reuse it", mvcc.TxIDStream(b.TxID()), i, mvcc.TxIDStream(txids[i]))
		}
	}
	for _, b := range blockers {
		if err := b.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	_, held := c.Status.Resolve(txids[0])
	undo.SetPurgeReadyFault(c.Purger, func(txid uint64) bool { return mvcc.SameTx(txid, txids[0]) })
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	passes := c.Purger.Stats().Passes
	for c.Purger.Stats().Passes < passes+20 {
		c.Purger.Notify()
		time.Sleep(100 * time.Microsecond)
	}
	for _, later := range txids[1:] {
		if st, _ := c.Status.Resolve(later); st != mvcc.StatusCommitted {
			t.Fatalf("transaction %#x purged (status %v) while the earlier commit %#x was not ready", later, st, txids[0])
		}
	}
	if pt := c.Purger.PurgedThrough(); pt >= held {
		t.Fatalf("purged through %d while the commit at %d is not purged", pt, held)
	}
	undo.SetPurgeReadyFault(c.Purger, nil)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if err := c.Purger.Err(); err != nil {
			t.Fatalf("purge failed: %v", err)
		}
		all := true
		for _, tx := range txids {
			if st, _ := c.Status.Resolve(tx); st != mvcc.StatusAbsent {
				all = false
			}
		}
		if all {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("purge did not pass every commit in 10 s (%+v)", c.Purger.Stats())
		}
		c.Purger.Notify()
		time.Sleep(time.Millisecond)
	}
}
