package undo_test

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestPurge_LeftoverPagesRefuseWritesForAMoment: purge frees 64 pages of a large transaction in
// a pass, so pages are left when no history is. A store whose UndoSpaceLimit is smaller than them
// refuses a write that does not wait long enough. Purge goes on without a commit or a wake-up,
// until all of them are free and the store takes writes again (rmp #4057).
func TestPurge_LeftoverPagesRefuseWritesForAMoment(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := ffNewStore(t, 4057)
	g, _ := ffOpen(t, d, ffHoldAll)
	const pages = 3*64 + 10
	create := func(g *ffGraph, n int) error {
		return g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			for range n {
				if _, err := tx.CreateNode(ctx, nil, nil); err != nil {
					return err
				}
			}
			return nil
		})
	}
	if err := create(g, pages*226); err != nil { // 226 creations fill a page
		t.Fatal(err)
	}
	ffCloseClean(t, g)

	var hold atomic.Bool
	hold.Store(true)
	o := ffPagedOptions(d, ffOptions())
	o.UndoSpaceLimit, o.MaxTxUndoBytes = pagefile.PageSize, pagefile.PageSize
	c, err := paged.Assemble(ctx, ffDir, o)
	if err != nil {
		t.Fatal(err)
	}
	undo.SetPurgeHoldFrees(c.Purger, func(int) bool { return hold.Load() })
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if g, err = paged.New[string, float64](c, ffConfig()); err != nil {
		t.Fatal(err)
	}
	dfAwait(t, g, "the purge of the transaction", func() bool { return c.Purger.Stats().History == 0 })
	held := c.Undo.LiveUndoBytes()
	if err := create(g, 1); !errors.Is(err, undo.ErrUndoSpace) || held < 2*64*pagefile.PageSize {
		t.Fatalf("a write beside %d bytes of leftover undo: %v; want %v", held, err, undo.ErrUndoSpace)
	}
	before := c.Purger.Stats()
	hold.Store(false)
	dfAwait(t, g, "the leftover pages, without a write", func() bool { return c.Undo.LiveUndoBytes() == 0 })
	after := c.Purger.Stats()
	t.Logf("%d bytes left; %d pages freed in %d passes", held, after.PagesFreed-before.PagesFreed, after.Passes-before.Passes)
	if err := create(g, 1); err != nil {
		t.Fatalf("a write after the leftover pages are free: %v; %+v", err, c.Undo.SpaceStats())
	}
	ffCloseClean(t, g)
}
