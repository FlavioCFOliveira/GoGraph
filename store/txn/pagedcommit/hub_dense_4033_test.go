package pagedcommit_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// TestHubThatBecameDense_4033: a write to a hub in a transaction that began before the hub's
// relationships moved to the dense tree is a serialization conflict: a new relationship,
// a deleted one and the delete of the hub.
func TestHubThatBecameDense_4033(t *testing.T) {
	t.Parallel()
	for name, write := range map[string]func(ctx context.Context, tx *paged.Tx[string, int64], hub, rel uint64) error{
		"create": func(ctx context.Context, tx *paged.Tx[string, int64], hub, _ uint64) error {
			return addInbound(ctx, tx, hub, "own", 1)
		},
		"delete": func(ctx context.Context, tx *paged.Tx[string, int64], _, rel uint64) error {
			return tx.DeleteRel(ctx, rel)
		},
		"delete the hub": func(ctx context.Context, tx *paged.Tx[string, int64], hub, _ uint64) error {
			return tx.DetachDeleteNode(ctx, hub)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			g := openEnv(t).g
			var hub, rel uint64
			if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) (err error) {
				if hub, _, err = tx.MergeNode(ctx, "hub"); err != nil {
					return err
				}
				if rel, err = tx.CreateRel(ctx, hub, hub, paged.DefaultRelType, 1, nil); err != nil {
					return err
				}
				return addInbound(ctx, tx, hub, "s", 100)
			}); err != nil {
				t.Fatal(err)
			}
			tx, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // the transaction is refused
			if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error { return addInbound(ctx, tx, hub, "m", 200) }); err != nil {
				t.Fatal(err)
			}
			if err := write(ctx, tx, hub, rel); !errors.Is(err, mvcc.ErrSerializationConflict) {
				t.Errorf("error %v, want a serialization conflict", err)
			}
			if err := tx.Commit(ctx); err == nil {
				t.Error("the transaction committed")
			}
		})
	}
}

// TestStoreTransactionsGrowAHub_4033: transactions of store/txn, whose operations each read
// at a snapshot of their own, add relationships to one hub while it moves to the dense
// tree. None is lost, and none is refused for the move.
func TestStoreTransactionsGrowAHub_4033(t *testing.T) {
	t.Parallel()
	const writers, commits, each = 4, 5, 20 // the hub passes the limit about half way
	e := openEnv(t)
	seed := e.s.Begin()
	if err := errors.Join(seed.AddNode("hub"), seed.Commit()); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var refused atomic.Int64
	for w := range writers {
		wg.Go(func() {
			for c := range commits {
				for {
					tx := e.s.Begin()
					var err error
					for i := range each {
						src := fmt.Sprintf("n-%d-%d-%d", w, c, i)
						err = errors.Join(err, tx.AddNode(src), tx.AddEdge(src, "hub", 1))
					}
					if err = errors.Join(err, tx.Commit()); err == nil {
						break
					}
					if !errors.Is(err, mvcc.ErrSerializationConflict) {
						t.Errorf("writer %d: %v", w, err)
						return
					}
					refused.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if st := readState(t, e.g); st.rels != writers*commits*each {
		t.Errorf("relationships = %d, want %d", st.rels, writers*commits*each)
	}
	t.Logf("%d commits refused and run again", refused.Load())
}
