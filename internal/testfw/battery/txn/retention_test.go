package txn_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/model"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// heldSnap is a snapshot the retention test holds open while the workload
// and purge run.
type heldSnap struct {
	snap      *paged.Snapshot
	version   uint64 // the model version it was opened at
	revocable bool
	opened    int // the workload step it was opened after
}

// retention tallies what the retention test observed.
type retention struct {
	checked, revoked, revocable int
}

// TestPurgeRetention: snapshots opened at random points of a random workload
// (BeginRead, a third of them MarkRevocable) are checked when they are closed,
// at random later points and at the end: each reads exactly the model version
// it was opened at (model.AssertEqual) although purge ran many passes in
// between. mvcc.ErrSnapshotTooOld reaches only revocable snapshots; in half of
// the iterations the retention budget is small enough to revoke them.
func TestPurgeRetention(t *testing.T) {
	testfw.Begin(t)
	testfw.Iterate(t, func(t *testing.T, env *testfw.Env) {
		ctx := ctxFor(t)
		r := env.Rand()
		var opts []storetest.Option
		opts = append(opts, storetest.WithModel())
		if r.IntN(2) == 0 {
			budget := int64(testfw.IntBetween(r, 1, 8)) << 14
			env.AddNote(fmt.Sprintf("txn.undoRetentionBytes=%d", budget))
			opts = append(opts, storetest.WithTune(func(o *paged.Options) { o.UndoRetentionBytes = budget }))
		}
		s := storetest.Open[string, int64](t, env, opts...)
		g := s.Graph()
		d := storetest.Driver(s)
		purger := g.Components().Purger
		passes0 := purger.Stats().Passes
		w := randgen.Workload(r, randgen.WorkloadSpec{Txs: testfw.AtLeast(r, 80), RollbackProb: 0.1, DDLProb: 0.03, MaxValueBytes: 300})
		var held []heldSnap
		var tally retention
		defer func() {
			for _, h := range held {
				g.EndRead(h.snap)
			}
		}()
		for i := range w {
			if w[i].DDL != nil {
				// A schema change waits for every older snapshot to end
				// (its backfill reads a committed snapshot): check and
				// release the held ones first.
				for _, h := range held {
					checkHeld(ctx, t, s, h, &tally)
				}
				held = held[:0]
			}
			if err := d.Apply(ctx, &w[i]); err != nil {
				t.Fatalf("step %d: %v", i, err)
			}
			purger.Notify()
			if len(held) < 6 && r.IntN(4) == 0 {
				h := heldSnap{snap: g.BeginRead(), version: d.Acked(), revocable: r.IntN(3) == 0, opened: i}
				if h.revocable {
					g.MarkRevocable(h.snap)
					tally.revocable++
				}
				held = append(held, h)
			}
			if len(held) > 0 && r.IntN(5) == 0 {
				j := r.IntN(len(held))
				checkHeld(ctx, t, s, held[j], &tally)
				held = append(held[:j], held[j+1:]...)
			}
		}
		awaitPurgePasses(t, purger, passes0+3)
		for _, h := range held {
			checkHeld(ctx, t, s, h, &tally)
		}
		held = nil
		if tally.checked == 0 {
			t.Fatal("no snapshot was checked")
		}
		st := purger.Stats()
		if st.Transactions == 0 {
			t.Fatalf("purge purged no transaction in %d passes; the retention check is vacuous", st.Passes-passes0)
		}
		env.AddNote(fmt.Sprintf("txn.snapshots=%d revocable=%d revoked=%d purgePasses=%d purgedTxs=%d",
			tally.checked, tally.revocable, tally.revoked, st.Passes-passes0, st.Transactions))
		closeStore(ctx, t, s)
	})
}

// checkHeld compares h with its model version and releases it. A plain
// snapshot must never be revoked and must match; a revocable one either
// matches or was revoked (mvcc.ErrSnapshotTooOld), possibly while it was read.
func checkHeld(ctx context.Context, t *testing.T, s *storetest.Store[string, int64], h heldSnap, tally *retention) {
	t.Helper()
	g := s.Graph()
	defer g.EndRead(h.snap)
	tally.checked++
	if err := g.CheckSnapshot(h.snap); err != nil {
		if !h.revocable || !errors.Is(err, mvcc.ErrSnapshotTooOld) {
			t.Fatalf("snapshot of version %d (opened after step %d, revocable=%t): CheckSnapshot = %v", h.version, h.opened, h.revocable, err)
		}
		tally.revoked++
		return
	}
	if !h.revocable {
		if !model.AssertEqual(ctx, t, s.Model(), h.version, g, h.snap) {
			t.Fatalf("snapshot of version %d (opened after step %d) no longer reads its version after purge", h.version, h.opened)
		}
		return
	}
	rec := &recorder{TB: t}
	ok := model.AssertEqual(ctx, rec, s.Model(), h.version, g, h.snap)
	if ok {
		return
	}
	if err := g.CheckSnapshot(h.snap); errors.Is(err, mvcc.ErrSnapshotTooOld) {
		tally.revoked++
		return
	}
	t.Fatalf("revocable snapshot of version %d (opened after step %d), not revoked, differs from its version:\n%s",
		h.version, h.opened, strings.Join(rec.msgs, "\n"))
}

// awaitPurgePasses notifies purge until it has run at least want passes in
// total, for at most a minute.
func awaitPurgePasses(t *testing.T, p *undo.Purger, want uint64) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for p.Stats().Passes < want {
		if time.Now().After(deadline) {
			t.Fatalf("purge ran %d passes in a minute, want %d", p.Stats().Passes, want)
		}
		p.Notify()
		time.Sleep(time.Millisecond)
	}
}
