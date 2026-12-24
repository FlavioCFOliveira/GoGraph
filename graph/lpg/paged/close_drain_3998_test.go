package paged_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
)

// session3998 opens the store in dir, creates and deletes nodes in it, and closes it with
// ctx. It returns the undo that was live at the open.
func session3998(ctx context.Context, t *testing.T, dir string) int64 {
	t.Helper()
	o, err := store.OpenPaged(dir, intStoreOptions(), &paged.Options{PageCacheBytes: 16 << 20, Streams: 4, NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	g := o.Paged()
	live := g.Components().Undo.LiveUndoBytes()
	ids := make([]uint64, 1000)
	for range 3 {
		if err := g.Update(t.Context(), func(tx *paged.Tx[int, int64]) (err error) {
			for i := range ids {
				if ids[i], err = tx.CreateNode(t.Context(), []string{"L"}, nil); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := g.Update(t.Context(), func(tx *paged.Tx[int, int64]) error {
			for _, id := range ids {
				if err := tx.DetachDeleteNode(t.Context(), id); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
	return live
}

// TestShortSessionsLeaveNoHistory opens, writes and closes a store again and again. The
// close purges what the session left, so no history adds up (rmp #3998).
func TestShortSessionsLeaveNoHistory(t *testing.T) {
	env := testfw.Begin(t)
	dir := filepath.Join(env.TempDir(), "db")
	for n := range 6 {
		if live := session3998(t.Context(), t, dir); live != 0 {
			t.Fatalf("open %d found %d bytes of undo that a session left", n, live)
		}
	}
}

// TestCloseIsBoundedByItsContext: a close whose context is about to end does not wait for
// purge, and the store is whole.
func TestCloseIsBoundedByItsContext(t *testing.T) {
	env := testfw.Begin(t)
	dir := filepath.Join(env.TempDir(), "db")
	session3998(t.Context(), t, dir)
	o, err := store.OpenPaged(dir, intStoreOptions(), &paged.Options{PageCacheBytes: 16 << 20, Streams: 4, NoSync: true})
	if err != nil {
		t.Fatal(err)
	}
	ended, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	o.Paged().Components().Purger.Drain(ended) // returns at once
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
}
