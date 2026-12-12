package paged_test

// advance_snapshot_test.go — Tx.AdvanceSnapshot, the statement-level snapshot
// of a bounded transaction (sprint decision D574; tasks 3445, 3428): a commit
// that lands between two statements is read by the next one instead of
// refusing its write, a write still refuses a version committed after the
// statement's snapshot, a carried id of a node deleted meanwhile never gets a
// relationship, and an explicit transaction keeps one snapshot.

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// openKeyed opens an in-memory paged graph keyed by strings.
func openKeyed(t *testing.T) *paged.Graph[string, int64] {
	t.Helper()
	g, err := paged.OpenInMemory[string, int64](t.Context(), paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, smallPaged())
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return g
}

// mergeKeys commits nodes keyed keys and returns their ids.
func mergeKeys(t *testing.T, g *paged.Graph[string, int64], keys ...string) map[string]uint64 {
	t.Helper()
	ids := make(map[string]uint64, len(keys))
	if err := g.Update(t.Context(), func(tx *paged.Tx[string, int64]) error {
		for _, k := range keys {
			id, _, err := tx.MergeNode(t.Context(), k)
			if err != nil {
				return err
			}
			ids[k] = id
		}
		return nil
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	return ids
}

// nodeProp reads property key of the node keyed key in a new transaction.
func nodeProp(t *testing.T, g *paged.Graph[string, int64], key, prop string) (lpg.PropertyValue, bool) {
	t.Helper()
	tx, err := g.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // read-only
	v := tx.View()
	id, ok, err := v.NodeIDOf(t.Context(), key)
	if err != nil || !ok {
		t.Fatalf("NodeIDOf(%s) = %v, %v", key, ok, err)
	}
	pv, ok, err := v.NodePropertyOf(t.Context(), id, prop)
	if err != nil {
		t.Fatal(err)
	}
	return pv, ok
}

// TestAdvanceSnapshot_CommitBetweenStatements: a commit of the hub lands
// after the transaction's first statement. Without AdvanceSnapshot the
// second statement's write of the hub is refused (first committer wins, no
// wait can cure it); with it, the write lands over the commit and keeps it.
func TestAdvanceSnapshot_CommitBetweenStatements(t *testing.T) {
	t.Parallel()
	for _, advance := range []bool{false, true} {
		t.Run(map[bool]string{false: "snapshot kept", true: "snapshot advanced"}[advance], func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			g := openKeyed(t)
			ids := mergeKeys(t, g, "hub")
			attempts := 0
			err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
				attempts++
				if _, _, err := tx.MergeNode(ctx, "k"); err != nil {
					return err
				}
				if attempts == 1 {
					if err := g.Update(ctx, func(o *paged.Tx[string, int64]) error {
						return o.SetNodeProperty(ctx, ids["hub"], "v", lpg.Int64Value(100))
					}); err != nil {
						t.Errorf("the interleaved commit: %v", err)
					}
				}
				if advance {
					moved, err := tx.AdvanceSnapshot()
					if err != nil || !moved {
						t.Errorf("AdvanceSnapshot = %v, %v; want true, nil", moved, err)
					}
				}
				return tx.SetNodeProperty(ctx, ids["hub"], "w", lpg.Int64Value(2))
			})
			if !advance {
				var c *mvcc.Conflict
				if !errors.As(err, &c) || c.ConcurrentWriter() {
					t.Fatalf("Update = %v, want a first-committer-wins conflict", err)
				}
				return
			}
			if err != nil || attempts != 1 {
				t.Fatalf("Update = %v after %d attempts, want success in one", err, attempts)
			}
			for prop, want := range map[string]int64{"v": 100, "w": 2} {
				pv, ok := nodeProp(t, g, "hub", prop)
				if got, _ := pv.Int64(); !ok || got != want {
					t.Fatalf("hub.%s = %v (present %t), want %d: an update was lost", prop, pv, ok, want)
				}
			}
		})
	}
}

// TestAdvanceSnapshot_DeletedNodeGetsNoRelationship: a statement resolves
// node d, another transaction deletes d and commits, the next statement
// advances and creates a relationship to the id it carried. The create must
// be refused and nothing of it committed; the node stays deleted.
func TestAdvanceSnapshot_DeletedNodeGetsNoRelationship(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	g := openKeyed(t)
	ids := mergeKeys(t, g, "k", "d")
	err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		d, ok, err := tx.NodeID(ctx, "d")
		if err != nil || !ok {
			t.Fatalf("NodeID(d) = %v, %v", ok, err)
		}
		if err := g.Update(ctx, func(o *paged.Tx[string, int64]) error { return o.DeleteNode(ctx, ids["d"]) }); err != nil {
			t.Fatalf("the interleaved delete: %v", err)
		}
		if _, err := tx.AdvanceSnapshot(); err != nil {
			return err
		}
		_, err = tx.CreateRel(ctx, ids["k"], d, paged.DefaultRelType, 1, nil)
		return err
	})
	if !errors.Is(err, paged.ErrNodeNotFound) {
		t.Fatalf("Update = %v, want ErrNodeNotFound for the deleted endpoint", err)
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // read-only
	if _, ok, err := tx.NodeID(ctx, "d"); err != nil || ok {
		t.Fatalf("NodeID(d) after the refused create = %v, %v; want absent", ok, err)
	}
	n, err := tx.View().Size(ctx)
	if err != nil || n != 0 {
		t.Fatalf("relationship count = %d, %v; want 0", n, err)
	}
}

// TestAdvanceSnapshot_ExplicitTransactionRefused: an explicit transaction
// keeps one snapshot.
func TestAdvanceSnapshot_ExplicitTransactionRefused(t *testing.T) {
	t.Parallel()
	g := openKeyed(t)
	tx, err := g.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // nothing written
	if moved, err := tx.AdvanceSnapshot(); moved || !errors.Is(err, paged.ErrInvalidConfig) {
		t.Fatalf("AdvanceSnapshot on an explicit transaction = %v, %v; want false, ErrInvalidConfig", moved, err)
	}
}
