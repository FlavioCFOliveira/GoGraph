package sim

// paged_mvcc_clock_test.go — the MVCC clock and transaction ids across crashes,
// and undo reclamation by purge (sprint 382 task 3515; replaces the deleted
// MVCC clock-recovery and MVCC substrate families, D561).
//
// TestSimPagedClockAcrossCrashes runs crash/reopen cycles — host, process and
// torn crashes, with and without a checkpoint, with and without an open loser
// transaction — and requires after every recovery:
//
//   - the visible clock at least the newest acknowledged commit timestamp
//     (D597: the post-rollback Clock.Tick is not durable, so that is the
//     property, not equality with the pre-crash clock);
//   - every later commit timestamp above every earlier one;
//   - no transaction id of a writing transaction — committed, rolled back, or
//     a recovered loser — handed out again.
//
// TestSimPagedUndoPurgeBaseline holds a reader open under update and delete
// churn, so the undo grows, then ends it and requires purge to bring the live
// undo bytes back to the pre-churn baseline with no history left to purge.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
)

// commitTracked commits one transaction that creates a keyed node and then
// runs seeded operations, and returns its commit timestamp and txid.
func (w *simWorkload) commitTracked(t *testing.T) (ts, txid uint64) {
	t.Helper()
	ctx := t.Context()
	var next *simModel
	ts, err := w.g.UpdateTS(ctx, func(tx *paged.Tx[string, float64]) error {
		next = w.m.clone()
		key := fmt.Sprintf("k%04d", w.next)
		w.next++
		v := lpg.Int64Value(int64(w.next))
		id, _, err := tx.CreateKeyedNode(ctx, key, []string{"A"}, []paged.Property{{Key: "v", Value: v}})
		if err != nil {
			return err
		}
		next.nodes[key] = &simMNode{id: id, labels: map[string]bool{"A": true}, props: map[string]lpg.PropertyValue{"v": v}}
		for range w.seed.IntN(3) {
			if err := w.op(ctx, tx, next); err != nil {
				return err
			}
		}
		txid = tx.TxID()
		return nil
	})
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if err := w.g.AwaitVisible(ctx, ts); err != nil {
		t.Fatal(err)
	}
	w.m = next
	return ts, txid
}

// beginWriter opens a transaction and makes it write (a property on an
// existing node and a new node), returning it with its txid.
func (w *simWorkload) beginWriter(t *testing.T, tag string) (*paged.Tx[string, float64], uint64) {
	t.Helper()
	ctx := t.Context()
	tx, err := w.g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) }) // ends it if the test fails first; a no-op once ended
	for _, n := range w.m.nodes {
		if err := tx.SetNodeProperty(ctx, n.id, "v", lpg.Int64Value(-1)); err != nil {
			t.Fatal(err)
		}
		break
	}
	if _, _, err := tx.CreateKeyedNode(ctx, tag, []string{"A"}, nil); err != nil {
		t.Fatal(err)
	}
	id := tx.TxID()
	if id == 0 {
		t.Fatal("a writing transaction has no txid")
	}
	return tx, id
}

