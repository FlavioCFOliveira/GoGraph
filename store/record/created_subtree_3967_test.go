package record_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestCreatedSubtreeWithoutEntry is the regression test of rmp #3967. A
// transaction creates the dense sub-tree of a node and ends before it logs the
// first entry: its context ends, or the process crashes. No dense undo record
// names the node then, so purge did not look at the sub-tree, and its page
// stayed for good. The sub-tree is created when the relationships of a node
// move there, and again for a dense node whose empty sub-tree purge dropped;
// the node may be either end of the relationship.
func TestCreatedSubtreeWithoutEntry(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		emptied, incoming, crash bool
	}{
		{"move, context ends", false, false, false},
		{"move, crash", false, true, true},
		{"emptied node, context ends", true, true, false},
		{"emptied node, crash", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			root := t.TempDir()
			src, img := filepath.Join(root, "src"), filepath.Join(root, "img")
			g := openDense3961(t, src)
			hub := newNode3965(ctx, t, g)
			n := threshold(g) + 1
			if tc.emptied {
				emptyDense3967(ctx, t, g, hub, n)
				n = 1
			}
			if _, subtrees := denseUse3965(ctx, t, g); subtrees != 0 {
				t.Fatal("the node has a sub-tree before the transaction")
			}

			tctx, cancel := context.WithCancel(ctx)
			defer cancel()
			created := false
			dense := g.Components().Dense
			record.SetOnCreateSubtree(dense, func(node uint64) {
				if node != hub || created {
					return
				}
				created = true
				if tc.crash {
					must3940(t, g.Components().WAL.Sync())
					must3940(t, os.CopyFS(img, os.DirFS(src)))
				}
				cancel()
			})
			defer record.SetOnCreateSubtree(dense, nil)
			tx, err := g.Begin(ctx)
			must3940(t, err)
			endAtCleanup3965(t, tx)
			for i := 0; i < n && err == nil; i++ {
				var other uint64
				if other, err = tx.CreateNode(ctx, nil, nil); err != nil {
					break
				}
				from, to := hub, other
				if tc.incoming {
					from, to = other, hub
				}
				_, err = tx.CreateRel(tctx, from, to, paged.DefaultRelType, 1, nil)
			}
			if !created || !errors.Is(err, context.Canceled) {
				t.Fatalf("sub-tree created %v, error %v: the case is not exercised", created, err)
			}
			if !hasSubtree(ctx, t, g, hub) {
				t.Fatal("the sub-tree is gone before the rollback: the case is not exercised")
			}
			must3940(t, tx.Rollback(ctx))
			if tc.crash {
				g = openDense3961(t, img)
				if n := g.Components().Rollback.Stats().Losers; n != 1 {
					t.Fatalf("recovery rolls back %d transactions, want 1", n)
				}
				await3961(t, g, "the rollback by recovery", func() bool { return g.Components().Rollback.Stats().Completed == 1 })
			}
			checkNoSubtree3965(ctx, t, g)
		})
	}
}

// emptyDense3967 gives hub n relationships, which move to a sub-tree, and
// deletes them; purge drops the sub-tree.
func emptyDense3967(ctx context.Context, t *testing.T, g *graph3940, hub uint64, n int) {
	t.Helper()
	var rels []uint64
	commit3940(ctx, t, g, func(tx *tx3940) error {
		for range n {
			m, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			r, err := tx.CreateRel(ctx, m, hub, paged.DefaultRelType, 1, nil)
			if err != nil {
				return err
			}
			rels = append(rels, r)
		}
		return nil
	})
	if !hasSubtree(ctx, t, g, hub) {
		t.Fatal("the node did not become dense")
	}
	commit3940(ctx, t, g, func(tx *tx3940) error {
		for _, r := range rels {
			if err := tx.DeleteRel(ctx, r); err != nil {
				return err
			}
		}
		return nil
	})
	settle3965(ctx, t, g)
}
