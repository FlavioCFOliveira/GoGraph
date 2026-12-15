package paged_test

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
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

// openDenseHub creates a hub labelled H with a dense R group; it returns the
// hub and its last neighbour.
func openDenseHub(t *testing.T, g *paged.Graph[int, float64]) (hub, last uint64) {
	t.Helper()
	ctx := context.Background()
	const fanout = 600 // well past the inline adjacency budget: the hub is dense
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		var err error
		if hub, err = tx.CreateNode(ctx, []string{"H"}, nil); err != nil {
			return err
		}
		for range fanout {
			if last, err = tx.CreateNode(ctx, nil, nil); err != nil {
				return err
			}
			if _, err := tx.CreateRel(ctx, hub, last, "R", 0, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return hub, last
}

// TestCountSkew_DenseInsertVsHubPropertyWrite: a property write on a dense hub
// in flight while a relationship is inserted at it is no conflict (the insert
// does not claim the hub, D19): both commit, and the counters stay exact.
func TestCountSkew_DenseInsertVsHubPropertyWrite(t *testing.T) {
	ctx := context.Background()
	g := openSkewGraph(t)
	hub, last := openDenseHub(t, g)
	t1, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t2, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := t1.CreateRel(ctx, hub, last, "R", 0, nil); err != nil {
		t.Fatal(err)
	}
	if err := t2.SetNodeProperty(ctx, hub, "p", lpg.Int64Value(1)); err != nil {
		t.Fatalf("hub property write while a dense insert is in flight: %v", err)
	}
	if err := t1.Commit(ctx); err != nil {
		t.Fatalf("dense insert commit over an in-flight hub property write: %v", err)
	}
	if err := t2.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.RemoveLabel(ctx, hub, "H")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestCountSkew_DenseInsertVsRevertingRelabel: the insert computes D(H, R, OUT)
// from the hub's labels at its snapshot ({H}); a relabel to {H, L} commits
// after that snapshot, and a writer in flight reverts the hub to {H}. The
// in-flight version carries the recorded labels, but the committed version it
// replaces does not, and a rollback restores it: the insert is refused.
func TestCountSkew_DenseInsertVsRevertingRelabel(t *testing.T) {
	ctx := context.Background()
	g := openSkewGraph(t)
	hub, last := openDenseHub(t, g)
	ins, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.AddLabel(ctx, hub, "L")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rev, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rev.RemoveLabel(ctx, hub, "L"); err != nil {
		t.Fatal(err)
	}
	_, err = ins.CreateRel(ctx, hub, last, "R", 0, nil)
	if err == nil {
		err = ins.Commit(ctx)
	} else if rbErr := ins.Rollback(ctx); rbErr != nil {
		t.Fatal(rbErr)
	}
	if !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("dense insert over a reverting relabel in flight = %v, want a serialization conflict", err)
	}
	if err := rev.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		if _, err := tx.RemoveLabel(ctx, hub, "L"); err != nil {
			return err
		}
		_, err := tx.RemoveLabel(ctx, hub, "H")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// beginOrFatal begins an explicit transaction on g.
func beginOrFatal(t *testing.T, g *paged.Graph[int, float64]) *paged.Tx[int, float64] {
	t.Helper()
	tx, err := g.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return tx
}

// TestCountSkew_WithdrawnRevertingRelabel: the commit-time re-check copies
// the hub while a writer reverting a committed relabel is in flight, and the
// writer's rollback ends before the copy's stamp is resolved (ABORTED). The
// copy carries the recorded labels ({H}), but the node now carries the
// restored committed version ({H, L}): the insert's D(H, R, OUT) delta misses
// D(L, R, OUT), so the check must refuse it.
func TestCountSkew_WithdrawnRevertingRelabel(t *testing.T) {
	ctx := context.Background()
	g := openSkewGraph(t)
	hub, last := openDenseHub(t, g)
	ins := beginOrFatal(t, g)
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.AddLabel(ctx, hub, "L")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	rev := beginOrFatal(t, g)
	if _, err := rev.RemoveLabel(ctx, hub, "L"); err != nil {
		t.Fatal(err)
	}
	if _, err := ins.CreateRel(ctx, hub, last, "R", 0, nil); err != nil {
		t.Fatal(err)
	}
	check, err := paged.CountReadCheckForTest(ctx, ins, hub)
	if err != nil {
		t.Fatal(err)
	}
	if err := rev.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := check(); !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("check over a withdrawn version reverting a committed relabel = %v, want a serialization conflict", err)
	}
	if err := ins.Commit(ctx); !errors.Is(err, mvcc.ErrSerializationConflict) {
		t.Fatalf("doomed insert commit = %v, want a serialization conflict", err)
	}
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		if _, err := tx.RemoveLabel(ctx, hub, "L"); err != nil {
			return err
		}
		_, err := tx.RemoveLabel(ctx, hub, "H")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// TestCountSkew_WithdrawnRelabel: as above, but the withdrawn version is an
// uncommitted relabel ({H, L}) over the committed version the insert read
// ({H}). The rollback restored {H}: the insert's delta is exact, so the check
// accepts it and the commit succeeds with the counters exact.
func TestCountSkew_WithdrawnRelabel(t *testing.T) {
	ctx := context.Background()
	g := openSkewGraph(t)
	hub, last := openDenseHub(t, g)
	ins := beginOrFatal(t, g)
	rel := beginOrFatal(t, g)
	if _, err := rel.AddLabel(ctx, hub, "L"); err != nil {
		t.Fatal(err)
	}
	if _, err := ins.CreateRel(ctx, hub, last, "R", 0, nil); err != nil {
		t.Fatal(err)
	}
	check, err := paged.CountReadCheckForTest(ctx, ins, hub)
	if err != nil {
		t.Fatal(err)
	}
	if err := rel.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := check(); err != nil {
		t.Fatalf("check over a withdrawn relabel of the recorded labels = %v, want nil", err)
	}
	if err := ins.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		_, err := tx.RemoveLabel(ctx, hub, "H")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := g.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
