package paged_test

// close_leak_test.go — Close must return although a transaction is never ended
// (task 3488: example 37's GG06 lpg arms hung in Close for an hour). Two
// halves: a backend WriteTx doomed by a void primitive stays Valid, so an owner
// that ends only valid transactions still ends it; and Close without a
// deadline is bounded, reporting ErrTransactionsRemain.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func TestDoomedBackendTxStaysValid(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pg, err := paged.OpenInMemory(ctx, paged.Config[int, int64]{Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec()},
		&paged.Options{PageCacheBytes: 4 << 20, Streams: 4})
	if err != nil {
		t.Fatal(err)
	}
	g := pg.LPG()
	var h uint64
	if err := pg.WriteImplicit(ctx, func(bw lpg.BackendWriter[int, int64]) error {
		a, err := bw.MergeNode(ctx, 1)
		if err != nil {
			return err
		}
		b, err := bw.MergeNode(ctx, 2)
		if err != nil {
			return err
		}
		h, err = bw.CreateRel(ctx, a, b, 1, "R", nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	tx := g.BeginVersionedTx()
	peer := g.BeginVersionedTx()
	_ = g.ApplyInVersionedTx(ctx, peer, func(w lpg.WriteTx) error { g.Writer(w).RemoveEdgeByHandle(1, 2, h); return nil })
	_ = g.ApplyInVersionedTx(ctx, tx, func(w lpg.WriteTx) error { g.Writer(w).RemoveEdgeByHandle(1, 2, h); return nil })
	if tx.Err() == nil {
		t.Fatal("the removal over the peer's removal did not doom the transaction")
	}
	if !tx.Valid() {
		t.Fatal("a doomed, still open transaction reports !Valid: an owner that ends only valid transactions leaks it")
	}
	g.EndVersionedTx(peer)
	g.EndVersionedTx(tx)
	if tx.Valid() {
		t.Fatal("the transaction is still valid after EndVersionedTx")
	}
	cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := pg.Close(cctx); err != nil {
		t.Fatalf("Close after every transaction ended: %v", err)
	}
}

func TestCloseWithoutDeadlineIsBounded(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pg, err := paged.OpenInMemory(ctx, paged.Config[int, int64]{Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec()},
		&paged.Options{PageCacheBytes: 4 << 20, Streams: 4})
	if err != nil {
		t.Fatal(err)
	}
	paged.SetCloseQuiesceWaitForTest(pg.Components(), 200*time.Millisecond)
	tx, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := tx.MergeNode(ctx, 1); err != nil {
		t.Fatal(err)
	}
	// tx is never ended.
	done := make(chan error, 1)
	go func() { done <- pg.Close(context.Background()) }()
	select {
	case err := <-done:
		if !errors.Is(err, paged.ErrTransactionsRemain) {
			t.Fatalf("Close with a transaction left open = %v, want ErrTransactionsRemain", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Close without a deadline blocked on a transaction that never ends")
	}
}
