package undo_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestPacedWriterLooksOnce_4222: a writer that waits for purge does not look at the horizon again and again.
// The horizon is computed once when a writer comes, and once or twice for each pass.
func TestPacedWriterLooksOnce_4222(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := pi4182Open(t, 2)
	c := g.Components()
	var id uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) (err error) {
		id, err = tx.CreateNode(ctx, nil, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ffAwaitPurged(t, g)
	var looks atomic.Int64
	undo.SetPurgeLooked(c.Purger, func() { looks.Add(1) })
	defer undo.SetPurgeLooked(c.Purger, nil)
	undo.SetPurgeLoadFault(c.Purger, func(uint64) error { time.Sleep(200 * time.Microsecond); return nil })
	defer undo.SetPurgeLoadFault(c.Purger, nil)
	before, waits := c.Purger.Stats().Passes, c.Undo.SpaceStats().PaceWaits
	const writes = 3 * 2 * mvcc.CommitRingSlots
	for i := range writes {
		if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			return tx.SetNodeProperty(ctx, id, "p", lpg.Int64Value(int64(i)))
		}); err != nil {
			t.Fatal(err)
		}
	}
	waits = c.Undo.SpaceStats().PaceWaits - waits
	passes := c.Purger.Stats().Passes - before + 1 // one may be on
	n := looks.Load()
	t.Logf("%d writes, %d waits, %d passes, %d looks", writes, waits, passes, n)
	if waits == 0 {
		t.Fatal("no writer waited: the test shows nothing")
	}
	if limit := int64(writes) + 2*int64(passes); n > limit { //nolint:gosec // G115: a small count
		t.Errorf("the horizon was computed %d times, want at most %d", n, limit)
	}
}

// TestPacedWriterEnds_4222: a writer that waits for purge ends with its context, at once and with nothing
// written, and goes on when purge has made room.
func TestPacedWriterEnds_4222(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	const limit = 16 * pagefile.PageSize
	g, err := paged.OpenInMemory[string, float64](ctx, ffConfig(), &paged.Options{
		PageCacheBytes: 8 << 20, Streams: 4, UndoSpaceLimit: limit, MaxTxUndoBytes: 2 * pagefile.PageSize,
		CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ffCloseClean(t, g) })
	c := g.Components()
	var id uint64
	set := func(ctx context.Context, v string) error {
		return g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			return tx.SetNodeProperty(ctx, id, "p", lpg.StringValue(v))
		})
	}
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) (err error) {
		id, err = tx.CreateNode(ctx, nil, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ffAwaitPurged(t, g)
	open := make(chan struct{})
	undo.SetPurgeLoadFault(c.Purger, func(uint64) error { <-open; return nil })
	opened := false
	defer func() {
		undo.SetPurgeLoadFault(c.Purger, nil)
		if !opened {
			close(open)
		}
	}()
	text := func(i int) string { return strings.Repeat(string(rune('a'+i%26)), 1500) }
	for i := 0; c.Undo.LiveUndoBytes() < limit/2; i++ {
		if err := set(ctx, text(i)); err != nil {
			t.Fatal(err)
		}
	}
	parked := func(ctx context.Context, v string) chan error {
		out := make(chan error, 1)
		go func() { out <- set(ctx, v) }()
		dfAwait(t, g, "a writer that waits for purge", func() bool { return undo.PacedWriters(c.Purger) == 1 })
		return out
	}

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	first := parked(cctx, "never")
	cancel()
	if err := <-first; !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled writer returned %v, want %v", err, context.Canceled)
	}
	if n := undo.PacedWriters(c.Purger); n != 0 {
		t.Fatalf("%d writers wait after the only one was cancelled", n)
	}

	second := parked(ctx, "written")
	opened = true
	close(open) // purge goes on
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }() // read only
	props, err := tx.View().NodePropertiesOf(ctx, graph.NodeID(id))
	if got, _ := props["p"].String(); err != nil || got != "written" {
		t.Errorf("the node holds %q (%v), want the value of the writer that waited", got, err)
	}
}
