package storecheck

// Reproducer of a product defect the checker found (FINDING on rmp #3644):
// after a host crash that follows a checkpoint taken during the workload,
// recovery leaves the count store inconsistent — a D or T counter one off
// its recount at level 3, or Close's final count fold refused with
// count.ErrCountInvariant ("negative folded count"). Measured with
// GOGRAPH_TEST_SEED=BC04309CC0930D65:239590530E56B070 and
// GOGRAPH_TEST_PIN=ckptinterval=10ms: Close failed at iteration 0 in 5 of 5
// runs; with ckptinterval=1000h,ckptwal=1024MiB (no checkpoint during the
// workload) 60 of 60 iterations passed.
//
// Layer: gated by testfw.AwaitsFix until the defect is fixed.

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// recoveredIterations bounds the crash-recover rounds of the reproducer.
const recoveredIterations = 60

// TestRecoveredAfterCheckpoint repeats one workload prefix, a host crash and
// a recovery with checkpoints every 10 ms, and requires the recovered store
// to close cleanly and pass level 3.
func TestRecoveredAfterCheckpoint(t *testing.T) {
	testfw.AwaitsFix(t, "rmp #3736: count store drifts after host-crash recovery past a checkpoint")
	env := testfw.Begin(t)
	w := workload(env.Rand(), testfw.AtLeast(env.Rand(), 60))
	cut := testfw.IntBetween(env.Rand(), 1, len(w))
	frequent := func(o *paged.Options) { o.CheckpointInterval = 10 * time.Millisecond }
	for it := range recoveredIterations {
		b := simBackend(t, env)
		o := openStore(t, env, b, frequent)
		applyWorkload(t, o, w[:cut])
		b.disk.CrashHost()
		closeCrashed(t, o)
		b.refresh()
		o = openStore(t, env, b, frequent)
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
