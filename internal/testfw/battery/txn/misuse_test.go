package txn_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	stxn "github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// pagedUse is one use of a paged.Tx after it ended.
type pagedUse struct {
	name string
	do   func(ctx context.Context, tx *txT, id uint64) error
}

func pagedUses() []pagedUse {
	return []pagedUse{
		{"Commit", func(ctx context.Context, tx *txT, _ uint64) error { return tx.Commit(ctx) }},
		{"CommitTS", func(ctx context.Context, tx *txT, _ uint64) error { _, err := tx.CommitTS(ctx); return err }},
		{"Rollback", func(ctx context.Context, tx *txT, _ uint64) error { return tx.Rollback(ctx) }},
		{"CreateNode", func(ctx context.Context, tx *txT, _ uint64) error {
			_, err := tx.CreateNode(ctx, []string{"M"}, nil)
			return err
		}},
		{"CreateKeyedNode", func(ctx context.Context, tx *txT, _ uint64) error {
			_, _, err := tx.CreateKeyedNode(ctx, "misuse", nil, nil)
			return err
		}},
		{"SetNodeProperty", func(ctx context.Context, tx *txT, id uint64) error {
			return tx.SetNodeProperty(ctx, id, "p", value.Int64Value(1))
		}},
		{"RemoveNodeProperty", func(ctx context.Context, tx *txT, id uint64) error {
			_, err := tx.RemoveNodeProperty(ctx, id, "p")
			return err
		}},
		{"AddLabel", func(ctx context.Context, tx *txT, id uint64) error { _, err := tx.AddLabel(ctx, id, "L"); return err }},
		{"RemoveLabel", func(ctx context.Context, tx *txT, id uint64) error {
			_, err := tx.RemoveLabel(ctx, id, "L")
			return err
		}},
		{"CreateRel", func(ctx context.Context, tx *txT, id uint64) error {
			_, err := tx.CreateRel(ctx, id, id, "R", 1, nil)
			return err
		}},
		{"DeleteNode", func(ctx context.Context, tx *txT, id uint64) error { return tx.DeleteNode(ctx, id) }},
		{"DetachDeleteNode", func(ctx context.Context, tx *txT, id uint64) error { return tx.DetachDeleteNode(ctx, id) }},
		{"MergeNode", func(ctx context.Context, tx *txT, _ uint64) error {
			_, _, err := tx.MergeNode(ctx, "misuse")
			return err
		}},
	}
}

// txnUse is one use of a store/txn Tx after it ended.
type txnUse struct {
	name string
	do   func(tx *stxn.Tx[string, int64]) error
}

func txnUses() []txnUse {
	return []txnUse{
		{"Commit", func(tx *stxn.Tx[string, int64]) error { return tx.Commit() }},
		{"Rollback", func(tx *stxn.Tx[string, int64]) error { return tx.Rollback() }},
		{"AddNode", func(tx *stxn.Tx[string, int64]) error { return tx.AddNode("misuse") }},
		{"RemoveNode", func(tx *stxn.Tx[string, int64]) error { return tx.RemoveNode("misuse") }},
		{"SetNodeProperty", func(tx *stxn.Tx[string, int64]) error {
			return tx.SetNodeProperty("misuse", "p", value.Int64Value(1))
		}},
		{"SetNodeLabel", func(tx *stxn.Tx[string, int64]) error { return tx.SetNodeLabel("misuse", "L") }},
		{"AddEdge", func(tx *stxn.Tx[string, int64]) error { return tx.AddEdge("misuse", "misuse", 1) }},
	}
}

