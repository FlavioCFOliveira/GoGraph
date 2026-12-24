package storecheck

// Regression test of rmp #3736, a product defect the checker found (FINDING
// on rmp #3644): after a host crash that follows a checkpoint taken during
// the workload, recovery left the count store inconsistent — a D or T
// counter one off its recount at level 3, or Close's final count fold
// refused with count.ErrCountInvariant ("negative folded count"). Cause: the
// fold skipped a counter whose new deltas cancelled out without advancing its
// lastChangeTS, so a cancelling pair on both sides of the redo point was
// replayed in part. Measured before the fix with
// GOGRAPH_TEST_SEED=BC04309CC0930D65:239590530E56B070 and
// GOGRAPH_TEST_PIN=ckptinterval=10ms: Close failed within the first three
// iterations in every run. The deterministic form is
// TestCountsFoldCancelledDeltasAcrossRedoPoint in graph/index/count. The
// same reproducer found the stale token-index bits of rmp #3739 and the
// refused reopen with fewer undo streams of rmp #3740; each reopen draws its
// engine options afresh.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// recoveredIterations bounds the crash-recover rounds of the reproducer:
// with the count defect restored (overlay of the pre-fix fold), 10 of 10 runs
// failed by iteration 5.
const recoveredIterations = 15

// TestRecoveredAfterCheckpoint repeats one workload prefix, a host crash and
// a recovery with checkpoints every 10 ms, and requires the recovered store
// to close cleanly and pass level 3.
func TestRecoveredAfterCheckpoint(t *testing.T) {
	env := testfw.Begin(t)
	w := workload(env.Rand(), testfw.AtLeast(env.Rand(), 60))
	cut := testfw.IntBetween(env.Rand(), 1, len(w))
	for it := range recoveredIterations {
		b := simBackend(t, env)
		o := openStore(t, env, b, frequentCheckpoints)
		applyWorkload(t, o, w[:cut])
		b.disk.CrashHost()
		closeCrashed(t, o)
		b.refresh()
		o = openStore(t, env, b, frequentCheckpoints)
		ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
		err := o.CloseCtx(ctx)
		cancel()
		if err != nil {
			t.Fatalf("iteration %d: close of the recovered store: %v", it, err)
		}
		if rep := check(t, b.input(), LevelCrossRef); !rep.OK() {
			t.Fatalf("iteration %d: recovered store inconsistent:\n%s", it, rep)
		}
	}
}
