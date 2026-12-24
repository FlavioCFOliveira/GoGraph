package undo_test

// purge_deferred_test.go — undo space held by a deferred head advance (sprint
// 382 task 3532, FINDING 5764, decision D646).
//
// A transaction whose undo ends at the very end of a full page leaves its
// stream's head advance deferred until the next transaction links a page. When
// that transaction also brought the live undo space to UndoSpaceLimit, no
// writer was admitted to link the page: every Begin failed with ErrUndoSpace
// for ever, and purge re-deferred the advance at full speed. Purge now frees
// the pages before the deferred end without moving the head, and backs off
// while it only re-defers.
//
// The layout is exact (measured on this engine: TXHDR 48 B, an unlabelled
// node create one 72-byte UPDATE, a labelled one 72 + a 48-byte IDXBIT): on a
// fresh single-stream store, a transaction of 226 unlabelled creates fills its
// first page (48 + 226×72 = 16 320 B), and each further 1 labelled + 225
// unlabelled creates fill one more page (120 + 225×72). Four pages bring the
// live space to a four-page limit; the next create is refused with
// ErrUndoSpace and the transaction rolls back. Every test checks that the
// advance was deferred, so a layout change fails the test instead of making it
// vacuous.

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// dfPages is UndoSpaceLimit and MaxTxUndoBytes, in undo pages.
const dfPages = 4

// dfOpen opens the store on d with a dfPages-page undo space and one stream,
// calling hold (when non-nil) on the purge before its worker starts.
func dfOpen(t *testing.T, d *simdisk.Disk, hold func(p *undo.Purger)) *ffGraph {
	t.Helper()
	ctx := t.Context()
	o := ffPagedOptions(d, &paged.Options{
		PageCacheBytes:     4 << 20,
		Streams:            1,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
		Label:              "undo-deferred",
		UndoSpaceLimit:     dfPages * pagefile.PageSize,
		MaxTxUndoBytes:     dfPages * pagefile.PageSize,
	})
	c, err := paged.Assemble(ctx, ffDir, o)
	if err != nil {
		t.Fatalf("assemble: %v", err)
	}
	if hold != nil {
		hold(c.Purger)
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

// dfFill runs the transaction that fills dfPages undo pages exactly and is
// refused its next page: it must fail with ErrUndoSpace and roll back.
func dfFill(t *testing.T, g *ffGraph) {
	t.Helper()
	ctx := t.Context()
	err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		create := func(labels []string, n int) error {
			for range n {
				if _, err := tx.CreateNode(ctx, labels, nil); err != nil {
					return err
				}
			}
			return nil
		}
		if err := create(nil, 226); err != nil {
			return fmt.Errorf("first page: %w", err)
		}
		for page := 2; page <= dfPages; page++ {
			if err := create([]string{"L"}, 1); err != nil {
				return fmt.Errorf("page %d: %w", page, err)
			}
			if err := create(nil, 225); err != nil {
				return fmt.Errorf("page %d: %w", page, err)
			}
		}
		return create(nil, 1) // needs page dfPages+1: refused
	})
	if !errors.Is(err, undo.ErrUndoSpace) {
		t.Fatalf("filling transaction = %v, want %v", err, undo.ErrUndoSpace)
	}
	if live := g.Components().Undo.HeldUndoBytes(); live != dfPages*pagefile.PageSize {
		t.Fatalf("held undo after the filling transaction = %d bytes, want %d", live, dfPages*pagefile.PageSize)
	}
}

// dfAwait polls cond until it holds, failing with the purge state at ffWait.
func dfAwait(t *testing.T, g *ffGraph, what string, cond func() bool) {
	t.Helper()
	c := g.Components()
	for deadline := time.Now().Add(ffWait); !cond(); time.Sleep(time.Millisecond) {
		if err := c.Purger.Err(); err != nil {
			t.Fatalf("purge failed: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s: purge %+v, held undo %d bytes", what, c.Purger.Stats(), c.Undo.HeldUndoBytes())
		}
	}
}

