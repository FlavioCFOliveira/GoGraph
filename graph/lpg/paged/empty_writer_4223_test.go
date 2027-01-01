package paged_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// atRest waits until purge has nothing left and the log stands still, and returns its insert position.
func atRest(t *testing.T, g *paged.Graph[string, float64]) int64 {
	t.Helper()
	c := g.Components()
	pos, since := int64(-1), time.Now()
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		now := c.WAL.InsertPos()
		if now != pos || c.Purger.Stats().History != 0 || c.Purger.PurgedThrough() < c.Clock.ReadTS() {
			pos, since = now, time.Now()
		}
		if time.Since(since) > 60*time.Millisecond { // three times the wait of purge for quiet
			return pos
		}
		if time.Now().After(end) {
			t.Fatalf("the store does not come to rest: purge %+v", c.Purger.Stats())
		}
	}
}

// TestUnchangedWriteTakesNoWriter_4223: a transaction whose writes change nothing takes no undo stream and no
// commit timestamp, and leaves the insert position of the log where it was. A change after them, in the same
// transaction, commits.
func TestUnchangedWriteTakesNoWriter_4223(t *testing.T) {
	s, id := emptyStore(t)
	ctx, g := t.Context(), s.Graph()
	c := g.Components()
	long := strings.Repeat("k", record.MaxUserKeyShortBytes+1) // it lies in a chain
	var rel uint64
	if err := g.Update(ctx, func(tx *emptyTx) error {
		a, _, err := tx.MergeNode(ctx, "there")
		if err != nil {
			return err
		}
		if _, _, err := tx.MergeNode(ctx, long); err != nil {
			return err
		}
		rel, err = tx.CreateRel(ctx, a, id, "R", 1, []paged.Property{{Key: "k", Value: lpg.Int64Value(1)}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	present := func(tx *emptyTx, key string) error {
		_, created, err := tx.MergeNode(ctx, key)
		if created {
			return errors.New("a node that is there was created")
		}
		return err
	}
	forms := []struct {
		name string
		run  func(tx *emptyTx) error
	}{
		{"the value that is there", func(tx *emptyTx) error { return tx.SetNodeProperty(ctx, id, "k", lpg.Int64Value(1)) }},
		{"the values that are there", func(tx *emptyTx) error {
			return tx.SetNodeProperties(ctx, id, []paged.Property{{Key: "k", Value: lpg.Int64Value(1)}})
		}},
		{"a label the node has", func(tx *emptyTx) error { _, err := tx.AddLabel(ctx, id, "L"); return err }},
		{"labels the node has", func(tx *emptyTx) error { _, err := tx.AddLabels(ctx, id, []string{"L"}); return err }},
		{"a label the node lacks", func(tx *emptyTx) error { _, err := tx.RemoveLabel(ctx, id, "R"); return err }},
		{"a property the node lacks", func(tx *emptyTx) error { _, err := tx.RemoveNodeProperty(ctx, id, "none"); return err }},
		{"the merge of a node", func(tx *emptyTx) error { return present(tx, "there") }},
		{"the merge of a node with a long key", func(tx *emptyTx) error { return present(tx, long) }},
		{"the creation of a node with a key in use", func(tx *emptyTx) error {
			_, created, err := tx.CreateKeyedNode(ctx, "there", []string{"New"}, nil)
			if created {
				return errors.New("a node that is there was created")
			}
			return err
		}},
		{"the value a relationship has", func(tx *emptyTx) error { return tx.SetRelProperty(ctx, rel, "k", lpg.Int64Value(1)) }},
		{"all of them", nil},
	}
	forms[len(forms)-1].run = func(tx *emptyTx) error {
		for _, f := range forms[:len(forms)-1] {
			if err := f.run(tx); err != nil {
				return err
			}
			tx.NextStatement()
		}
		return nil
	}
	for _, end := range []string{"Update", "Commit", "Rollback"} {
		pos := atRest(t, g)
		txs, ts := c.Undo.Stats().Transactions, c.Clock.Allocated()
		for _, f := range forms {
			var err error
			if end == "Update" {
				err = g.Update(ctx, f.run)
			} else {
				var tx *emptyTx
				if tx, err = g.Begin(ctx); err != nil {
					t.Fatal(err)
				}
				err = f.run(tx)
				if id := tx.TxID(); id != 0 || c.Status.Stats().StreamsHeld != 0 {
					t.Errorf("%s: transaction id %#x, %d streams held", f.name, id, c.Status.Stats().StreamsHeld)
				}
				if end == "Commit" {
					err = errors.Join(err, tx.Commit(ctx))
				} else {
					err = errors.Join(err, tx.Rollback(ctx))
				}
			}
			if err != nil {
				t.Errorf("%s, %s: %v", f.name, end, err)
			}
			if n := c.Undo.Stats().Transactions; n != txs {
				t.Errorf("%s, %s: %d undo headers", f.name, end, n-txs)
			}
			if now := c.Clock.Allocated(); now != ts {
				t.Errorf("%s, %s: %d commit timestamps", f.name, end, now-ts)
			}
			if now := c.WAL.InsertPos(); now != pos {
				t.Errorf("%s, %s: %d bytes of log", f.name, end, now-pos)
			}
			txs, ts, pos = c.Undo.Stats().Transactions, c.Clock.Allocated(), c.WAL.InsertPos()
		}
	}
	if w := g.WriteCounts().Writers; w != 0 {
		t.Errorf("%d writers at rest", w)
	}

	big := lpg.StringValue(strings.Repeat("large ", 20000)) // in a chain of its own
	ts, err := g.UpdateTS(ctx, func(tx *emptyTx) error {
		if err := forms[len(forms)-1].run(tx); err != nil {
			return err
		}
		return tx.SetNodeProperty(ctx, id, "big", big)
	})
	if err != nil || ts == 0 {
		t.Fatalf("a change after writes without one: timestamp %d, %v", ts, err)
	}
	if v, _ := s.Graph().Begin(ctx); v != nil {
		defer func() { _ = v.Rollback(context.WithoutCancel(ctx)) }() // read only
		if err := v.SetNodeProperty(ctx, id, "k", lpg.Int64Value(1)); err != nil || v.TxID() != 0 {
			t.Errorf("the value of before the change is not there: %v, transaction id %#x", err, v.TxID())
		}
	}
}

// TestUnchangedWriteStillConflicts_4223: a write of the value, the label or the key that is there is refused
// when a concurrent transaction wrote the item, in flight or committed after the snapshot, also when what
// it wrote is the same. The refused transaction counts as an abort.
func TestUnchangedWriteStillConflicts_4223(t *testing.T) {
	s, id := emptyStore(t)
	ctx, g := t.Context(), s.Graph()
	if err := g.Update(ctx, func(tx *emptyTx) error { _, _, err := tx.MergeNode(ctx, "there"); return err }); err != nil {
		t.Fatal(err)
	}
	// Each peer leaves the item as the other writes it.
	forms := []struct {
		name       string
		peer, same func(tx *emptyTx) error
	}{
		{"value", func(tx *emptyTx) error { return tx.SetNodeProperty(ctx, id, "k", lpg.Int64Value(2)) },
			func(tx *emptyTx) error { return tx.SetNodeProperty(ctx, id, "k", lpg.Int64Value(2)) }},
		{"label", func(tx *emptyTx) error { _, err := tx.AddLabel(ctx, id, "M"); return err },
			func(tx *emptyTx) error { _, err := tx.AddLabel(ctx, id, "M"); return err }},
		{"key", func(tx *emptyTx) error {
			n, ok, err := tx.NodeID(ctx, "there")
			if err != nil || !ok {
				return errors.Join(err, errors.New("no node"))
			}
			if err := tx.DeleteNode(ctx, n); err != nil {
				return err
			}
			_, _, err = tx.MergeNode(ctx, "there")
			return err
		}, func(tx *emptyTx) error { _, _, err := tx.MergeNode(ctx, "there"); return err }},
	}
	for _, f := range forms {
		for _, committed := range []bool{false, true} {
			tx, err := g.Begin(ctx) // its snapshot is older than what the peer does
			if err != nil {
				t.Fatal(err)
			}
			peer, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.peer(peer); err != nil {
				t.Fatal(f.name, err)
			}
			if committed {
				if err := peer.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			before := g.WriteCounts()
			if err := f.same(tx); !errors.Is(err, mvcc.ErrSerializationConflict) {
				t.Errorf("%s, committed %t: %v, want a conflict", f.name, committed, err)
			}
			if tx.TxID() != 0 {
				t.Errorf("%s, committed %t: the refused transaction has become a writer", f.name, committed)
			}
			if err := tx.Commit(ctx); !errors.Is(err, mvcc.ErrSerializationConflict) {
				t.Errorf("%s, committed %t: the commit of the refused transaction: %v, want the conflict", f.name, committed, err)
			}
			after := g.WriteCounts()
			if after.Aborts != before.Aborts+1 || after.Conflicts != before.Conflicts+1 || after.Commits != before.Commits {
				t.Errorf("%s, committed %t: counts went from %+v to %+v, want one abort and one conflict more", f.name, committed, before, after)
			}
			if !committed {
				if err := peer.Rollback(ctx); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

// TestKeyInsertWaitsWithoutTheKey_4223: a transaction that finds that it must write a key, while no undo
// stream is free, waits for one without keeping others from the key: the holder of a stream writes the same
// key and commits. The waiter then finds the node.
func TestKeyInsertWaitsWithoutTheKey_4223(t *testing.T) {
	testfw.Begin(t)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	g := open3973(t, func(o *paged.Options) { o.Streams = 2 })
	status := g.Components().Status
	taken, _, err := status.Begin(ctx, 0) // one of the two, without a slot of the write admission
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := errors.Join(status.Abort(taken, g.Components().Clock.ReadTS()), status.Forget(taken)); err != nil {
			t.Error(err)
		}
	}()
	holder, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.WithoutCancel(ctx)) }() // committed on the passing path
	if _, err := holder.CreateNode(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	type result struct {
		id      uint64
		created bool
		err     error
	}
	out := make(chan result, 1)
	go func() {
		var r result
		r.err = g.Update(ctx, func(tx *paged.Tx[int, int64]) (err error) {
			r.id, r.created, err = tx.MergeNode(ctx, 7)
			return err
		})
		out <- r
	}()
	for status.Stats().AcquireWaits == 0 {
		if ctx.Err() != nil {
			t.Fatal("the merge does not wait for the stream")
		}
		time.Sleep(100 * time.Microsecond)
	}
	id, created, err := holder.MergeNode(ctx, 7)
	if err != nil || !created {
		t.Fatalf("the holder of the stream: created %t, %v", created, err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if r := <-out; r.err != nil || r.created || r.id != id {
		t.Errorf("the merge that waited: node %d, created %t, %v; want node %d of the other transaction", r.id, r.created, r.err, id)
	}
}
