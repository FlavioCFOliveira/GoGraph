package paged_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// dirtyPages leaves changed pages in the cache of g.
func dirtyPages(t *testing.T, g *paged.Graph[int, int64]) {
	t.Helper()
	ctx := t.Context()
	if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		for range 2000 {
			if _, err := tx.CreateNode(ctx, []string{"L"}, nil); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// TestCloseOfAnInMemoryStoreWritesNoPage: its files are deleted, so a final checkpoint would
// write for nothing, for many seconds on a busy disk.
func TestCloseOfAnInMemoryStoreWritesNoPage(t *testing.T) {
	testfw.Begin(t)
	g, err := paged.OpenInMemory(t.Context(), intConfig(), smallPaged())
	if err != nil {
		t.Fatal(err)
	}
	dirtyPages(t, g)
	c := g.Components()
	before := c.Checkpoint.Stats()
	if err := g.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if after := c.Checkpoint.Stats(); after.PagesFlushed != before.PagesFlushed || after.Checkpoints != before.Checkpoints {
		t.Errorf("the close ran a checkpoint: %+v, before it %+v", after, before)
	}
}

// TestCheckpointEndsWithItsContext: a checkpoint whose context has ended writes no page.
func TestCheckpointEndsWithItsContext(t *testing.T) {
	testfw.Begin(t)
	opts := smallPaged()
	opts.NoSync = true
	o, err := store.OpenPagedCtx(t.Context(), filepath.Join(t.TempDir(), "db"), intStoreOptions(), opts)
	if err != nil {
		t.Fatal(err)
	}
	dirtyPages(t, o.Paged())
	cp := o.Paged().Components().Checkpoint
	before := cp.Stats().PagesFlushed
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	if err := cp.RunOnce(ended); !errors.Is(err, context.Canceled) {
		t.Errorf("RunOnce = %v, want the end of its context", err)
	}
	if n := cp.Stats().PagesFlushed - before; n != 0 {
		t.Errorf("%d pages were written after the context had ended", n)
	}
	if err := cp.RunOnce(t.Context()); err != nil || cp.Stats().PagesFlushed == before {
		t.Errorf("RunOnce = %v with %d pages, want the changed ones written", err, cp.Stats().PagesFlushed-before)
	}
	if err := o.CloseCtx(t.Context()); err != nil {
		t.Fatal(err)
	}
}
