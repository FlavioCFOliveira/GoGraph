package record_test

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// Regression tests of rmp #3965. A transaction that moves the relationships of
// a node to a dense sub-tree creates the sub-tree in a record that rollback
// does not undo. Rollback removes the entries, and purge passed the
// transaction without a look at the sub-tree: its page stayed for good.

// denseUse3965 returns the pages of dense.bin in use and the sub-trees its root
// layer names.
func denseUse3965(ctx context.Context, t *testing.T, g *graph3940) (pages, subtrees int) {
	t.Helper()
	c := g.Components()
	var img [pagefile.PageSize / 8]uint64
	must3940(t, c.Pager.ReadPage(ctx, pagefile.FileKindDense, pagefile.SpaceMapPageOf(0), &img))
	for p := range c.Allocs[pagefile.FileKindDense].Extent() {
		_, _, i, _ := pagefile.SpaceMapLocate(pagefile.FileKindDense, p)
		if w, shift, ok := pagefile.SpaceMapField(i); ok && pagefile.SpaceCodeAt(img[w], shift) != pagefile.SpaceFree {
			pages++
		}
	}
	cur := c.Forest.RootLayer().Seek(ctx, nil, nil)
	defer cur.Close()
	for cur.Next() {
		subtrees++
	}
	must3940(t, cur.Err())
	return pages, subtrees
}

// checkNoSubtree3965 lets purge pass every transaction that has ended and
// checks that dense.bin holds nothing but the root page of its root layer.
func checkNoSubtree3965(ctx context.Context, t *testing.T, g *graph3940) {
	t.Helper()
	settle3965(ctx, t, g)
	if pages, subtrees := denseUse3965(ctx, t, g); pages > 1 || subtrees != 0 {
		t.Errorf("after purge dense.bin holds %d pages and %d sub-trees, want the root layer's page only", pages, subtrees)
	}
}

// settle3965 waits until purge has passed every ended transaction and the page
// reclaimer has freed the pages it was handed.
func settle3965(ctx context.Context, t *testing.T, g *graph3940) {
	t.Helper()
	ts := commit3940(ctx, t, g, func(tx *tx3940) error {
		_, err := tx.CreateNode(ctx, nil, nil)
		return err
	})
	c := g.Components()
	await3961(t, g, "purge to pass the rolled-back transaction", func() bool {
		r := c.Reclaimer.Stats()
		return c.Purger.PurgedThrough() >= ts && c.Purger.Stats().History == 0 && r.Freed == r.Retired
	})
}

// addRels3965 adds n relationships from hub to new nodes.
func addRels3965(ctx context.Context, tx *tx3940, hub uint64, n int) error {
	for range n {
		m, err := tx.CreateNode(ctx, nil, nil)
		if err != nil {
			return err
		}
		if _, err := tx.CreateRel(ctx, hub, m, paged.DefaultRelType, 1, nil); err != nil {
			return err
		}
	}
	return nil
}

// beginMove3965 begins a transaction that moves the relationships of hub to a
// sub-tree; hub 0 stands for a node the transaction creates.
func beginMove3965(ctx context.Context, t *testing.T, g *graph3940, hub uint64) *tx3940 {
	t.Helper()
	tx := begin3940(ctx, t, g, func(tx *tx3940) (err error) {
		if hub == 0 {
			if hub, err = tx.CreateNode(ctx, nil, nil); err != nil {
				return err
			}
		}
		// One relationship more than the move needs: rollback itself drops a
		// sub-tree that the last relationship leaves empty (rmp #3967).
		return addRels3965(ctx, tx, hub, threshold(g)+2)
	})
	endAtCleanup3965(t, tx)
	if !hasSubtree(ctx, t, g, hub) {
		t.Fatal("the transaction moved nothing to a sub-tree: the case is not exercised")
	}
	return tx
}

// endAtCleanup3965 ends tx before the store closes when the test fails early.
func endAtCleanup3965(t *testing.T, tx *tx3940) {
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) }) // ErrTxDone when the test has ended it
}

// newNode3965 commits a node without relationships.
func newNode3965(ctx context.Context, t *testing.T, g *graph3940) (id uint64) {
	t.Helper()
	commit3940(ctx, t, g, func(tx *tx3940) (err error) {
		id, err = tx.CreateNode(ctx, nil, nil)
		return err
	})
	return id
}

