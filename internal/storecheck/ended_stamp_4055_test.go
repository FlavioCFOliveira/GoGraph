package storecheck

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestStampOfAnEndedTransactionIsSound: a page that was written while a transaction was open
// keeps its id as the stamp of its records after the commit, the close and a reopen. That is
// no defect (storage format §7.4), and the check does not call it one (rmp #4055).
func TestStampOfAnEndedTransactionIsSound(t *testing.T) {
	env := testfw.Begin(t)
	b := simBackend(t, env)
	o := openStore(t, env, b)
	ctx := t.Context()
	if err := o.Paged().Update(ctx, func(tx *paged.Tx[string, int64]) error {
		for range 300 {
			if _, err := tx.CreateNode(ctx, []string{"L"}, nil); err != nil {
				return err
			}
		}
		return o.Paged().Components().Checkpoint.RunOnce(ctx) // writes the pages, and the open id with them
	}); err != nil {
		t.Fatal(err)
	}
	for _, reopened := range []bool{false, true} {
		if reopened {
			o = openStore(t, env, b)
		}
		closeStore(t, o)
		c := inspect(t, b.input())
		ended := 0
		for i := range c.s2.nodes {
			if h := c.s2.nodes[i].slot.Header; h.Stamp >= mvcc.TxIDBase {
				ended++
			}
		}
		t.Logf("reopened %v: %d of %d nodes carry the id of an ended transaction", reopened, ended, len(c.s2.nodes))
		if ended == 0 {
			t.Error("no node carries the id of an ended transaction: the case proves nothing")
		}
		requireOK(t, check(t, b.input(), LevelCrossRef))
	}
}
