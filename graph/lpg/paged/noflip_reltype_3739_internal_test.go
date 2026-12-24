package paged

// Regression test of rmp #3739 for RELTYPE_INDEX (tree 7): purge's re-check
// of a rolled-back no-flip IDXBIT record of a relationship type. Through the
// public API a relationship's type bit is set only at its creation, on an id
// no live bit names (purge clears an id's bits before it releases the id), so
// the test logs the no-flip record by calling RELTYPE_INDEX's Add for an
// existing relationship inside an open transaction, as the engine does for a
// node label re-added over a set bit.

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestRelTypeNoFlipRecheck: transaction T2 logs a no-flip RELTYPE_INDEX
// record for relationship r and rolls back; T1 then deletes r and commits;
// purge of T2 (purged before T1, whose commit is later) re-checks the bit,
// finds only T1's delete stamp, which every reader sees, and clears it.
func TestRelTypeNoFlipRecheck(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g, err := OpenInMemory(ctx, Config[int, float64]{Codec: codec.Int(), Weightless: true}, &Options{PageCacheBytes: 8 << 20})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	c := g.Components()
	var r uint64
	if err := g.Update(ctx, func(tx *Tx[int, float64]) error {
		a, err := tx.CreateNode(ctx, nil, nil)
		if err != nil {
			return err
		}
		b, err := tx.CreateNode(ctx, nil, nil)
		if err != nil {
			return err
		}
		r, err = tx.CreateRel(ctx, a, b, "R", 0, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var rb record.RelBuffer
	rr, err := c.Rels.Read(ctx, r, &rb)
	if err != nil {
		t.Fatal(err)
	}
	tok := rr.Slot.Type

	hold, err := g.View(ctx) // keeps T2 unpurged until T1 committed
	if err != nil {
		t.Fatal(err)
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.ensureWriter(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.Indexes.RelTypes().Add(ctx, &tx.iw, tok, r); err != nil {
		t.Fatalf("RELTYPE_INDEX Add over the set bit: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if !relTypeBit(ctx, t, c, tok, r) {
		t.Fatal("rollback of the no-flip record cleared the bit")
	}
	if err := g.Update(ctx, func(tx *Tx[int, float64]) error { return tx.DeleteRel(ctx, r) }); err != nil {
		t.Fatal(err)
	}
	purger := PurgeActionsForTest(c).(*index.Purger)
	before := purger.Stats()
	hold.Close()
	if err := g.Update(ctx, func(tx *Tx[int, float64]) error { _, err := tx.CreateNode(ctx, nil, nil); return err }); err != nil {
		t.Fatal(err)
	}
	awaitPurgedThrough(t, c, c.Clock.ReadTS())
	after := purger.Stats()
	if relTypeBit(ctx, t, c, tok, r) {
		t.Fatalf("RELTYPE_INDEX bit of (%d, %d) still set", tok, r)
	}
	// One walk for the re-check of T2, one for the purge of T1's delete; the
	// re-check cleared the bit, so T1's purge found it clear.
	if v, b := after.Visited-before.Visited, after.Bits-before.Bits; v != 2 || b != 1 {
		t.Fatalf("purge visited %d entities and cleared %d bits, want 2 and 1", v, b)
	}
}

// relTypeBit reads the raw RELTYPE_INDEX bit of (tok, id).
func relTypeBit(ctx context.Context, t *testing.T, c *Components, tok uint32, id uint64) bool {
	t.Helper()
	tr, err := c.Directory.Open(ctx, btree.TreeRelTypeIndex)
	if err != nil {
		t.Fatal(err)
	}
	var kb [16]byte
	v, _, found, err := tr.Get(ctx, index.TokenKey(&kb, tok, id), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		return false
	}
	var bits uint64
	for i := range 8 {
		bits |= uint64(v[i]) << (8 * i)
	}
	return bits&(1<<(id&63)) != 0
}

// awaitPurgedThrough waits until c's purge has passed ts, or fails after 20 s.
func awaitPurgedThrough(t *testing.T, c *Components, ts uint64) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for c.Purger.PurgedThrough() < ts {
		if time.Now().After(deadline) {
			t.Fatalf("purge stuck at %d below %d (err %v)", c.Purger.PurgedThrough(), ts, c.Purger.Err())
		}
		c.Purger.Notify()
		time.Sleep(time.Millisecond)
	}
}
