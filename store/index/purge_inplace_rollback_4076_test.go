package index_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestPurgeWhileAnInPlaceWriteRollsBack: the second write of a statement changes the version of
// the first one in place and moves its properties to a chain. The rollback frees that chain before
// it replaces the version, and purge of an older version reads the newest one just then. That is
// no damage: purge goes on, and the store too (rmp #4076).
func TestPurgeWhileAnInPlaceWriteRollsBack(t *testing.T) {
	testfw.Begin(t)
	ctx, dir := t.Context(), filepath.Join(t.TempDir(), "s")
	o := openDisk(t, dir)
	g := o.Paged()
	c := g.Components()
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "x", Token: "L", PropKey: "v", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatal(err)
	}
	var id uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) (err error) {
		id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "v", Value: value.Int64Value(1)}})
		return err
	})
	hold := view(ctx, t, g)
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error { return tx.SetNodeProperty(ctx, id, "v", value.Int64Value(2)) })
	ts := c.Clock.ReadTS()

	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	writeInPlace4076(ctx, t, tx, c, id)
	var once sync.Once
	freed, rolledBack := false, make(chan error, 1)
	index.SetHeadHookForTest(c.Indexes, func(n uint64) {
		if n != id {
			return
		}
		once.Do(func() {
			f := latch4076(ctx, t, c, id)
			go func() {
				defer c.Frames.SharedRelease(f)
				busy := c.Purger.Stats().Busy
				for end := time.Now().Add(10 * time.Second); c.Purger.Stats().Busy == busy && c.Purger.Err() == nil && time.Now().Before(end); {
					time.Sleep(time.Millisecond)
				}
			}()
			go func() { rolledBack <- tx.Rollback(context.WithoutCancel(ctx)) }()
			for end := time.Now().Add(10 * time.Second); !freed && time.Now().Before(end); time.Sleep(time.Millisecond) {
				named, readable := chain4076(ctx, t, c, id)
				freed = named && !readable
			}
		})
	})
	hold.Close()
	awaitPurged(t, g, ts)
	index.SetHeadHookForTest(c.Indexes, nil)
	if !freed {
		t.Fatal("the chain was not freed while purge held the newest version: the case is not tested")
	}
	if err := <-rolledBack; err != nil {
		t.Fatal(err)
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

// TestUniqueWhileAnInPlaceWriteRollsBack: a writer that asks for a UNIQUE value reads the newest
// version of the node that holds it just then. It waits for the rollback and is refused by the
// constraint; it does not report damage.
func TestUniqueWhileAnInPlaceWriteRollsBack(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	o := openDisk(t, filepath.Join(t.TempDir(), "s"))
	g := o.Paged()
	c := g.Components()
	if _, err := g.CreateConstraint(ctx, paged.ConstraintSpec{Name: "cu", Token: "L", PropKey: "v", Entity: record.SchemaNodes, Kind: index.ConstraintUnique}); err != nil {
		t.Fatal(err)
	}
	var id uint64
	create := func(tx *paged.Tx[int, float64]) (err error) {
		id, err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "v", Value: value.Int64Value(1)}})
		return err
	}
	update(ctx, t, g, create)
	holder := id
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	writeInPlace4076(ctx, t, tx, c, holder)
	f := latch4076(ctx, t, c, holder)
	rolledBack, refused := make(chan error, 1), make(chan error, 1)
	go func() { rolledBack <- tx.Rollback(context.WithoutCancel(ctx)) }()
	freed := false
	for end := time.Now().Add(10 * time.Second); !freed && time.Now().Before(end); time.Sleep(time.Millisecond) {
		named, readable := chain4076(ctx, t, c, holder)
		freed = named && !readable
	}
	go func() { refused <- g.Update(ctx, create) }()
	select {
	case err := <-refused:
		t.Errorf("the writer did not wait for the rollback: %v", err)
		refused <- err
	case <-time.After(50 * time.Millisecond):
	}
	c.Frames.SharedRelease(f)
	if err := <-rolledBack; err != nil || !freed {
		t.Fatalf("rollback: %v; the chain was freed before the version: %v", err, freed)
	}
	if err := <-refused; !errors.Is(err, index.ErrConstraintViolation) {
		t.Errorf("a second node with the value: %v, want %v", err, index.ErrConstraintViolation)
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
}

// writeInPlace4076 changes node id twice in one statement of tx. The second write changes the
// version of the first in place, without an undo record, and moves the properties to a chain.
func writeInPlace4076(ctx context.Context, t *testing.T, tx *paged.Tx[int, float64], c *paged.Components, id uint64) {
	t.Helper()
	if err := tx.SetNodeProperty(ctx, id, "w", value.Int64Value(3)); err != nil { // no index has it: the rollback needs no stripe
		t.Fatal(err)
	}
	many := make([]paged.Property, 0, 30)
	for i := range 30 {
		many = append(many, paged.Property{Key: fmt.Sprint("w", i), Value: value.StringValue(strings.Repeat("w", 500))})
	}
	if err := tx.SetNodeProperties(ctx, id, many); err != nil {
		t.Fatal(err)
	}
	if named, readable := chain4076(ctx, t, c, id); !named || !readable {
		t.Fatalf("the properties are not in a chain (%v, %v): the case is not tested", named, readable)
	}
}

// latch4076 takes a shared latch on the page of node id. Others can read the newest version, and
// a rollback cannot replace it, until the caller releases the frame.
func latch4076(ctx context.Context, t *testing.T, c *paged.Components, id uint64) uint32 {
	t.Helper()
	page, _, _ := record.NodeLocation(id)
	f, err := c.Pager.Fault(ctx, pagefile.FileKindNodes, page)
	if err == nil {
		err = c.Frames.SharedAcquire(ctx, f)
	}
	if err != nil {
		t.Error(err)
	}
	return f
}

// chain4076 says whether the newest version of node id names a chain with its properties, and
// whether that can be read.
func chain4076(ctx context.Context, t *testing.T, c *paged.Components, id uint64) (named, readable bool) {
	t.Helper()
	var buf record.NodeBuffer
	nr, err := c.Nodes.Read(ctx, id, &buf)
	if err != nil {
		t.Error(err)
		return false, false
	}
	b, err := nr.Parse(c.Nodes.EntryBytes())
	if err != nil {
		t.Error(err)
		return false, false
	}
	ref, ok := b.PropsChain()
	if !ok {
		return false, false
	}
	_, err = c.Chains.ReadChain(ctx, ref, id, nil)
	return true, err == nil
}