func TestSimPagedClockAcrossCrashes(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	ctx := t.Context()
	d, w := newSimPagedStore(t, 61, nil)
	rng := NewSeed(610)
	var newest uint64
	txids := map[uint64]string{}
	note := func(id uint64, what string) {
		t.Helper()
		if id == 0 {
			t.Fatalf("%s has no txid", what)
		}
		if prev, dup := txids[id]; dup {
			t.Fatalf("txid %#x handed out twice: %s, then %s", id, prev, what)
		}
		txids[id] = what
	}
	commit := func(cycle, n int) {
		t.Helper()
		for i := range n {
			ts, id := w.commitTracked(t)
			if ts <= newest {
				t.Fatalf("cycle %d: commit timestamp %d not above the newest acknowledged %d", cycle, ts, newest)
			}
			newest = ts
			note(id, fmt.Sprintf("cycle %d commit %d", cycle, i))
		}
	}
	cycles := []struct {
		mode              simCrashMode
		checkpoint, loser bool
	}{
		{simCrashHost, false, false},
		{simCrashProcess, true, false},
		{simCrashTorn, true, true},
		{simCrashHost, true, true},
		{simCrashProcess, false, true},
		{simCrashTorn, false, false},
	}
	for ci, c := range cycles {
		if rt := w.g.Components().Clock.ReadTS(); rt < newest {
			t.Fatalf("cycle %d: recovered clock %d below the newest acknowledged commit %d", ci, rt, newest)
		}
		commit(ci, 4)
		rb, id := w.beginWriter(t, fmt.Sprintf("rolled-back-%d", ci))
		note(id, fmt.Sprintf("cycle %d rollback", ci))
		if err := rb.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if c.checkpoint {
			checkpointSim(t, w.g)
		}
		commit(ci, 2)
		var loser *paged.Tx[string, float64]
		if c.loser {
			loser, id = w.beginWriter(t, fmt.Sprintf("loser-%d", ci))
			note(id, fmt.Sprintf("cycle %d loser", ci))
		}
		if c.loser || c.mode == simCrashTorn {
			writeBackDirty(t, w.g) // forces the loser's WAL records out, and pages to tear
		}
		torn := crashSim(t, d, c.mode, rng)
		if loser != nil {
			_ = loser.Rollback(context.Background()) // the store is dead; only releases the transaction
		}
		closeCrashed(t, w.g)
		reopenRecovered(t, d, w)
		rec := w.g.Components().Recovery
		t.Logf("cycle %d (%s, checkpoint %v, loser %v, %d pages torn): newest ack %d, recovered clock %d, losers %d",
			ci, c.mode, c.checkpoint, c.loser, torn, newest, w.g.Components().Clock.ReadTS(), len(rec.Losers))
		if c.loser && len(rec.Losers) == 0 {
			t.Fatalf("cycle %d: recovery found no loser for the open transaction", ci)
		}
	}
	if rt := w.g.Components().Clock.ReadTS(); rt < newest {
		t.Fatalf("final recovered clock %d below the newest acknowledged commit %d", rt, newest)
	}
	commit(len(cycles), 3)
	closeClean(t, w.g)
}

func TestSimPagedUndoPurgeBaseline(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	ctx := t.Context()
	d, w := newSimPagedStore(t, 62, nil)
	w.commit(t, 10)
	c := w.g.Components()
	// settle waits until purge has no history left and returns the live undo.
	settle := func(what string) int64 {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for {
			c.Purger.Notify()
			st := c.Purger.Stats()
			if st.History == 0 && st.LagTS == 0 {
				return c.Undo.LiveUndoBytes()
			}
			if err := c.Purger.Err(); err != nil {
				t.Fatalf("%s: purge failed: %v", what, err)
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: purge history %d, lag %d after 20 s", what, st.History, st.LagTS)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	base := settle("baseline")

	reader, err := w.g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Rollback(context.Background()) }) // ends the reader if the test fails first
	keys := make([]string, 0, len(w.m.nodes))
	for k := range w.m.nodes {
		keys = append(keys, k)
	}
	var peak int64
	for i := range 120 {
		var next *simModel
		if err := w.g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			next = w.m.clone()
			k := keys[i%len(keys)]
			v := lpg.StringValue(fmt.Sprintf("%0600d", i))
			if err := tx.SetNodeProperty(ctx, next.nodes[k].id, "s", v); err != nil {
				return err
			}
			next.nodes[k].props["s"] = v
			tmp := fmt.Sprintf("tmp%04d", i)
			id, _, err := tx.CreateKeyedNode(ctx, tmp, []string{"T"}, nil)
			if err != nil {
				return err
			}
			next.nodes[tmp] = &simMNode{id: id, labels: map[string]bool{"T": true}, props: map[string]lpg.PropertyValue{}}
			if i > 0 {
				old := fmt.Sprintf("tmp%04d", i-1)
				if err := tx.DeleteNode(ctx, next.nodes[old].id); err != nil {
					return err
				}
				delete(next.nodes, old)
			}
			return nil
		}); err != nil {
			t.Fatalf("churn %d: %v", i, err)
		}
		w.m = next
		peak = max(peak, c.Undo.LiveUndoBytes())
	}
	if peak <= base {
		t.Fatalf("live undo never grew above the %d-byte baseline while a reader held it (peak %d): the test is vacuous", base, peak)
	}
	if st := c.Purger.Stats(); st.History == 0 {
		t.Fatal("no purge history held by the open reader: the test is vacuous")
	}
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	after := settle("after the reader ended")
	t.Logf("live undo: baseline %d, peak %d, after purge %d bytes", base, peak, after)
	if after > base {
		t.Fatalf("live undo %d bytes after purge, above the %d-byte baseline", after, base)
	}
	checkSimGraph(t, w.g, w.m)
	d.CrashHost()
	closeCrashed(t, w.g)
	reopenRecovered(t, d, w)
	closeClean(t, w.g)
}