// dfAwaitDeferred waits until purge has deferred the filling transaction's
// head advance: the transaction ended at the very end of a full page.
func dfAwaitDeferred(t *testing.T, g *ffGraph) {
	t.Helper()
	p := g.Components().Purger
	dfAwait(t, g, "the deferred head advance (layout no longer ends the transaction at a full page?)", func() bool {
		return p.Stats().Deferred > 0
	})
}

// dfWriteAdmitted retries a one-node write while it is refused for undo space,
// bounded: before D646 every attempt failed for ever.
func dfWriteAdmitted(t *testing.T, g *ffGraph) {
	t.Helper()
	ctx := t.Context()
	c := g.Components()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			_, err := tx.CreateNode(ctx, nil, []paged.Property{{Key: "gen", Value: lpg.Int64Value(2)}})
			return err
		})
		if err == nil {
			return
		}
		if !errors.Is(err, undo.ErrUndoSpace) || time.Now().After(deadline) {
			t.Fatalf("write after the refused transaction: %v (purge %+v, live undo %d bytes)", err, c.Purger.Stats(), c.Undo.LiveUndoBytes())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestPurge_DeferredHeadFreesSpaceForAdmission is the regression test of the
// admission deadlock: after the refused transaction rolls back, a writer must
// be admitted, and the undo accounting must return to the stream head.
func TestPurge_DeferredHeadFreesSpaceForAdmission(t *testing.T) {
	t.Parallel()
	g := dfOpen(t, ffNewStore(t, 35320), nil)
	dfFill(t, g)
	dfAwaitDeferred(t, g)
	dfWriteAdmitted(t, g)
	if st := g.Components().Purger.Stats(); st.PagesFreed < dfPages-1 {
		t.Fatalf("purge freed %d undo pages, want at least the %d before the deferred end", st.PagesFreed, dfPages-1)
	}
	ffCheckBaseline(t, g, false)
	ffCheckData(t, g, 1)
	ffCloseClean(t, g)
}

// TestPurge_DeferredHeadDoesNotSpin checks that purge backs off while the only
// work it finds is a deferred head advance: a pass that frees nothing is no
// progress. Before D646 purge ran about 800 passes a second.
func TestPurge_DeferredHeadDoesNotSpin(t *testing.T) {
	t.Parallel()
	g := dfOpen(t, ffNewStore(t, 35321), nil)
	dfFill(t, g)
	dfAwaitDeferred(t, g)
	p := g.Components().Purger
	time.Sleep(50 * time.Millisecond) // the frees after the first deferral settle
	const window = 500 * time.Millisecond
	// Backoff 1, 2, 4, … 100 ms: about 10 passes in the window; the bound
	// leaves room for scheduling noise and stays far below a spin.
	const maxPasses = 40
	p0, d0 := p.Stats().Passes, p.Stats().Deferred
	time.Sleep(window)
	st := p.Stats()
	t.Logf("%d passes, %d deferrals in %v", st.Passes-p0, st.Deferred-d0, window)
	if n := st.Passes - p0; n > maxPasses {
		t.Fatalf("purge ran %d passes (%d deferrals) in %v with only a deferred head advance; want at most %d", n, st.Deferred-d0, window, maxPasses)
	}
	if err := p.Err(); err != nil {
		t.Fatalf("purge failed: %v", err)
	}
	if live := g.Components().Undo.HeldUndoBytes(); live != pagefile.PageSize {
		t.Fatalf("held undo under the deferred head = %d bytes, want the one page the advance waits for (%d)", live, pagefile.PageSize)
	}
	ffCloseClean(t, g)
}

// TestPurge_DeferredHeadIsNoHistory: a transaction that ends at the very end of a full
// page is purged although its head advance waits for the next page. PurgeStats.History
// counts the unpurged ones, so it must reach 0 without another write (rmp #3954).
func TestPurge_DeferredHeadIsNoHistory(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name string
		fill func(t *testing.T, g *ffGraph)
	}{
		{"rolled back", dfFill},
		{"committed", func(t *testing.T, g *ffGraph) {
			ctx := t.Context()
			if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
				for range 226 { // fills the first page
					if _, err := tx.CreateNode(ctx, nil, nil); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			g := dfOpen(t, ffNewStore(t, 39540), nil)
			tc.fill(t, g)
			dfAwaitDeferred(t, g)
			// The passes that begin from here on see the deferred head only.
			c := g.Components()
			p0 := c.Purger.Stats().Passes
			dfAwait(t, g, "two more passes", func() bool {
				c.Purger.Notify()
				return c.Purger.Stats().Passes > p0+2
			})
			if st := c.Purger.Stats(); st.History != 0 || c.Undo.LiveUndoBytes() != 0 {
				t.Errorf("history %d and %d live undo bytes with every transaction purged, want 0 and 0: %+v",
					st.History, c.Undo.LiveUndoBytes(), st)
			}
			ffCloseClean(t, g)
		})
	}
}

// TestPurge_CrashAfterDeferredFrees crashes the store after purge freed the
// pages before a deferred end — the head's page among them — with the PURGE
// ADVANCE durable only in the WAL (redo applies it) or also in the pages (a
// checkpoint). The reopen must load the stream without reading the freed head
// page, count one live page, admit a writer and free every page exactly once.
func TestPurge_CrashAfterDeferredFrees(t *testing.T) {
	t.Parallel()
	for mi, mode := range []string{"host", "process"} {
		for di, durable := range []string{"wal", "checkpoint"} {
			t.Run(mode+"/"+durable, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				d := ffNewStore(t, uint64(35330+10*mi+di))
				var hold atomic.Bool
				hold.Store(true)
				g := dfOpen(t, d, func(p *undo.Purger) {
					undo.SetPurgeHoldFrees(p, func(int) bool { return hold.Load() })
				})
				dfFill(t, g)
				dfAwaitDeferred(t, g)
				c := g.Components()
				// The deferred state without frees is durable in the pages, so
				// the frees below exist only in the WAL until "checkpoint".
				if err := c.Checkpoint.RunOnce(ctx); err != nil {
					t.Fatalf("checkpoint: %v", err)
				}
				hold.Store(false)
				c.Purger.Notify()
				dfAwait(t, g, "the frees before the deferred end", func() bool {
					return c.Undo.HeldUndoBytes() == pagefile.PageSize
				})
				switch durable {
				case "wal":
					if err := c.WAL.Sync(); err != nil {
						t.Fatalf("WAL sync: %v", err)
					}
				case "checkpoint":
					if err := c.Checkpoint.RunOnce(ctx); err != nil {
						t.Fatalf("checkpoint: %v", err)
					}
				}
				switch mode {
				case "host":
					d.CrashHost()
				case "process":
					d.CrashProcess()
				}
				ffCloseCrashed(t, g)

				g = dfOpen(t, d, nil)
				c = g.Components()
				if live := c.Undo.HeldUndoBytes(); live != pagefile.PageSize {
					t.Fatalf("reopen counts %d held undo bytes, want one page (%d)", live, pagefile.PageSize)
				}
				st := ffRead(t, g, false)
				if st.allocated != 1 || st.chained != 1 || st.heads != dfPages {
					t.Fatalf("reopen: %d allocated undo pages, %d from the free-from page, %d from the head's page; want 1, 1, %d (free-from past the freed head page)",
						st.allocated, st.chained, st.heads, dfPages)
				}
				dfWriteAdmitted(t, g)
				ffCheckBaseline(t, g, false)
				ffCheckData(t, g, 1)
				ffCloseClean(t, g)
			})
		}
	}
}