// TestRollbackLeavesNoSubtree rolls the move back while the store runs, or by
// the recovery of a copy taken while the transaction is open, as after a crash.
func TestRollbackLeavesNoSubtree(t *testing.T) {
	for _, tc := range []struct {
		name           string
		newNode, crash bool
	}{
		{"existing node", false, false},
		{"new node", true, false},
		{"existing node, crash", false, true},
		{"new node, crash", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			root := t.TempDir()
			src := filepath.Join(root, "src")
			g := openDense3961(t, src)
			hub := newNode3965(ctx, t, g)
			if tc.newNode {
				hub = 0
			}
			tx := beginMove3965(ctx, t, g, hub)
			img := filepath.Join(root, "img")
			if tc.crash {
				must3940(t, g.Components().WAL.Sync())
				must3940(t, os.CopyFS(img, os.DirFS(src)))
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

// TestRollbackSubtreeAfterInterruptedPurge stops purge at the drop, whose
// space-map page the test holds. Purge then goes on in the same open, or it is
// cancelled and a copy of the store is opened.
func TestRollbackSubtreeAfterInterruptedPurge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reopen bool
	}{
		{"busy page", false},
		{"cancelled, then reopened", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			root := t.TempDir()
			src := filepath.Join(root, "src")
			g := openDense3961(t, src)
			c := g.Components()
			tx := beginMove3965(ctx, t, g, newNode3965(ctx, t, g))
			f, err := c.Pager.LatchExclusive(ctx, pagefile.FileKindDense, pagefile.SpaceMapPageOf(0))
			must3940(t, err)
			release := sync.OnceFunc(func() { c.Frames.ExclusiveRelease(f) })
			defer release()
			busy := c.Purger.Stats().Busy
			must3940(t, tx.Rollback(ctx))
			await3961(t, g, "purge to fail at the drop", func() bool { return c.Purger.Stats().Busy > busy })
			if tc.reopen {
				c.Purger.Close()
			}
			release()
			if tc.reopen {
				must3940(t, c.WAL.Sync())
				img := filepath.Join(root, "img")
				must3940(t, os.CopyFS(img, os.DirFS(src)))
				g = openDense3961(t, img)
			}
			checkNoSubtree3965(ctx, t, g)
		})
	}
}

// TestRollbackSubtreeDropKeepsNewEntries runs a transaction that adds
// relationships to the node while purge visits the rolled-back move. None may
// be lost: purge drops the sub-tree before the transaction moves its own
// entries there, must keep it afterwards, or meets the move.
func TestRollbackSubtreeDropKeepsNewEntries(t *testing.T) {
	for _, tc := range []struct {
		name          string
		before, after int // relationships added before and after purge may go on, in halves of the threshold
		wait          func(ctx context.Context, t *testing.T, g *graph3940, hub uint64)
	}{
		{"drop before the move", 1, 3, func(ctx context.Context, t *testing.T, g *graph3940, hub uint64) {
			await3961(t, g, "the drop", func() bool { return !hasSubtree(ctx, t, g, hub) })
		}},
		{"visit after the move", 3, 1, func(_ context.Context, t *testing.T, g *graph3940, _ uint64) {
			await3961(t, g, "purge to pass the move", func() bool { return g.Components().Purger.Stats().History == 0 })
		}},
		{"visit during the move", 1, 3, func(context.Context, *testing.T, *graph3940, uint64) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			g := openDense3961(t, filepath.Join(t.TempDir(), "s"))
			hub := newNode3965(ctx, t, g)
			hold := g.BeginRead() // purge does not go on before EndRead
			must3940(t, beginMove3965(ctx, t, g, hub).Rollback(ctx))
			half := threshold(g) / 2
			tx := begin3940(ctx, t, g, func(tx *tx3940) error { return addRels3965(ctx, tx, hub, tc.before*half) })
			endAtCleanup3965(t, tx)
			g.EndRead(hold)
			tc.wait(ctx, t, g, hub)
			must3940(t, addRels3965(ctx, tx, hub, tc.after*half))
			must3940(t, tx.Commit(ctx))
			settle3965(ctx, t, g)
			if got, want := len(denseEntries(ctx, t, g, hub)), (tc.before+tc.after)*half; got != want {
				t.Errorf("the node has %d dense entries, want the %d of the committed transaction", got, want)
			}
		})
	}
}
