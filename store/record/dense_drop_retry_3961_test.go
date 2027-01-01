package record_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestDenseDropAfterInterruptedPurge is the regression test of rmp #3961. Purge
// of a deleted relationship removes its dense entries and drops a sub-tree left
// empty. When it stops in between, it purges the same record again; the entry
// is then gone, and purge did not come to the drop any more: the empty sub-tree
// stayed for good.
//
// The test holds the space-map page of dense.bin, which only the drop needs,
// until purge has removed the last entry. Then purge goes on in the same open,
// or it is cancelled and a copy of the store is opened, as after a crash.
func TestDenseDropAfterInterruptedPurge(t *testing.T) {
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
			hub := emptiedHub3961(ctx, t, g, func(removed func() bool) {
				c := g.Components()
				f, err := c.Pager.LatchExclusive(ctx, pagefile.FileKindDense, pagefile.SpaceMapPageOf(0))
				must3940(t, err)
				defer c.Frames.ExclusiveRelease(f)
				busy := c.Purger.Stats().Busy
				await3961(t, g, "purge to remove the last entry and fail to drop the sub-tree", func() bool {
					return removed() && c.Purger.Stats().Busy > busy
				})
				if tc.reopen {
					c.Purger.Close()
				}
			})
			if tc.reopen {
				if !hasSubtree(ctx, t, g, hub) {
					t.Fatal("the sub-tree was dropped before the copy: the case is not exercised")
				}
				must3940(t, g.Components().WAL.Sync())
				img := filepath.Join(root, "img")
				must3940(t, os.CopyFS(img, os.DirFS(src)))
				g = openDense3961(t, img)
			}
			// A later commit that purge passes shows that purge is done with
			// the delete.
			ts := commit3940(ctx, t, g, func(tx *tx3940) error {
				_, err := tx.CreateNode(ctx, nil, nil)
				return err
			})
			await3961(t, g, "purge to pass the delete", func() bool { return g.Components().Purger.PurgedThrough() >= ts })
			if hasSubtree(ctx, t, g, hub) {
				t.Error("the empty sub-tree is still there after purge passed the delete")
			}
		})
	}
}

// openDense3961 opens the store in dir and closes it with t.
func openDense3961(t *testing.T, dir string) *graph3940 {
	t.Helper()
	o, err := store.OpenPagedCtx(t.Context(), dir, store.Options[int, float64]{Codec: txn.NewIntCodec(), WeightCodec: fixedFloat{}},
		&paged.Options{NoSync: true, PageCacheBytes: 8 << 20})
	must3940(t, err)
	t.Cleanup(func() { must3940(t, o.CloseCtx(context.Background())) })
	return o.Paged()
}

// emptiedHub3961 creates a node with a dense sub-tree, deletes all its
// relationships in one transaction and runs purging while purge removes the
// entries; removed reports that no entry is left. It returns the node's id.
func emptiedHub3961(ctx context.Context, t *testing.T, g *graph3940, purging func(removed func() bool)) uint64 {
	t.Helper()
	var hub uint64
	var rels []uint64
	commit3940(ctx, t, g, func(tx *tx3940) (err error) {
		if hub, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		for range 2 * threshold(g) {
			n, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			r, err := tx.CreateRel(ctx, hub, n, paged.DefaultRelType, 1, nil)
			if err != nil {
				return err
			}
			rels = append(rels, r)
		}
		return nil
	})
	if !hasSubtree(ctx, t, g, hub) {
		t.Fatal("the node has no dense sub-tree")
	}
	hold := g.BeginRead() // purge waits until the page is held
	commit3940(ctx, t, g, func(tx *tx3940) error {
		for _, r := range rels {
			if err := tx.DeleteRel(ctx, r); err != nil {
				return err
			}
		}
		return nil
	})
	purging(func() bool {
		if hold != nil {
			g.EndRead(hold)
			hold = nil
		}
		tree := g.Components().Forest.Subtree(hub)
		cur := tree.Seek(ctx, nil, nil)
		defer cur.Close()
		return !cur.Next() && cur.Err() == nil
	})
	return hub
}

// await3961 waits until cond holds, waking purge.
func await3961(t *testing.T, g *graph3940, what string, cond func() bool) {
	t.Helper()
	p := g.Components().Purger
	for end := time.Now().Add(20 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if err := p.Err(); err != nil || time.Now().After(end) {
			t.Fatalf("waiting for %s: purge error %v", what, err)
		}
		p.Notify()
	}
}
