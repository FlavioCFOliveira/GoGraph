package undo_test

// retention_pace_3906_test.go — the retention budget while purge is behind (rmp
// #3906): writers wait for it, no reader is revoked for it, and history that a reader
// holds slows nobody.

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

const paceBudget = 4 * pagefile.PageSize

// paceStore opens an in-memory store with one node and returns a function that commits
// one more version of it. A stream takes 256 unpurged transactions, so the 64 streams
// leave room for a purge that is behind.
func paceStore(t *testing.T, purgeMaxTxs int) (g *paged.Graph[string, int64], write func()) {
	t.Helper()
	ctx := t.Context()
	g, err := paged.OpenInMemory(ctx, paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{PageCacheBytes: 4 << 20, Streams: 64, PurgeMaxTxs: purgeMaxTxs})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := g.Close(cctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	var id uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		id, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "w", Value: lpg.Int64Value(0)}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	n := int64(0)
	return g, func() {
		t.Helper()
		n++
		if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
			return tx.SetNodeProperty(ctx, id, "w", lpg.Int64Value(n))
		}); err != nil {
			t.Fatalf("write %d: %v", n, err)
		}
	}
}

// paceAwait polls cond for at most 30 s.
func paceAwait(t *testing.T, what string, g *paged.Graph[string, int64], cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !cond(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			c := g.Components()
			t.Fatalf("timed out waiting for %s: purge %+v, space %+v", what, c.Purger.Stats(), c.Undo.SpaceStats())
		}
	}
}

// TestRetention_WritersWaitForPurge: purge takes longer for a transaction than the
// writer does, as on a host without a processor for it. The live undo must stay about
// the budget; it grew with every write before.
func TestRetention_WritersWaitForPurge(t *testing.T) {
	testfw.Begin(t)
	g, write := paceStore(t, 0)
	c := g.Components()
	c.Retention.SetBytes(paceBudget)
	undo.SetPurgeLoadFault(c.Purger, func(uint64) error { time.Sleep(200 * time.Microsecond); return nil })
	defer undo.SetPurgeLoadFault(c.Purger, nil)
	peak := int64(0)
	for range 1500 {
		write()
		peak = max(peak, c.Undo.LiveUndoBytes())
	}
	if st := c.Undo.SpaceStats(); peak > 2*paceBudget || st.PaceWaits == 0 || st.AdmitWaits != 0 {
		t.Fatalf("live undo reached %d bytes against a budget of %d; space %+v, purge %+v", peak, paceBudget, st, c.Purger.Stats())
	}
}

// TestRetention_HeldHistorySlowsNoWriter: a plain reader holds all the history. No wait
// can free it, so no writer waits once purge has reached the reader.
func TestRetention_HeldHistorySlowsNoWriter(t *testing.T) {
	testfw.Begin(t)
	g, write := paceStore(t, 0)
	c := g.Components()
	s := g.BeginRead()
	defer g.EndRead(s)
	c.Retention.SetBytes(paceBudget)
	for i := 0; !c.Retention.Over(); i++ {
		if i > 20_000 {
			t.Fatalf("the budget was never exceeded: %+v", c.Undo.SpaceStats())
		}
		write()
	}
	paceAwait(t, "purge to reach the reader", g, func() bool {
		c.Purger.Notify()
		return c.Retention.Stats().HeldByPlain > 0
	})
	before := c.Undo.SpaceStats().PaceWaits
	for range 300 {
		write()
	}
	if n := c.Undo.SpaceStats().PaceWaits - before; n != 0 {
		t.Fatalf("%d of 300 writers waited for history a reader holds", n)
	}
}

// TestRetention_LaggingPurgeRevokesNoReader: the budget is exceeded by history older
// than the reader, which purge has not come to yet. Revoking the reader would free
// almost nothing; purge passes of one transaction revoked it after the first.
func TestRetention_LaggingPurgeRevokesNoReader(t *testing.T) {
	testfw.Begin(t)
	g, write := paceStore(t, 1)
	c := g.Components()
	c.Retention.SetBytes(-1)
	undo.SetPurgeReadyFault(c.Purger, func(uint64) bool { return true }) // purge nothing yet
	for i := 0; c.Undo.LiveUndoBytes() <= 2*paceBudget; i++ {
		if i > 20_000 {
			t.Fatalf("live undo never passed twice the budget: %+v", c.Undo.SpaceStats())
		}
		write()
	}
	s := g.BeginRead()
	defer g.EndRead(s)
	g.MarkRevocable(s)
	write() // the only history the reader holds
	passes := c.Purger.Stats().Passes
	c.Retention.SetBytes(paceBudget)
	paceAwait(t, "passes that an unreleased head stops", g, func() bool {
		c.Purger.Notify()
		return c.Purger.Stats().Passes > passes+3
	})
	undo.SetPurgeReadyFault(c.Purger, nil)
	paceAwait(t, "purge to come under the budget", g, func() bool {
		c.Purger.Notify()
		return !c.Retention.Over()
	})
	if err := g.CheckSnapshot(s); err != nil {
		t.Fatalf("the reader was revoked (%v, want nil; %v is for history it holds): %+v", err, mvcc.ErrSnapshotTooOld, c.Retention.Stats())
	}
}
