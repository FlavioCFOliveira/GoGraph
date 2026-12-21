package undo_test

// purge_idle_floor_test.go — live undo space excludes the page each idle
// stream keeps (sprint 382 task 3532, FINDING 5822, decision D652).
//
// A stream whose transactions are all purged keeps the page its next
// transaction appends to; purge never frees it. Counted live, those pages set
// a floor of one page per stream ever used. Writers spread over more streams
// whenever history is held (each stream's commit-status ring holds 256
// entries), so the floor rose for good: a retention budget below it revoked
// readers with no history left to reclaim, and an UndoSpaceLimit below it
// refused every writer for ever. Live space now excludes those pages; the
// bytes undo.bin holds stay visible as HeldUndoBytes.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

const (
	// ifWrites autocommit writes under a pinned horizon fill the 256-entry
	// commit-status rings of several streams (measured: 9 streams).
	ifWrites = 2000
	// ifMinStreams is the least number of streams the writes must use for
	// the floor (one page per stream) to exceed ifBudgetPages.
	ifMinStreams  = 5
	ifBudgetPages = 4
)

// ifOpen opens the store on d with the default number of streams and, when
// limitPages is positive, UndoSpaceLimit = MaxTxUndoBytes = limitPages pages.
func ifOpen(t *testing.T, d *simdisk.Disk, limitPages int64) *ffGraph {
	t.Helper()
	ctx := t.Context()
	opts := &paged.Options{
		PageCacheBytes:     8 << 20,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
		Label:              "undo-idle-floor",
	}
	if limitPages > 0 {
		opts.UndoSpaceLimit = limitPages * pagefile.PageSize
		opts.MaxTxUndoBytes = limitPages * pagefile.PageSize
	}
	c, err := paged.Assemble(ctx, ffDir, ffPagedOptions(d, opts))
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	g, err := paged.New[string, float64](c, ffConfig())
	if err != nil {
		t.Fatalf("graph: %v", err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), ffWait)
		defer cancel()
		_ = g.Close(cctx) // cleanup after a failure: the failure is the report
	})
	return g
}

// ifStreams returns the streams that hold an undo page.
func ifStreams(t *testing.T, g *ffGraph) int64 {
	t.Helper()
	n := int64(0)
	for _, e := range ffRead(t, g, false).entries {
		if e.TailPage != 0 {
			n++
		}
	}
	return n
}

// TestPurge_IdleStreamsHoldNoLiveUndo spreads autocommit writes over several
// streams under a pinned horizon, releases it and lets purge finish. Every
// stream then holds one page and no history: live undo must be 0, a retention
// budget below the held pages must not be over, and — after a reopen with an
// UndoSpaceLimit below them — a writer must be admitted.
func TestPurge_IdleStreamsHoldNoLiveUndo(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := ffNewStore(t, 35822)
	g := ifOpen(t, d, 0)
	c := g.Components()
	var id uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		var err error
		id, err = tx.CreateNode(ctx, nil, nil)
		return err
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
	snap := g.BeginRead() // a plain reader: holds every later transaction's history
	for i := range ifWrites {
		if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			return tx.SetNodeProperty(ctx, id, "w", lpg.Int64Value(int64(i)))
		}); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	g.EndRead(snap)
	dfAwait(t, g, "the full purge", func() bool {
		c.Purger.Notify()
		st := c.Purger.Stats()
		return st.History == 0 && st.Transactions > ifWrites
	})
	streams := ifStreams(t, g)
	if streams < ifMinStreams {
		t.Fatalf("the writes used %d streams, want at least %d: the floor would not exceed the budget", streams, ifMinStreams)
	}
	if held := c.Undo.HeldUndoBytes(); held != streams*pagefile.PageSize {
		t.Fatalf("held undo %d bytes, want one page for each of the %d streams", held, streams)
	}
	if live := c.Undo.LiveUndoBytes(); live != 0 {
		t.Fatalf("live undo %d bytes with every transaction purged (%d idle streams), want 0", live, streams)
	}
	c.Retention.SetBytes(ifBudgetPages * pagefile.PageSize)
	if st := c.Retention.Stats(); c.Retention.Over() || st.LiveBytes != 0 {
		t.Fatalf("retention over a %d-page budget with no history: live %d bytes", ifBudgetPages, st.LiveBytes)
	}
	c.Retention.SetBytes(0)
	ffCloseClean(t, g)

	// Reopen under a limit below the held pages: the idle pages must not
	// refuse writers.
	g = ifOpen(t, d, ifBudgetPages)
	c = g.Components()
	if held := c.Undo.HeldUndoBytes(); held != streams*pagefile.PageSize {
		t.Fatalf("reopen holds %d undo bytes, want %d pages", held, streams)
	}
	if live := c.Undo.LiveUndoBytes(); live != 0 {
		t.Fatalf("reopen counts %d live undo bytes for %d idle streams, want 0", live, streams)
	}
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		_, err := tx.CreateNode(ctx, nil, []paged.Property{{Key: "gen", Value: lpg.Int64Value(2)}})
		return err
	}); err != nil {
		t.Fatalf("write under a %d-page limit with %d idle pages: %v (space %+v)", ifBudgetPages, streams, err, c.Undo.SpaceStats())
	}
	ffCloseClean(t, g)
}

// TestPurge_DeferredHeadUnderOnePageLimit is the admission residual of D646:
// with UndoSpaceLimit one page, a refused transaction that filled its stream's
// only page exactly leaves the head advance deferred on that page. Nothing
// precedes it to free, so before D652 the page kept live space at the limit
// and no writer was admitted again.
func TestPurge_DeferredHeadUnderOnePageLimit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := ffNewStore(t, 35823)
	o := ffPagedOptions(d, &paged.Options{
		PageCacheBytes:     4 << 20,
		Streams:            1,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
		Label:              "undo-idle-floor",
		UndoSpaceLimit:     pagefile.PageSize,
		MaxTxUndoBytes:     pagefile.PageSize,
	})
	c, err := paged.Assemble(ctx, ffDir, o)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	g, err := paged.New[string, float64](c, ffConfig())
	if err != nil {
		t.Fatalf("graph: %v", err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), ffWait)
		defer cancel()
		_ = g.Close(cctx) // cleanup after a failure: the failure is the report
	})
	// 48 + 226×72 fills the page exactly; the 227th create is refused (its
	// record passes MaxTxUndoBytes, which equals the limit).
	err = g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		for range 227 {
			if _, err := tx.CreateNode(ctx, nil, nil); err != nil {
				return err
			}
		}
		return nil
	})
	if !errors.Is(err, undo.ErrTxUndoLimit) && !errors.Is(err, undo.ErrUndoSpace) {
		t.Fatalf("filling transaction = %v, want an undo limit error", err)
	}
	dfAwaitDeferred(t, g)
	dfWriteAdmitted(t, g)
	ffCheckBaseline(t, g, false)
	ffCheckData(t, g, 1)
	ffCloseClean(t, g)
}
