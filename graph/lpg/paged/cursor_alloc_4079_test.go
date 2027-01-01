//go:build !race && !gograph_invariants

package paged_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestLocalCursorsAllocateNothing: a cursor that stays local is not allocated, for as long
// as the compiler inlines the functions that return one (rmp #4079). The race and the
// invariant build do not reuse the pooled state.
func TestLocalCursorsAllocateNothing(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	g := openKeyed(t)
	if _, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "i", Token: "L", PropKey: "v", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatal(err)
	}
	var id uint64
	if err := g.Update(ctx, func(tx tx4079) (err error) {
		if id, err = tx.CreateNode(ctx, []string{"L"}, val4079(1)); err != nil {
			return err
		}
		_, err = tx.CreateRel(ctx, id, id, "R", 0, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)
	s := g.PagedView(snap).(*paged.ReadView[string, int64]).Snapshot()
	k := g.Kernel()
	label, _, err := g.Tokens().Lookup(ctx, record.TokenLabel, "L")
	if err != nil {
		t.Fatal(err)
	}
	key, _, err := g.Tokens().Lookup(ctx, record.TokenPropKey, "v")
	if err != nil {
		t.Fatal(err)
	}
	idx, ok := k.FindIndex(s, index.EntityNode, label, key)
	if !ok {
		t.Fatal("no index")
	}
	one, bound := lpg.Int64Value(1), &index.Bound{Value: lpg.Int64Value(1)}
	for name, read := range map[string]func() bool{
		"node":         func() bool { c := k.NodeCursor(); defer c.Close(); ok, _ := c.Single(ctx, s, id); return ok },
		"relationship": func() bool { c := k.RelCursor(); defer c.Close(); ok, _ := c.Single(ctx, s, 1); return ok },
		"traversal": func() bool {
			c := k.RelTraversalCursor()
			defer c.Close()
			c.Init(ctx, s, id, record.Both, nil)
			return c.Next()
		},
		"property": func() bool { c := k.PropertyCursor(); defer c.Close(); ok, _ := c.InitNode(ctx, s, id); return ok },
		"label scan": func() bool {
			c := k.LabelScanCursor()
			defer c.Close()
			c.InitLabel(ctx, s, label, 0, 0)
			return c.Next()
		},
		"equality seek": func() bool { c := k.IndexSeekCursor(); defer c.Close(); c.SeekEqual(ctx, s, idx, one); return c.Next() },
		"range seek": func() bool {
			c := k.IndexSeekCursor()
			defer c.Close()
			c.SeekRange(ctx, s, idx, bound, nil)
			return c.Next()
		},
	} {
		if !read() {
			t.Errorf("%s: nothing found", name)
		}
		if n := testing.AllocsPerRun(500, func() { read() }); n != 0 {
			t.Errorf("%s: %v allocations for each cursor, want 0", name, n)
		}
	}
}
