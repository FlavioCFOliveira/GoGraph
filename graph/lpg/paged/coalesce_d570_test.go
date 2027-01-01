package paged_test

// coalesce_d570_test.go — sprint decision D570 (task 3426): a write over a
// version the writing transaction produced with the same (txid, cid) is
// rewritten in place with no new undo record; a version of an earlier
// statement keeps its before-image, which a cursor of the later statement
// still reads. Before D570 every write appended one UPDATE undo record, so N
// writes of one record in one statement kept N before-images.

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// d570Prop reads property key of node id at snapshot s through the kernel.
func d570Prop(ctx context.Context, t *testing.T, pg *paged.Graph[int, int64], s mvcc.Snapshot, id uint64, key string) (lpg.PropertyValue, bool) {
	t.Helper()
	tok, ok, err := pg.Tokens().Lookup(ctx, record.TokenPropKey, key)
	if err != nil || !ok {
		t.Fatalf("token %q: %v %v", key, ok, err)
	}
	pc := pg.Kernel().PropertyCursor()
	defer pc.Close()
	exists, err := pc.InitNode(ctx, s, id)
	if err != nil || !exists {
		t.Fatalf("node %d at %+v: exists %v, %v", id, s, exists, err)
	}
	found, err := pc.Find(tok)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		return lpg.PropertyValue{}, false
	}
	v, err := pc.Value()
	if err != nil {
		t.Fatal(err)
	}
	return v, true
}

