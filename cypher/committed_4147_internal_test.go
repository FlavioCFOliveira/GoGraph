package cypher

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestInTransactionsEndsAfterItsBatches_4147: a statement that ends with its CALL has done
// everything when the last batch is committed. A context that ends then does not make it fail.
func TestInTransactionsEndsAfterItsBatches_4147(t *testing.T) {
	testfw.Begin(t)
	eng := itxWALEngine(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	eng.inTxBatchCommittedHookForTest = func(k int64) {
		if k == 2 {
			cancel()
		}
	}
	res, err := eng.RunInTx(ctx, "UNWIND range(1, 4) AS i CALL { WITH i CREATE (:B {i: i}) } IN TRANSACTIONS OF 2 ROWS", nil)
	if n := itxCount(t, eng, "MATCH (b:B) RETURN count(b)"); n != 4 {
		t.Fatalf("%d nodes, want 4", n)
	}
	if err != nil {
		// The outer query is asked for a third batch, and may see the end of ctx there. Then the
		// error says how many batches stay.
		if ite, ok := err.(*InTransactionsError); !ok || ite.CommittedBatches != 2 { //nolint:errorlint // the error itself is meant
			t.Fatalf("%v, want both batches in it", err)
		}
		return
	}
	if err := res.Err(); err != nil {
		t.Errorf("the result has the error %v", err)
	}
	if c := res.Counters(); c == nil || c.NodesCreated != 4 {
		t.Errorf("counters %+v", c)
	}
}
