package paged_test

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestFarIDsAreAbsent_4052: an id that a caller made up names no node and no relationship,
// however large it is. Each call gives for a far id what it gives for one just past the end,
// never corruption, and the page table does not grow for it.
func TestFarIDsAreAbsent_4052(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g, err := paged.OpenInMemory(ctx, paged.Config[int, float64]{Codec: codec.Int(), Weightless: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := g.Close(ctx); err != nil {
			t.Error(err)
		}
	}()
	var a uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		if a, _, err = tx.MergeNode(ctx, 1); err != nil {
			return err
		}
		_, err := tx.CreateRel(ctx, a, a, "R", 0, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	c := g.Components()
	// The outcome of every call on id, as text; the errors without the id they name.
	calls := func(id uint64) map[string]error {
		out := map[string]error{}
		in := func(name string, f func(tx *paged.Tx[int, float64]) error) {
			tx, err := g.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			out[name] = f(tx)
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
		}
		in("node property", func(tx *paged.Tx[int, float64]) error {
			_, ok, err := tx.View().NodePropertyOf(ctx, graph.NodeID(id), "p")
			if ok {
				t.Errorf("node %d has a property", id)
			}
			return err
		})
		in("set node property", func(tx *paged.Tx[int, float64]) error {
			return tx.SetNodeProperty(ctx, id, "p", value.Int64Value(1))
		})
		in("add label", func(tx *paged.Tx[int, float64]) error { _, err := tx.AddLabel(ctx, id, "L"); return err })
		in("relationship from", func(tx *paged.Tx[int, float64]) error { _, err := tx.CreateRel(ctx, id, a, "R", 0, nil); return err })
		in("relationship to", func(tx *paged.Tx[int, float64]) error { _, err := tx.CreateRel(ctx, a, id, "R", 0, nil); return err })
		in("delete relationship", func(tx *paged.Tx[int, float64]) error { return tx.DeleteRel(ctx, id) })
		in("delete node", func(tx *paged.Tx[int, float64]) error { return tx.DeleteNode(ctx, id) })
		return out
	}
	near := calls(1_000_000)
	for _, id := range []uint64{1 << 38, 1 << 42, record.MaxNodeID} {
		for name, err := range calls(id) {
			if errors.Is(err, store.ErrCorruption) || (err == nil) != (near[name] == nil) {
				t.Errorf("%s with id %d = %v; with an id just past the end: %v", name, id, err, near[name])
			}
		}
	}
	if n := c.Pages.Reserved(); n > 1<<20 {
		t.Errorf("the page table holds %d bytes", n)
	}
	if err := c.Pager.Err(); err != nil {
		t.Errorf("the store has stopped: %v", err)
	}
}
