package record_test

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestSlotUnchangedSince checks the slot re-check of the label probe (task
// 3604): while the node page is unchanged the copy's optimistic version
// answers without a new copy; a write to another slot of the same page
// invalidates the version but not the slot, so the fallback copy reports the
// slot unchanged; a write to the node itself reports it changed.
func TestSlotUnchangedSince(t *testing.T) {
	ctx := t.Context()
	cfg := paged.Config[int, float64]{Codec: txn.NewIntCodec(), Weightless: true}
	g, err := paged.OpenInMemory(ctx, cfg, &paged.Options{PageCacheBytes: 8 << 20})
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	var a, b uint64
	if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		if a, err = tx.CreateNode(ctx, []string{"L"}, nil); err != nil {
			return err
		}
		b, err = tx.CreateNode(ctx, []string{"L"}, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	pa, _, _ := record.NodeLocation(a)
	if pb, _, _ := record.NodeLocation(b); pa != pb {
		t.Fatalf("nodes %d and %d on pages %d and %d; want one page", a, b, pa, pb)
	}
	nodes := g.Components().Nodes
	check, err := record.SlotCheck(ctx, nodes, a)
	if err != nil {
		t.Fatal(err)
	}
	expect := func(what string, wantSame, wantByVersion bool) {
		t.Helper()
		same, byVersion, err := check()
		if err != nil || same != wantSame || byVersion != wantByVersion {
			t.Fatalf("%s: same %v, by version %v, err %v; want %v, %v", what, same, byVersion, err, wantSame, wantByVersion)
		}
	}
	expect("page untouched", true, true)
	set := func(id uint64) {
		t.Helper()
		if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
			return tx.SetNodeProperty(ctx, id, "p", value.Int64Value(1))
		}); err != nil {
			t.Fatal(err)
		}
	}
	set(b)
	expect("another slot of the page written", true, false)
	set(a)
	expect("the node written", false, false)
}
