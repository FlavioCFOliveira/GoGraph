package recovery_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestCrashDuringRollbackOfReAdd cuts the log after each record of a rollback that
// logs undo records of its own (rmp #3972): an interrupted transaction added a label
// back whose index entries purge had kept for it. Whatever part of the rollback is
// durable, the recovered store ends it once and keeps no index entry of the label.
func TestCrashDuringRollbackOfReAdd(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	root := t.TempDir()
	live := filepath.Join(root, "live")
	o := mustOpenPaged(t, live, pagedOpts(0))
	g := o.Paged()
	c := g.Components()
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "p", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatal(err)
	}
	var tx *paged.Tx[string, float64]
	for n := 0; ; n++ {
		var id uint64
		if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) (err error) {
			id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: value.Int64Value(int64(n))}})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		hold := g.BeginRead()
		if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error { _, err := tx.RemoveLabel(ctx, id, "L"); return err }); err != nil {
			t.Fatal(err)
		}
		removed := c.Clock.ReadTS()
		var err error
		if tx, err = g.Begin(ctx); err != nil {
			t.Fatal(err)
		}
		if err := tx.SetNodeProperty(ctx, id, "q", value.Int64Value(1)); err != nil {
			t.Fatal(err)
		}
		before := c.Undo.Stats().Records
		if _, err = tx.AddLabel(&ctx3970{Context: ctx, left: n, done: make(chan struct{})}, id, "L"); err == nil {
			t.Fatal("no stop leaves the node record without an index record")
		}
		g.EndRead(hold)
		for deadline := time.Now().Add(30 * time.Second); c.Purger.PurgedThrough() < removed; time.Sleep(time.Millisecond) {
			c.Purger.Notify()
			if time.Now().After(deadline) {
				t.Fatalf("purge did not reach %d: %+v", removed, c.Purger.Stats())
			}
		}
		if c.Undo.Stats().Records == before+1 {
			break // the node record is logged, and nothing after it
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.WAL.Sync(); err != nil {
		t.Fatal(err)
	}
	txid := tx.TxID()
	records := c.Undo.Stats().Records
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if n := c.Undo.Stats().Records - records; n != 2 {
		t.Fatalf("the rollback logged %d undo records, want 2: the label bit and the entry of p", n)
	}
	if err := c.WAL.Sync(); err != nil {
		t.Fatal(err)
	}
	img := filepath.Join(root, "img")
	crashCopy(t, live, img)
	closePaged(t, o)

	recs := scanWAL(t, img)
	last := 0
	for i, r := range recs {
		if r.txid == txid && r.typ == wal.RecEnd {
			last = i
		}
	}
	// Back from END: 2 no-flip records and the CLRs of 2 versions of the node, and
	// some records before them.
	const cuts = 8
	if last < cuts {
		t.Fatalf("END is record %d of the log", last)
	}
	for i := last - cuts; i <= last; i++ {
		dir := filepath.Join(root, "crash")
		copyDir(t, img, dir)
		cutWAL(t, dir, recs, recs[i].end)
		checkRecovered3970(t, dir, i-last)
	}
}