// TestMisuse: every operation of an ended transaction — after Commit, after
// Rollback, a second Commit — returns paged.ErrTxDone (graph/lpg/paged) or
// txn.ErrTxFinished (store/txn), never panics and changes nothing; a read
// through an ended snapshot's view returns graph.ErrViewClosed.
func TestMisuse(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	s := storetest.Open[string, int64](t, env)
	g := s.Graph()
	var id uint64
	if err := g.Update(ctx, func(tx *txT) error {
		var err error
		id, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "p", Value: value.Int64Value(0)}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ends := []struct {
		name  string
		write bool
		end   func(ctx context.Context, tx *txT) error
	}{
		{"committed after a write", true, func(ctx context.Context, tx *txT) error { return tx.Commit(ctx) }},
		{"committed read-only", false, func(ctx context.Context, tx *txT) error { return tx.Commit(ctx) }},
		{"rolled back after a write", true, func(ctx context.Context, tx *txT) error { return tx.Rollback(ctx) }},
		{"rolled back read-only", false, func(ctx context.Context, tx *txT) error { return tx.Rollback(ctx) }},
	}
	for _, e := range ends {
		for _, u := range pagedUses() {
			t.Run(fmt.Sprintf("paged/%s/%s", e.name, u.name), func(t *testing.T) {
				testfw.Begin(t)
				tx, err := g.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if e.write {
					if err := tx.SetNodeProperty(ctx, id, "p", value.Int64Value(7)); err != nil {
						t.Fatal(errors.Join(err, tx.Rollback(ctx)))
					}
				}
				if err := e.end(ctx, tx); err != nil {
					t.Fatalf("ending the transaction: %v", err)
				}
				before := fingerprint(ctx, t, g)
				err = noPanic(u.name, func() error { return u.do(ctx, tx, id) })
				if !errors.Is(err, paged.ErrTxDone) {
					t.Fatalf("%s on a transaction %s = %v, want paged.ErrTxDone", u.name, e.name, err)
				}
				if after := fingerprint(ctx, t, g); after != before {
					t.Fatalf("%s on a transaction %s changed the store", u.name, e.name)
				}
			})
		}
	}

	ts, err := storeTxn(s)
	if err != nil {
		t.Fatal(err)
	}
	for _, end := range []string{"Commit", "Rollback"} {
		for _, u := range txnUses() {
			t.Run(fmt.Sprintf("txn/%s/%s", end, u.name), func(t *testing.T) {
				testfw.Begin(t)
				tx, err := ts.BeginCtx(ctx)
				if err != nil {
					t.Fatal(err)
				}
				if err := tx.AddNode(fmt.Sprintf("m-%s-%s", end, u.name)); err != nil {
					t.Fatal(err)
				}
				if end == "Commit" {
					err = tx.CommitCtx(ctx)
				} else {
					err = tx.Rollback()
				}
				if err != nil {
					t.Fatalf("%s: %v", end, err)
				}
				before := fingerprint(ctx, t, g)
				err = noPanic(u.name, func() error { return u.do(tx) })
				if !errors.Is(err, stxn.ErrTxFinished) {
					t.Fatalf("%s after %s = %v, want txn.ErrTxFinished", u.name, end, err)
				}
				if after := fingerprint(ctx, t, g); after != before {
					t.Fatalf("%s after %s changed the store", u.name, end)
				}
			})
		}
	}

	t.Run("ended snapshot", func(t *testing.T) {
		testfw.Begin(t)
		snap := g.BeginRead()
		v := snapView(t, g, snap)
		g.EndRead(snap)
		g.EndRead(snap) // a second EndRead releases nothing
		err := noPanic("NodePropertyOf", func() error {
			_, _, err := v.NodePropertyOf(ctx, graph.NodeID(id), "p")
			return err
		})
		if !errors.Is(err, graph.ErrViewClosed) {
			t.Fatalf("read through an ended snapshot = %v, want graph.ErrViewClosed", err)
		}
	})
	closeStore(ctx, t, s)
}

// storeTxn returns the transactional store of s's open incarnation.
func storeTxn(s *storetest.Store[string, int64]) (*stxn.Store[string, int64], error) {
	o := s.Opened()
	if o == nil {
		return nil, errors.New("the store is not open")
	}
	return o.Store(), nil
}
