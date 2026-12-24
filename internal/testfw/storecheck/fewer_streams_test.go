package storecheck

// Regression test of rmp #3740 (FINDING 6868 on rmp #3736): a store that
// crashed with write transactions in flight on undo streams above the stream
// count of the next open was refused by recovery with
// mvcc.ErrCommitStatusCorrupt ("loser … on stream s, table serves n"). The
// stream count is an open option (storage format §13.2); recovery now covers
// every stream that holds a loser or unpurged history and hands only the
// configured streams to new transactions.

import (
	"context"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestReopenWithFewerStreamsRollsBackLosers crashes a store opened with 64
// undo streams while three write transactions are in flight — on streams 0,
// 1 and 2: one ownership word, lowest free stream first — and reopens it
// with one stream. The open succeeds, covers the losers' streams, serves one,
// rolls the losers back, accepts a write, and the closed store passes level
// 3.
func TestReopenWithFewerStreamsRollsBackLosers(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	b := simBackend(t, env)
	streams := func(n int) func(*paged.Options) {
		return func(o *paged.Options) {
			o.Streams = n
			o.MemoryBudgetBytes = 0 // admission limit = streams: three writers in flight at once
			o.CheckpointInterval = time.Hour
		}
	}
	o := openStore(t, env, b, streams(64))
	pg := o.Paged()
	txs := make([]*paged.Tx[string, int64], 3)
	for i := range txs {
		tx, err := pg.Begin(ctx)
		if err != nil {
			t.Fatalf("Begin: %v", err)
		}
		if _, err := tx.CreateNode(ctx, []string{"L"}, nil); err != nil {
			t.Fatalf("in-flight write %d: %v", i, err)
		}
		txs[i] = tx
	}
	// A commit makes the WAL durable through its COMMIT record, the
	// in-flight writes' records with it: they are losers after the crash.
	if err := pg.Update(ctx, func(tx *paged.Tx[string, int64]) error {
		_, err := tx.CreateNode(ctx, []string{"L"}, nil)
		return err
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	b.disk.CrashHost()
	for _, tx := range txs {
		rctx, cancel := context.WithTimeout(ctx, closeTimeout)
		_ = tx.Rollback(rctx) // the crashed disk fails the rollback's I/O: an error is expected
		cancel()
	}
	closeCrashed(t, o)
	b.refresh()

	o = openStore(t, env, b, streams(1))
	high := 0
	for _, e := range o.PagedRecovery().Losers {
		high = max(high, mvcc.TxIDStream(e.TxID))
	}
	if high < 1 {
		t.Fatalf("no loser above stream 0 (losers %+v): the scenario was not reached", o.PagedRecovery().Losers)
	}
	st := o.Paged().Components().Status
	if st.Streams() <= high || st.Serving() != 1 {
		t.Fatalf("commit-status table covers %d streams and serves %d, want > %d and 1", st.Streams(), st.Serving(), high)
	}
	if err := o.Paged().Update(ctx, func(tx *paged.Tx[string, int64]) error {
		_, err := tx.CreateNode(ctx, []string{"L"}, nil)
		return err
	}); err != nil {
		t.Fatalf("write after the reopen: %v", err)
	}
	closeStore(t, o)
	requireOK(t, check(t, b.input(), LevelCrossRef))
}
