package index_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestPurgeWhileTheHeadRollsBack: purge of an old version reads the newest version of the node,
// and the transaction that wrote it is rolled back to its end before purge looks at its state.
// The entries of the old version have to go all the same: nothing looks at them again.
func TestPurgeWhileTheHeadRollsBack(t *testing.T) {
	testfw.Begin(t)
	ctx, dir := t.Context(), filepath.Join(t.TempDir(), "s")
	o := openDisk(t, dir)
	g := o.Paged()
	c := g.Components()
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "x", Token: "L", PropKey: "v", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.CreateConstraint(ctx, paged.ConstraintSpec{Name: "cu", Token: "L", PropKey: "u", Entity: record.SchemaNodes, Kind: index.ConstraintUnique}); err != nil {
		t.Fatal(err)
	}
	var id uint64
	set := func(v int64) func(tx *paged.Tx[int, float64]) error {
		return func(tx *paged.Tx[int, float64]) error {
			return errors.Join(tx.SetNodeProperty(ctx, id, "v", value.Int64Value(v)), tx.SetNodeProperty(ctx, id, "u", value.Int64Value(v)))
		}
	}
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) (err error) {
		id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "v", Value: value.Int64Value(1)}, {Key: "u", Value: value.Int64Value(1)}})
		return err
	})
	hold := view(ctx, t, g)
	update(ctx, t, g, set(2)) // its purge has to remove the entries of 1
	ts := c.Clock.ReadTS()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.SetNodeProperty(ctx, id, "w", value.Int64Value(3)); err != nil { // no index has it: the rollback needs no stripe
		t.Fatal(err)
	}
	var once sync.Once
	rolledBack := false
	index.SetHeadHookForTest(c.Indexes, func(n uint64) {
		if n != id {
			return
		}
		once.Do(func() {
			done := make(chan error, 1)
			go func() { done <- tx.Rollback(context.WithoutCancel(ctx)) }()
			select {
			case err := <-done:
				st, _ := c.Status.Resolve(tx.TxID())
				rolledBack = err == nil && st == mvcc.StatusAborted
			case <-time.After(10 * time.Second):
			}
		})
	})
	hold.Close()
	awaitPurged(t, g, ts)
	index.SetHeadHookForTest(c.Indexes, nil)
	if !rolledBack {
		t.Fatal("the transaction did not roll back while purge held the head: the case is not tested")
	}
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { _, err := tx.CreateNode(ctx, nil, nil); return err })
	drainPurge(t, g)
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
	rep, err := storecheck.Check(ctx, storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: dir}, storecheck.LevelCrossRef)
	if err != nil || !rep.OK() {
		t.Errorf("the closed store: %v, %v", rep, err)
	}
}
