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
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

func pi4182Open(t *testing.T, streams int) *ffGraph {
	t.Helper()
	g, err := paged.OpenInMemory[string, float64](t.Context(), ffConfig(), &paged.Options{
		PageCacheBytes: 8 << 20, Streams: streams, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ffCloseClean(t, g) })
	return g
}

// TestPurgeCopiesAPageOnce_4182: a purge of many small transactions of the same undo pages copies
// their records about once, not each page once or more for each transaction. The transactions leave purge
// work, a label removed: the records of others are not read at all (rmp #4221).
func TestPurgeCopiesAPageOnce_4182(t *testing.T) {
	testfw.Begin(t)
	const txs = 200 // fewer than a ring holds
	ctx := t.Context()
	g := pi4182Open(t, 1)
	c := g.Components()
	var ids []uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		for range 8 {
			id, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ffAwaitPurged(t, g)
	var copied, copies atomic.Int64
	undo.SetPurgeCopied(c.Purger, func(_ uint64, n int) { copied.Add(int64(n)); copies.Add(1) })
	defer undo.SetPurgeCopied(c.Purger, nil)

	written := int64(c.Undo.Stats().Bytes)
	snap := g.BeginRead() // holds all of it back, for one purge at the end
	for i := range txs {
		if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			id := ids[i%len(ids)]
			if err := tx.SetNodeProperty(ctx, id, "p", lpg.StringValue(strings.Repeat("v", 20+i%50))); err != nil {
				return err
			}
			return addAndRemoveLabel(ctx, tx, id)
		}); err != nil {
			t.Fatal(err)
		}
	}
	written = int64(c.Undo.Stats().Bytes) - written
	copied.Store(0)
	copies.Store(0)
	before := c.Purger.Stats().Transactions
	g.EndRead(snap)
	dfAwait(t, g, "the purge of all", func() bool { return c.Purger.Stats().Transactions == before+txs })
	t.Logf("%d transactions, %d bytes of undo: %d bytes copied in %d copies", txs, written, copied.Load(), copies.Load())
	// Each byte once, the TXHDR again when its transaction is next, and some tries that a
	// busy page latch cuts short.
	if limit := 2*written + 64*txs + 16<<10; copied.Load() > limit {
		t.Errorf("purge copied %d bytes for %d bytes of undo, want at most %d", copied.Load(), written, limit)
	}
	if copied.Load() < written/2 {
		t.Errorf("purge copied %d of %d bytes: the test counts too little", copied.Load(), written)
	}
}

// addAndRemoveLabel leaves node id as it was, and purge work for the transaction.
func addAndRemoveLabel(ctx context.Context, tx *paged.Tx[string, float64], id uint64) error {
	tx.NextStatement()
	if _, err := tx.AddLabel(ctx, id, "Brief"); err != nil {
		return err
	}
	tx.NextStatement()
	_, err := tx.RemoveLabel(ctx, id, "Brief")
	return err
}

// TestPurgeImageIsThePage_4182: at the end of each pass the image that purge holds is the undo page as it
// is now, back-links that purge has cut included; only the TXHDRs of later transactions may have
// changed. Transactions rewrite few nodes, several times each, and some roll back.
func TestPurgeImageIsThePage_4182(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	g := pi4182Open(t, 1+r.IntN(3))
	c := g.Components()
	var ids []uint64
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		for range 4 {
			id, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var words atomic.Int64
	var bad atomic.Pointer[error]
	undo.SetPurgePassEnd(c.Purger, func() {
		n, err := undo.ComparePurgeImage(c.Purger)
		if err != nil {
			bad.CompareAndSwap(nil, &err)
		}
		words.Add(int64(n))
	})
	defer undo.SetPurgePassEnd(c.Purger, nil)
	rolledBack := errors.New("roll back")
	model := map[uint64]string{}
	for round := range 40 {
		var snap *paged.Snapshot
		held := r.IntN(2) == 0
		if held {
			snap = g.BeginRead()
		}
		for range 1 + r.IntN(20) {
			set := map[uint64]string{}
			abort := r.IntN(5) == 0
			err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
				for range 1 + r.IntN(6) {
					tx.NextStatement()
					id, v := ids[r.IntN(len(ids))], strings.Repeat("x", r.IntN(400))
					if err := tx.SetNodeProperty(ctx, id, "p", lpg.StringValue(v)); err != nil {
						return err
					}
					set[id] = v
				}
				if r.IntN(2) == 0 { // records that purge reads
					if err := addAndRemoveLabel(ctx, tx, ids[r.IntN(len(ids))]); err != nil {
						return err
					}
				}
				if abort {
					return rolledBack
				}
				return nil
			})
			switch {
			case err == nil:
				for id, v := range set {
					model[id] = v
				}
			case !abort || !errors.Is(err, rolledBack):
				t.Fatal(err)
			}
		}
		if held {
			g.EndRead(snap)
		}
		if round%4 == 0 {
			ffAwaitPurged(t, g)
		}
	}
	ffAwaitPurged(t, g)
	if e := bad.Load(); e != nil {
		t.Fatal(*e)
	}
	if words.Load() < 1000 {
		t.Errorf("%d words compared: the test shows little", words.Load())
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }() // read only
	for id, want := range model {
		props, err := tx.View().NodePropertiesOf(ctx, graph.NodeID(id))
		if s, _ := props["p"].String(); err != nil || s != want {
			t.Errorf("node %d: value of %d bytes, %v, want %d bytes", id, len(s), err, len(want))
		}
	}
}
