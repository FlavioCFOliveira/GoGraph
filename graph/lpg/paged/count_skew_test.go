package paged_test

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// Regression tests of the count-store write skew (sprint 382 task 3484,
// FINDING 5432, decision D593): a D or T counter delta computed from labels or
// adjacency another transaction changes concurrently made the counter fold
// negative and the store refuse its final checkpoint as corrupt. Each test
// runs the skewed interleaving with two explicit transactions, requires one of
// them to be refused with a serialization conflict, then retracts what the
// survivor counted and requires Close (whose final checkpoint folds every
// counter) to succeed.

// openSkewGraph opens an in-memory store; the caller closes it.
func openSkewGraph(t *testing.T) *paged.Graph[int, float64] {
	t.Helper()
	cfg := paged.Config[int, float64]{Codec: txn.NewIntCodec(), Weightless: true}
	g, err := paged.OpenInMemory(context.Background(), cfg, &paged.Options{PageCacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// commitPair commits t1 then t2 and requires exactly one of them to be refused
// with a serialization conflict.
func commitPair(t *testing.T, t1, t2 *paged.Tx[int, float64]) {
	t.Helper()
	ctx := context.Background()
	err1 := t1.Commit(ctx)
	err2 := t2.Commit(ctx)
	ok1, ok2 := err1 == nil, err2 == nil
	if ok1 == ok2 {
		t.Fatalf("commits: %v, %v; want exactly one refused", err1, err2)
	}
	for _, err := range []error{err1, err2} {
		if err != nil && !errors.Is(err, mvcc.ErrSerializationConflict) {
			t.Fatalf("refused with %v, want a serialization conflict", err)
		}
	}
}

// TestCountSkew_ConcurrentEndpointRelabel: two transactions label the two
// endpoints of one relationship; each computes T(L, R, ·) from the other
// endpoint's labels as its snapshot sees them.
func TestCountSkew_ConcurrentEndpointRelabel(t *testing.T) {
	ctx := context.Background()
	g := openSkewGraph(t)
	var a, b uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		var err error
		if a, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		if b, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		_, err = tx.CreateRel(ctx, a, b, "R", 0, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	t1, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t2, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := t1.AddLabel(ctx, a, "L"); err != nil {
		t.Fatal(err)
	}
	if _, err := t2.AddLabel(ctx, b, "L"); err != nil {
		t.Fatal(err)
	}
	commitPair(t, t1, t2)
	for _, n := range []uint64{a, b} {
		if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			_, err := tx.RemoveLabel(ctx, n, "L")
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestCountSkew_DenseInsertVsRelabel: a relationship inserted at a dense node
// (which does not claim the node header) while another transaction labels
// that node: the insert computes D(·, R, OUT) from the old labels, the relabel
// moves only the relationships its snapshot sees.
func TestCountSkew_DenseInsertVsRelabel(t *testing.T) {
	ctx := context.Background()
	g := openSkewGraph(t)
	const fanout = 600 // well past the inline adjacency budget: the hub is dense
	var hub, last uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		var err error
		if hub, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		for range fanout {
			n, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			if _, err := tx.CreateRel(ctx, hub, n, "R", 0, nil); err != nil {
				return err
			}
			last = n
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t1, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t2, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := t2.CreateRel(ctx, hub, last, "R", 0, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := t1.AddLabel(ctx, hub, "L"); err != nil && !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatal(err)
	}
	commitPair(t, t1, t2)
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.RemoveLabel(ctx, hub, "L")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
