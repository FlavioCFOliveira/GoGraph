package paged

// Regression test of the start order of the background services (rmp #3972): the
// rollback of a recovery loser may link undo pages, so purge must have read the undo
// streams and counted their pages before the rollback pool starts.

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestStartCountsUndoOfLosers crashes a store with a transaction whose rollback links
// undo pages, and opens it. The test lets the rollback end before the next service
// starts. Once purge has freed the history, no page may stay counted as live.
func TestStartCountsUndoOfLosers(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	s := newReopenStore(t)
	g := s.create(ctx, t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	_, err := g.CreateIndex(ctx, IndexSpec{Name: "p", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: 2})
	must(err)
	// 24 nodes with an index key of about 900 bytes: their re-check records fill more
	// than two undo pages.
	ids := make([]uint64, 24)
	must(g.Update(ctx, func(tx *Tx[int, int64]) (err error) {
		for i := range ids {
			if ids[i], err = tx.CreateNode(ctx, []string{"L"}, []Property{{Key: "p", Value: value.StringValue(strings.Repeat("v", 900))}}); err != nil {
				return err
			}
		}
		return nil
	}))
	hold := g.BeginRead() // purge keeps the entries of the labels removed next
	must(g.Update(ctx, func(tx *Tx[int, int64]) error {
		for _, id := range ids {
			if _, err := tx.RemoveLabel(ctx, id, "L"); err != nil {
				return err
			}
		}
		return nil
	}))
	loser, err := g.Begin(ctx)
	must(err)
	for _, id := range ids {
		_, err := loser.AddLabel(ctx, id, "L")
		must(err)
	}
	must(g.c.WAL.Sync())
	img := *s
	img.dir = t.TempDir()
	must(os.CopyFS(img.dir, os.DirFS(s.dir)))
	must(loser.Rollback(ctx))
	g.EndRead(hold)
	must(g.Close(ctx))

	c := img.assemble(ctx, t)
	wait := func(what string, done func() bool) {
		t.Helper()
		for deadline := time.Now().Add(30 * time.Second); !done(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s did not end: %+v, %+v", what, c.Rollback.Stats(), c.Purger.Stats())
			}
		}
	}
	linked := uint64(0)
	c.onStart = func(service string) {
		if service != "rollback pool" {
			return
		}
		wait("the rollback of the loser", func() bool { return c.Status.Stats().StreamsHeld == 0 })
		linked = c.Undo.Stats().PagesInitialised
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	if linked == 0 {
		t.Fatal("the rollback linked no undo page: the test proves nothing")
	}
	first := c.Purger.Stats().Passes
	wait("purge", func() bool { c.Purger.Notify(); p := c.Purger.Stats(); return p.History == 0 && p.Passes > first+2 })
	if n := c.Undo.LiveUndoBytes(); n != 0 {
		t.Errorf("%d bytes of undo stay counted as live, %d pages linked by the rollback", n, linked)
	}
	must(c.Close(ctx))
}
