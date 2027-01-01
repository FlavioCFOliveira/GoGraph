package undo_test

// retention_engine_test.go — the undo retention budget on a paged store
// (sprint 382 task 3474, proving task 3429 "Rebase retention budget on
// undo"): once the live undo bytes exceed UndoRetentionBytes, the oldest
// revocable reader is revoked with mvcc.ErrSnapshotTooOld and purge frees
// what it held; a plain reader is never revoked, and a disabled budget
// revokes nobody.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestRetention_ErrSnapshotTooOldAboveBudget writes 4 KiB versions of one
// node while a reader that began before them is open, until the live undo
// passes a 64 KiB budget (or 600 writes), and checks the reader's fate.
func TestRetention_ErrSnapshotTooOldAboveBudget(t *testing.T) {
	t.Parallel()
	const budget = 64 << 10
	cases := []struct {
		name      string
		revocable bool
		budget    int64
		revoked   bool
	}{
		{"revocable reader over budget", true, budget, true},
		{"plain reader over budget", false, budget, false},
		{"revocable reader, budget disabled", true, -1, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			g, err := paged.OpenInMemory[string, int64](ctx, paged.Config[string, int64]{
				Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
			}, &paged.Options{PageCacheBytes: 4 << 20, Streams: 4, CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40})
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
			comp := g.Components()
			comp.Retention.SetBytes(c.budget)
			val := func(i int) lpg.PropertyValue {
				return lpg.StringValue(strings.Repeat(string(rune('a'+i%26)), 4096))
			}
			var id uint64
			if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
				id, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "s", Value: val(0)}})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			s := g.BeginRead()
			ended := false
			defer func() {
				if !ended {
					g.EndRead(s)
				}
			}()
			if c.revocable {
				g.MarkRevocable(s)
			}
			view, ok := g.PagedView(s).(*paged.ReadView[string, int64])
			if !ok {
				t.Fatal("PagedView is not a *paged.ReadView")
			}
			before := comp.Retention.Stats()
			revoked := false
			for i := 1; i <= 600 && !revoked; i++ {
				if err := g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
					return tx.SetNodeProperty(ctx, id, "s", val(i))
				}); err != nil {
					t.Fatalf("write %d: %v", i, err)
				}
				comp.Purger.Notify()
				revoked = errors.Is(g.CheckSnapshot(s), mvcc.ErrSnapshotTooOld)
			}
			if !revoked && comp.Undo.LiveUndoBytes() <= budget {
				t.Fatalf("live undo %d never passed the %d budget: the test did not reach its condition", comp.Undo.LiveUndoBytes(), budget)
			}
			if !revoked && c.revoked { // the last pass may still be running
				deadline := time.Now().Add(5 * time.Second)
				for !revoked && time.Now().Before(deadline) {
					comp.Purger.Notify()
					time.Sleep(time.Millisecond)
					revoked = errors.Is(g.CheckSnapshot(s), mvcc.ErrSnapshotTooOld)
				}
			}
			if revoked != c.revoked {
				t.Fatalf("revoked = %v, want %v (stats %+v)", revoked, c.revoked, comp.Retention.Stats())
			}
			// The pass that counts a plain reader is one that found nothing else to
			// purge; the writes above may have ended before the first.
			if !c.revocable {
				for deadline := time.Now().Add(5 * time.Second); comp.Retention.Stats().HeldByPlain <= before.HeldByPlain && time.Now().Before(deadline); {
					comp.Purger.Notify()
					time.Sleep(time.Millisecond)
				}
			}
			st := comp.Retention.Stats()
			if c.revoked {
				view.PagedSnapshot() // records the revocation as the view's failure
				if !errors.Is(view.Err(), mvcc.ErrSnapshotTooOld) || st.Revoked <= before.Revoked {
					t.Fatalf("view error %v, revocations %d → %d; want ErrSnapshotTooOld and one more", view.Err(), before.Revoked, st.Revoked)
				}
				// The revoked reader no longer holds history: purge brings the
				// live undo back under the budget.
				deadline := time.Now().Add(10 * time.Second)
				for comp.Undo.LiveUndoBytes() > budget {
					if time.Now().After(deadline) {
						t.Fatalf("live undo %d stays above %d after the revocation", comp.Undo.LiveUndoBytes(), budget)
					}
					comp.Purger.Notify()
					time.Sleep(time.Millisecond)
				}
				return
			}
			if err := view.Err(); err != nil {
				t.Fatalf("unrevoked reader failed: %v", err)
			}
			if !c.revocable && st.HeldByPlain <= before.HeldByPlain {
				t.Fatalf("a plain reader over budget was not counted as holding history (stats %+v)", st)
			}
			// The unrevoked reader still reads its exact before-image.
			pc := g.Kernel().PropertyCursor()
			defer pc.Close()
			if ok, err := pc.InitNode(ctx, view.PagedSnapshot(), id); err != nil || !ok {
				t.Fatalf("node at the old snapshot: %v, %v", ok, err)
			}
			for pc.Next() {
				v, err := pc.Value()
				if err != nil {
					t.Fatal(err)
				}
				if got, _ := v.String(); got != strings.Repeat("a", 4096) {
					t.Fatal("the unrevoked reader lost its before-image")
				}
			}
			g.EndRead(s)
			ended = true
		})
	}
}
