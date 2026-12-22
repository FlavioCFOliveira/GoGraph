package count_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestCountsFoldCancelledDeltasAcrossRedoPoint is the regression test of rmp
// #3736: two commits whose deltas on one counter cancel out, the first
// appended before a checkpoint's redo point and the second after it but
// published before the fold. Recovery replays only the second COMMIT, so the
// fold must advance the entry's lastChangeTS past both even though the count
// does not change; otherwise the replay applies the second delta alone and
// the recovered counter is one off (below zero for a counter at 0, which
// fails the next fold with ErrCountInvariant).
func TestCountsFoldCancelledDeltasAcrossRedoPoint(t *testing.T) {
	for _, tc := range []struct {
		name          string
		base          int64 // folded before the pair, at ts 5
		before, after int64 // the pair: ts 8 before the redo point, ts 9 after
	}{
		{"up then down from zero", 0, 1, -1},
		{"down then up", 1, -1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			ctx := t.Context()
			r := newRig(t)
			k := count.DegreeSumKey(1, 1, count.DirOut) // D(label 1, type 1, OUT), the counter of the reproduction
			if tc.base != 0 {
				r.apply(t, 0, 5, k, tc.base)
				r.clock.RatchetTo(5)
				if err := r.c.Fold(ctx, 5); err != nil {
					t.Fatal(err)
				}
			}
			r.apply(t, 0, 8, k, tc.before)
			r.apply(t, 1, 9, k, tc.after)
			r.clock.RatchetTo(9)
			if err := r.c.Fold(ctx, 9); err != nil {
				t.Fatal(err)
			}
			folds := r.c.Stats().Folds
			if err := r.c.Fold(ctx, 9); err != nil {
				t.Fatal(err)
			}
			if got := r.c.Stats().Folds; got != folds {
				t.Fatalf("a fold with nothing new wrote %d entries", got-folds)
			}

			// Crash: the RAM log is lost, the folded entry kept; recovery
			// replays the COMMIT after the redo point only.
			r.reopen(t)
			if err := r.c.Replay(ctx, commitView(t, 9, map[count.Key]int64{k: tc.after})); err != nil {
				t.Fatal(err)
			}
			r.check(t, "recovered", k, []read{{9, tc.base, true}})
			if err := r.c.Fold(ctx, 9); err != nil {
				t.Fatalf("fold after recovery: %v", err)
			}
			r.reopen(t)
			r.check(t, "folded after recovery", k, []read{{9, tc.base, true}})
		})
	}
}