// d570Node creates one committed node carrying x = 0 and returns its id.
func d570Node(ctx context.Context, t *testing.T, pg *paged.Graph[int, int64]) uint64 {
	t.Helper()
	var id uint64
	if err := pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		var err error
		id, err = tx.CreateNode(ctx, []string{"Hot"}, []paged.Property{{Key: "x", Value: lpg.Int64Value(0)}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestD570CoalesceSameStatement: n writes of one node in one statement leave
// one UPDATE undo record (plus the TXHDR) and n-1 undo-less WRITE records;
// the same writes split over statements leave one record per statement, and
// a snapshot of statement 2 taken before its write keeps reading statement
// 1's value after it (statement-start stability, §13.7).
func TestD570CoalesceSameStatement(t *testing.T) {
	ctx := t.Context()
	o := openDurable(t, filepath.Join(t.TempDir(), "db"))
	defer mustCloseOpened(t, o)
	pg := o.Paged()
	u := pg.Components().Undo

	t.Run("one statement", func(t *testing.T) {
		const n = 1000
		id := d570Node(ctx, t, pg)
		before := u.Stats()
		if err := pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			for i := 1; i <= n; i++ {
				if err := tx.SetNodeProperty(ctx, id, "x", lpg.Int64Value(int64(i))); err != nil {
					return err
				}
			}
			// The transaction's own later statement sees the last write.
			tx.NextStatement()
			if v, _ := d570Prop(ctx, t, pg, tx.Snapshot(), id, "x"); v != lpg.Int64Value(n) {
				t.Errorf("own read after the statement: %v, want %d", v, n)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		after := u.Stats()
		if got := after.Records - before.Records; got != 2 {
			t.Errorf("undo records of %d writes in one statement = %d, want 2 (TXHDR + one UPDATE)", n, got)
		}
		if got := after.Overwrites - before.Overwrites; got != n-1 {
			t.Errorf("undo-less WRITE records = %d, want %d", got, n-1)
		}
		if v, _ := d570Prop(ctx, t, pg, mvcc.Snapshot{StartTS: pg.Components().Clock.ReadTS()}, id, "x"); v != lpg.Int64Value(n) {
			t.Errorf("committed value %v, want %d", v, n)
		}
	})

	t.Run("one statement, relationship", func(t *testing.T) {
		const n = 200
		a, b := d570Node(ctx, t, pg), d570Node(ctx, t, pg)
		var rel uint64
		if err := pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			var err error
			rel, err = tx.CreateRel(ctx, a, b, "R", 0, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		before := u.Stats()
		if err := pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			for i := 1; i <= n; i++ {
				if err := tx.SetRelProperty(ctx, rel, "w", lpg.Int64Value(int64(i))); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		after := u.Stats()
		if got := after.Records - before.Records; got != 2 {
			t.Errorf("undo records of %d relationship writes in one statement = %d, want 2", n, got)
		}
		if got := after.Overwrites - before.Overwrites; got != n-1 {
			t.Errorf("undo-less WRITE records = %d, want %d", got, n-1)
		}
	})

	t.Run("statement boundary keeps the before-image", func(t *testing.T) {
		id := d570Node(ctx, t, pg)
		before := u.Stats()
		if err := pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
			if err := tx.SetNodeProperty(ctx, id, "x", lpg.Int64Value(1)); err != nil {
				return err
			}
			tx.NextStatement()
			// A cursor of statement 2, opened before its writes: the
			// statement's snapshot (own writes of earlier statements only).
			s2 := tx.View().PagedSnapshot()
			if err := tx.SetNodeProperty(ctx, id, "x", lpg.Int64Value(2)); err != nil {
				return err
			}
			if err := tx.SetNodeProperty(ctx, id, "x", lpg.Int64Value(3)); err != nil {
				return err
			}
			if v, _ := d570Prop(ctx, t, pg, s2, id, "x"); v != lpg.Int64Value(1) {
				t.Errorf("statement 2's earlier cursor reads %v after the statement's writes, want 1 (statement 1's version)", v)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		after := u.Stats()
		if got := after.Records - before.Records; got != 3 {
			t.Errorf("undo records = %d, want 3 (TXHDR + one UPDATE per statement)", got)
		}
		if got := after.Overwrites - before.Overwrites; got != 1 {
			t.Errorf("undo-less WRITE records = %d, want 1 (statement 2's second write)", got)
		}
	})

	t.Run("rollback restores the value before the statement", func(t *testing.T) {
		id := d570Node(ctx, t, pg)
		tx, err := pg.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 50; i++ {
			if err := tx.SetNodeProperty(ctx, id, "x", lpg.Int64Value(int64(i))); err != nil {
				t.Fatal(err)
			}
		}
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
		if v, _ := d570Prop(ctx, t, pg, mvcc.Snapshot{StartTS: pg.Components().Clock.ReadTS()}, id, "x"); v != lpg.Int64Value(0) {
			t.Errorf("value after rollback %v, want 0", v)
		}
	})
}

// TestD570CoalescedWritesRecover: undo-less WRITE records are redone by
// recovery (a committed transaction keeps its last value) and the loser of a
// crash is rolled back through the one undo record its coalesced writes kept.
func TestD570CoalescedWritesRecover(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	live := filepath.Join(root, "live")
	o := openDurable(t, live)
	pg := o.Paged()
	committed := d570Node(ctx, t, pg)
	loser := d570Node(ctx, t, pg)
	if err := pg.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		for i := 1; i <= 64; i++ {
			if err := tx.SetNodeProperty(ctx, committed, "x", lpg.Int64Value(int64(i))); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	tx, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 64; i++ {
		if err := tx.SetNodeProperty(ctx, loser, "x", lpg.Int64Value(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := pg.Components().WAL.Sync(); err != nil {
		t.Fatal(err)
	}
	img := filepath.Join(root, "img")
	copyStoreDir(t, live, img)
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	mustCloseOpened(t, o)

	r := openDurable(t, img)
	defer mustCloseOpened(t, r)
	rp := r.Paged()
	if rc := rp.Components().Recovery; rc == nil || len(rc.Losers) != 1 {
		t.Fatalf("recovery outcome %+v, want one loser", rc)
	}
	// The loser's rollback runs in the background: a write to its node
	// waits it out, then the committed values are read.
	if err := rp.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		return tx.SetNodeProperty(ctx, loser, "y", lpg.Int64Value(1))
	}); err != nil {
		t.Fatal(err)
	}
	s := mvcc.Snapshot{StartTS: rp.Components().Clock.ReadTS()}
	if v, _ := d570Prop(ctx, t, rp, s, committed, "x"); v != lpg.Int64Value(64) {
		t.Errorf("committed node after recovery: x = %v, want 64", v)
	}
	if v, _ := d570Prop(ctx, t, rp, s, loser, "x"); v != lpg.Int64Value(0) {
		t.Errorf("loser node after recovery: x = %v, want 0 (rolled back)", v)
	}
}
