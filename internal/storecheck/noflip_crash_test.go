package storecheck

// Crash tests of rmp #3739 (audit R4a): a store crashes while a transaction
// that re-added a label and re-set an indexed value over a present bit and
// entry (no-flip IDXBIT and IDXINS records) is in flight, after purge of the
// earlier removal kept the bit and entry for that transaction's version.
// Recovery rolls the transaction back as a loser, purge of the rolled-back
// loser re-checks both records and removes the bit and the entry, and level
// 3 finds nothing stale. Before the fix the bit and the entry stayed.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// pg is the graph type of the storecheck stores.
type pg = paged.Graph[string, int64]

// quiet holds a store's background checkpoints off, so the test decides
// what the WAL holds at the crash.
func quiet(o *paged.Options) {
	o.CheckpointInterval = 1000 * time.Hour
	o.CheckpointWALBytes = 1 << 40
}

// update runs fn in one committed transaction of g and fails t on error.
func update(t *testing.T, g *pg, fn func(tx *paged.Tx[string, int64]) error) {
	t.Helper()
	if err := g.Update(t.Context(), fn); err != nil {
		t.Fatalf("Update: %v", err)
	}
}

// touch commits one new node: a write whose COMMIT makes the WAL durable up
// to it, and a commit timestamp purge can be awaited past.
func touch(t *testing.T, g *pg) {
	t.Helper()
	update(t, g, func(tx *paged.Tx[string, int64]) error {
		_, err := tx.CreateNode(t.Context(), nil, nil)
		return err
	})
}

// awaitPurge commits a node and waits until purge of g has passed it, or
// fails after 30 s.
func awaitPurge(t *testing.T, g *pg) {
	t.Helper()
	touch(t, g)
	awaitPurgedTS(t, g, g.Components().Clock.ReadTS())
}

// awaitPurgedTS waits until purge of g has passed ts, or fails after 30 s.
func awaitPurgedTS(t *testing.T, g *pg, ts uint64) {
	t.Helper()
	p := g.Components().Purger
	deadline := time.Now().Add(30 * time.Second)
	for p.PurgedThrough() < ts {
		if time.Now().After(deadline) {
			t.Fatalf("purge stuck at %d below %d (err %v)", p.PurgedThrough(), ts, p.Err())
		}
		p.Notify()
		time.Sleep(time.Millisecond)
	}
}

// view opens a read view of g; it holds purge below its snapshot until
// closed.
func view(t *testing.T, g *pg) interface{ Close() } {
	t.Helper()
	v, err := g.View(t.Context())
	if err != nil {
		t.Fatalf("View: %v", err)
	}
	return v.(*paged.ReadView[string, int64])
}

// noFlipLoser builds, on the store o, a node carrying label L and p = 1
// under an index on (L, p); commits the removal of L and p = 2; leaves open a
// transaction that re-adds L and re-sets p = 1 (no-flip records, the bit and
// the entry still present); lets purge of the removal run, which keeps both
// for the open transaction's version; and commits a node so the WAL holds the
// open transaction's records durably. It returns the open transaction.
func noFlipLoser(t *testing.T, o *store.Opened[string, int64]) *paged.Tx[string, int64] {
	t.Helper()
	ctx := t.Context()
	g := o.Paged()
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "lp", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatalf("CreateIndex: %v", err)
	}
	var id uint64
	update(t, g, func(tx *paged.Tx[string, int64]) error {
		var err error
		id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "p", Value: value.Int64Value(1)}})
		return err
	})
	hold := view(t, g)
	update(t, g, func(tx *paged.Tx[string, int64]) error {
		if _, err := tx.RemoveLabel(ctx, id, "L"); err != nil {
			return err
		}
		return tx.SetNodeProperty(ctx, id, "p", value.Int64Value(2))
	})
	removed := g.Components().Clock.ReadTS()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := tx.AddLabel(ctx, id, "L"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}
	if err := tx.SetNodeProperty(ctx, id, "p", value.Int64Value(1)); err != nil {
		t.Fatalf("SetNodeProperty: %v", err)
	}
	hold.Close()
	awaitPurgedTS(t, g, removed)
	touch(t, g)
	return tx
}

// TestCrashWithNoFlipLoser runs noFlipLoser, crashes the simulated disk (a
// host crash, then a process kill), recovers, waits for the loser's rollback
// and purge, and requires level 3 to pass.
func TestCrashWithNoFlipLoser(t *testing.T) {
	for i, mode := range []string{"host", "process"} {
		t.Run(fmt.Sprintf("%s/%d", mode, i), func(t *testing.T) {
			env := testfw.Begin(t)
			b := simBackend(t, env)
			o := openStore(t, env, b, quiet)
			tx := noFlipLoser(t, o)
			crash(b, mode)
			rctx, cancel := context.WithTimeout(t.Context(), closeTimeout)
			_ = tx.Rollback(rctx) // the crashed disk fails the rollback's I/O: an error is expected
			cancel()
			closeCrashed(t, o)
			b.refresh()
			o = openStore(t, env, b, quiet)
			if n := len(o.PagedRecovery().Losers); n == 0 {
				t.Fatal("no loser recovered: the scenario was not reached")
			}
			awaitPurge(t, o.Paged())
			closeStore(t, o)
			requireOK(t, check(t, b.input(), LevelCrossRef))
		})
	}
}

// TestReopenWithFewerStreamsDrainsHistory (rmp #3740, audit R5a): commits on
// undo streams 0, 1 and 2 stay unpurged (a read view holds purge) when the
// host crashes; no transaction is in flight. The reopen with one stream
// covers the streams holding that history, purge drains it, and a further
// reopen with one stream covers one stream only. Before the fix the reopen
// covered one stream and the history above it was never purged.
func TestReopenWithFewerStreamsDrainsHistory(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	b := simBackend(t, env)
	streams := func(n int) func(*paged.Options) {
		return func(o *paged.Options) {
			o.Streams = n
			o.MemoryBudgetBytes = 0 // admission limit = streams: three writers at once
			quiet(o)
		}
	}
	o := openStore(t, env, b, streams(64))
	g := o.Paged()
	hold := view(t, g)
	txs := make([]*paged.Tx[string, int64], 3)
	for i := range txs {
		tx, err := g.Begin(ctx)
		if err != nil {
			t.Fatalf("Begin: %v", err)
		}
		if _, err := tx.CreateNode(ctx, []string{"L"}, nil); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		txs[i] = tx
	}
	for i, tx := range txs {
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
	}
	b.disk.CrashHost()
	hold.Close()
	closeCrashed(t, o)
	b.refresh()

	o = openStore(t, env, b, streams(1))
	if n := len(o.PagedRecovery().Losers); n != 0 {
		t.Fatalf("%d losers recovered, want none", n)
	}
	if st := o.Paged().Components().Status; st.Streams() < 3 || st.Serving() != 1 {
		t.Fatalf("commit-status table covers %d streams and serves %d, want at least 3 and 1", st.Streams(), st.Serving())
	}
	awaitPurge(t, o.Paged())
	closeStore(t, o)

	o = openStore(t, env, b, streams(1))
	if st := o.Paged().Components().Status; st.Streams() != 1 {
		t.Fatalf("after purge drained the history the table covers %d streams, want 1", st.Streams())
	}
	closeStore(t, o)
	requireOK(t, check(t, b.input(), LevelCrossRef))
}
