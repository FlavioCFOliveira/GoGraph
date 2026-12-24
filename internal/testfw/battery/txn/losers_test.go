package txn_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// errKilled is the error every filesystem operation returns once the losers
// test killed the store's I/O.
var errKilled = errors.New("txn battery: I/O killed")

// attTxIDs returns the transaction ids the active-transaction table of g
// holds, sorted, in the flag-free form.
func attTxIDs(g *graphT) []uint64 {
	entries, _ := g.Components().ATT.Capture(nil, nil, func() int64 { return 0 })
	ids := make([]uint64, 0, len(entries))
	for _, e := range entries {
		ids = append(ids, flagFree(e.TxID))
	}
	slices.Sort(ids)
	return ids
}

// flagFree strips the implicit and bounded flag bits of a txid.
func flagFree(txid uint64) uint64 { return txid &^ (mvcc.ImplicitTxBit | mvcc.BoundedTxBit) }

// awaitRollbacks waits until the rollback pool of g has ended every rollback
// it was given since the open, and fails the test when one fail-stopped the
// store or the wait exceeds a minute.
func awaitRollbacks(t *testing.T, g *graphT) {
	t.Helper()
	pool := g.Components().Rollback
	deadline := time.Now().Add(time.Minute)
	for {
		st := pool.Stats()
		if st.Failed > 0 {
			t.Fatalf("the rollback pool fail-stopped the store: %+v (%v)", st, pool.Err())
		}
		if st.Queued == 0 && st.Completed+st.Abandoned >= st.Losers+st.HandedOff {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the rollback pool did not drain in a minute: %+v", st)
		}
		time.Sleep(time.Millisecond)
	}
}

// mirrorCommit creates n nodes in one engine transaction and the same nodes in
// the model, and acknowledges the model version (storetest.Store.Ack).
func mirrorCommit(ctx context.Context, t *testing.T, s *storetest.Store[string, int64], n int, tag string) []uint64 {
	t.Helper()
	g, m := s.Graph(), s.Model()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mtx := m.Begin()
	ids := make([]uint64, 0, n)
	for i := range n {
		props := []paged.Property{{Key: "v", Value: value.Int64Value(int64(i))}}
		id, err := tx.CreateNode(ctx, []string{tag}, props)
		if err == nil {
			err = mtx.CreateNode(id, []string{tag}, props)
		}
		if err != nil {
			mtx.Rollback()
			t.Fatal(errors.Join(err, tx.Rollback(ctx)))
		}
		ids = append(ids, id)
	}
	ts, err := tx.CommitTS(ctx)
	if err != nil {
		mtx.Rollback()
		t.Fatalf("commit: %v", err)
	}
	s.Ack(mtx.Commit())
	if err := g.AwaitVisible(ctx, ts); err != nil {
		t.Fatal(err)
	}
	return ids
}

// TestRecoveredLosers: transactions left open by a host crash (F22) are
// exactly the active-transaction table's entries before the crash and the
// recovery's losers after it; the rollback pool drains them, the recovered
// store equals the model of the acknowledged commits only (storetest compares
// at Reopen), and the table is empty once they are rolled back. A read-only
// transaction, a committed one and a rolled-back one are never in the table.
func TestRecoveredLosers(t *testing.T) {
	testfw.Begin(t)
	testfw.Iterate(t, func(t *testing.T, env *testfw.Env) {
		ctx := ctxFor(t)
		r := env.Rand()
		s := storetest.Open[string, int64](t, env, storetest.WithModel(), storetest.WithBackend(storetest.BackendSim))
		var dead atomic.Bool
		s.Faults().FailOn(func(op faultfs.Op) error {
			if op.Kind != faultfs.KindClose && dead.Load() {
				return errKilled
			}
			return nil
		})
		g := s.Graph()
		base := mirrorCommit(ctx, t, s, testfw.IntBetween(r, 8, 32), "Base")

		reader, err := g.Begin(ctx) // read-only: it takes no txid
		if err != nil {
			t.Fatal(err)
		}
		if err := reader.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		gone, err := g.Begin(ctx) // written, then rolled back
		if err != nil {
			t.Fatal(err)
		}
		if err := gone.SetNodeProperty(ctx, base[0], "gone", value.Int64Value(1)); err != nil {
			t.Fatal(errors.Join(err, gone.Rollback(ctx)))
		}
		if err := gone.Rollback(ctx); err != nil {
			t.Fatal(err)
		}

		nOpen := testfw.IntBetween(r, 1, min(6, len(base)))
		perm := r.Perm(len(base))
		open := make([]*txT, 0, nOpen)
		want := make([]uint64, 0, nOpen)
		for i := range nOpen {
			tx, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			open = append(open, tx)
			// Each open transaction writes its own nodes: two explicit
			// writers of one node refuse each other.
			for j := i; j < len(perm); j += nOpen {
				if err := tx.SetNodeProperty(ctx, base[perm[j]], "loser", value.Int64Value(int64(i))); err != nil {
					t.Fatalf("open transaction %d: %v", i, err)
				}
			}
			if r.IntN(2) == 0 {
				if _, err := tx.CreateNode(ctx, []string{"Loser"}, nil); err != nil {
					t.Fatalf("open transaction %d: %v", i, err)
				}
			}
			want = append(want, flagFree(tx.TxID()))
		}
		slices.Sort(want)
		if got := attTxIDs(g); !slices.Equal(got, want) {
			t.Fatalf("active-transaction table holds %x, want the open writers %x", got, want)
		}
		// A commit after the open transactions' records forces them durable,
		// so every one of them is a loser of the crash.
		mirrorCommit(ctx, t, s, 1, "Flush")

		dead.Store(true)
		for _, tx := range open {
			_ = tx.Rollback(ctx) // the I/O is dead: the rollback reaches no disk, only ends the handle
		}
		s.Crash(storetest.CrashHost)
		dead.Store(false)
		if err := s.Reopen(ctx); err != nil {
			t.Fatalf("reopen after the host crash: %v", err)
		}
		g = s.Graph()
		rec := s.Opened().PagedRecovery().Losers
		losers := make([]uint64, 0, len(rec))
		for _, e := range rec {
			losers = append(losers, flagFree(e.TxID))
		}
		slices.Sort(losers)
		if !slices.Equal(losers, want) {
			t.Fatalf("recovery losers %x, want the transactions open at the crash %x", losers, want)
		}
		awaitRollbacks(t, g)
		if st := g.Components().Rollback.Stats(); st.Losers != uint64(len(want)) {
			t.Fatalf("the rollback pool queued %d losers, want %d", st.Losers, len(want))
		}
		if got := attTxIDs(g); len(got) != 0 {
			t.Fatalf("active-transaction table holds %x after every loser rolled back", got)
		}
		assertModel(ctx, t, s, s.Model().Version(), fmt.Sprintf("after %d losers rolled back", len(want)))
		closeStore(ctx, t, s)
	})
}
