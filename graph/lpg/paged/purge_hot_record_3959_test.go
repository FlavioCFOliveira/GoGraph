package paged_test

// purge_hot_record_3959_test.go — the cost of purging the versions of a record that
// every transaction writes (rmp #3959). To retire a version, purge walked the chain from
// the newest one: with n versions to purge it read about n*n/2 undo records, twice. A
// hub node and a small page cache brought purge down to some 30 transactions a second.
//
// Layer: short.

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

func TestPurgeOfAHotRecordIsLinear(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "db")
	opts := smallPaged()
	opts.NoSync, opts.Streams = true, 16 // 4,096 commit-status entries
	o, err := store.OpenPagedCtx(ctx, dir, intStoreOptions(), opts)
	if err != nil {
		t.Fatal(err)
	}
	g := o.Paged()
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := o.CloseCtx(cctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// The versions between the first and the last left nothing behind.
		rep, err := storecheck.Check(cctx, storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}, storecheck.LevelCrossRef)
		if err != nil {
			t.Fatal(err)
		}
		if !rep.OK() {
			t.Errorf("store check after the purge: %v", rep)
		}
	}()
	var id uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) (err error) { id, _, err = tx.MergeNode(ctx, 1); return err }); err != nil {
		t.Fatal(err)
	}
	c := g.Components()
	// cost returns the undo records purge reads to find what replaced n versions of the
	// node. Each version has a label the next one has not, or the reverse, so purge has
	// work for every other one.
	cost := func(n int) uint64 {
		hold := g.BeginRead()
		for i := range n {
			if err := g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
				if i%2 == 1 {
					_, err := tx.RemoveLabel(ctx, id, "Hot")
					return err
				}
				if err := tx.SetNodeProperty(ctx, id, "p", value.StringValue(strings.Repeat(string(rune('a'+i%26)), 3000))); err != nil {
					return err
				}
				_, err := tx.AddLabel(ctx, id, "Hot")
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		walked, txs := c.UndoRecordsWalked(), c.Purger.Stats().Transactions
		g.EndRead(hold)
		for deadline := time.Now().Add(60 * time.Second); c.Purger.Stats().Transactions < txs+uint64(n); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("purge of %d versions did not end: %+v", n, c.Purger.Stats())
			}
		}
		return c.UndoRecordsWalked() - walked
	}
	// Two purgers walk the chain once and then read one record for each version, some 5n
	// in all; the old cost was 1.5*n*n.
	for _, n := range []int{300, 1200} {
		got := cost(n)
		t.Logf("%d undo records read to purge %d versions", got, n)
		if got == 0 || got > uint64(8*n) {
			t.Errorf("%d undo records read to purge %d versions of one node, want some 5 for each", got, n)
		}
	}
}
