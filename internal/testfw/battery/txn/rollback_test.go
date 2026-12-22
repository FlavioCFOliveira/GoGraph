package txn_test

import (
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// TestRollbackDuel: a random workload with deletes, label changes, relationship
// changes and schema changes between its transactions, half of which roll back
// after a random prefix of their operations. After every rollback the store
// equals the model version before the transaction (model.AssertEqual through
// every read surface); every commit is checked by the driver in lockstep, and
// the storetest epilogue checks the crash-recovered store and runs storecheck.
func TestRollbackDuel(t *testing.T) {
	testfw.Begin(t)
	testfw.Iterate(t, func(t *testing.T, env *testfw.Env) {
		ctx := ctxFor(t)
		r := env.Rand()
		s := storetest.Open[string, int64](t, env, storetest.WithModel())
		d := storetest.Driver(s)
		w := randgen.Workload(r, randgen.WorkloadSpec{Txs: testfw.AtLeast(r, 40), RollbackProb: 0.5, DDLProb: 0.05, MaxValueBytes: 200})
		rolledBack := 0
		for i := range w {
			tx := &w[i]
			if tx.DDL == nil && tx.Rollback && len(tx.Ops) > 1 {
				// A random rollback point: the operations after it never run.
				tx.Ops = tx.Ops[:testfw.IntBetween(r, 1, len(tx.Ops))]
			}
			before := d.Acked()
			if err := d.Apply(ctx, tx); err != nil {
				t.Fatalf("step %d: %v", i, err)
			}
			if tx.DDL != nil || !tx.Rollback {
				continue
			}
			rolledBack++
			if got := d.Acked(); got != before {
				t.Fatalf("step %d: a rolled-back transaction moved the acknowledged version from %d to %d", i, before, got)
			}
			assertModel(ctx, t, s, before, fmt.Sprintf("after the rollback of step %d (%d ops)", i, len(tx.Ops)))
		}
		if rolledBack == 0 {
			t.Fatal("the workload rolled nothing back; the duel checks nothing")
		}
		env.AddNote(fmt.Sprintf("txn.rolledBack=%d", rolledBack))
		closeStore(ctx, t, s)
	})
}
