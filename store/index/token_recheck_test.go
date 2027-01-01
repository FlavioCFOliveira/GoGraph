package index_test

// token_recheck_test.go — the token-index recheck reads only the slot, the
// version chain and the label section (task 3601), and still filters every
// stale candidate: a deleted node, a removed label, an uncommitted change of
// another transaction, and the same for relationship types.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// bulky returns properties whose encoded body exceeds the inline slot body, so
// the record's body lives in a dynamic run.
func bulky(tag string) []paged.Property {
	props := make([]paged.Property, 0, 8)
	for i := range 8 {
		props = append(props, paged.Property{Key: fmt.Sprintf("k%d", i), Value: value.StringValue(strings.Repeat(tag, 64))})
	}
	return props
}

// ascending returns ids sorted.
func ascending(ids ...uint64) []uint64 {
	slices.Sort(ids)
	return ids
}

func TestTokenRecheck_FiltersStaleNodeEntries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	g := openGraph(t)

	many := make([]string, 0, record.MaxInlineLabels+2)
	many = append(many, "L")
	for i := range record.MaxInlineLabels + 1 {
		many = append(many, fmt.Sprintf("Z%03d", i))
	}
	var inline, dyn, doomed, dropped, chained, later uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		var err error
		create := func(labels []string, props []paged.Property) uint64 {
			if err != nil {
				return 0
			}
			var id uint64
			id, err = tx.CreateNode(ctx, labels, props)
			return id
		}
		inline = create([]string{"L", "M"}, nil)
		dyn = create([]string{"L", "M"}, bulky("d"))
		doomed = create([]string{"L", "M"}, bulky("x"))
		dropped = create([]string{"L", "M"}, bulky("r"))
		chained = create(append([]string{"M"}, many...), bulky("c"))
		later = create([]string{"M"}, bulky("u"))
		return err
	})
	lt, mt := labelToken(ctx, t, g, "L"), labelToken(ctx, t, g, "M")
	x := g.Components().Indexes.Labels()

	// The old view pins the horizon: the candidate bits of the changes below
	// stay set (stale) while it is open, so the recheck alone filters them.
	old := view(ctx, t, g)
	defer old.Close()
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		if err := tx.DeleteNode(ctx, doomed); err != nil {
			return err
		}
		if _, err := tx.RemoveLabel(ctx, dropped, "L"); err != nil {
			return err
		}
		return tx.SetNodeProperty(ctx, dyn, "k0", value.StringValue("moved")) // dyn's body moves to a new run
	})
	for _, id := range []uint64{doomed, dropped} {
		if !bitOf(ctx, t, g, lt, id) {
			t.Fatalf("candidate bit of node %d cleared while an older view is open: the stale case is not exercised", id)
		}
	}

	all := ascending(inline, dyn, doomed, dropped, chained)
	cur := view(ctx, t, g)
	defer cur.Close()
	if got, want := scan(ctx, t, x, lt, 0, 0, old.Snapshot()), all; !slices.Equal(got, want) {
		t.Fatalf("old snapshot, L: %v, want %v", got, want)
	}
	if got, want := scan(ctx, t, x, lt, 0, 0, cur.Snapshot()), ascending(inline, dyn, chained); !slices.Equal(got, want) {
		t.Fatalf("current snapshot, L (deleted and removed filtered): %v, want %v", got, want)
	}
	if got, want := scanAll(ctx, t, x, []uint32{lt, mt}, 0, 0, cur.Snapshot()), ascending(inline, dyn, chained); !slices.Equal(got, want) {
		t.Fatalf("current snapshot, L∧M: %v, want %v", got, want)
	}

	// An in-flight writer: adds L to later, removes L from inline, deletes dyn.
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // rolled back below; a second rollback is a no-op
	if _, err := tx.AddLabel(ctx, later, "L"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.RemoveLabel(ctx, inline, "L"); err != nil {
		t.Fatal(err)
	}
	if err := tx.DeleteNode(ctx, dyn); err != nil {
		t.Fatal(err)
	}
	if got, want := scan(ctx, t, x, lt, 0, 0, tx.Snapshot()), ascending(chained, later); !slices.Equal(got, want) {
		t.Fatalf("own uncommitted snapshot, L: %v, want %v", got, want)
	}
	if got, want := scanAll(ctx, t, x, []uint32{lt, mt}, 0, 0, tx.Snapshot()), ascending(chained, later); !slices.Equal(got, want) {
		t.Fatalf("own uncommitted snapshot, L∧M: %v, want %v", got, want)
	}
	if got, want := scan(ctx, t, x, lt, 0, 0, cur.Snapshot()), ascending(inline, dyn, chained); !slices.Equal(got, want) {
		t.Fatalf("other snapshot during the writer, L: %v, want %v", got, want)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	after := view(ctx, t, g)
	defer after.Close()
	if got, want := scan(ctx, t, x, lt, 0, 0, after.Snapshot()), ascending(inline, dyn, chained); !slices.Equal(got, want) {
		t.Fatalf("after rollback, L: %v, want %v", got, want)
	}
}

func TestTokenRecheck_FiltersStaleRelEntries(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	g := openGraph(t)
	var plain, heavy, doomed uint64
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		a, err := tx.CreateNode(ctx, nil, nil)
		if err != nil {
			return err
		}
		b, err := tx.CreateNode(ctx, nil, nil)
		if err != nil {
			return err
		}
		if plain, err = tx.CreateRel(ctx, a, b, "X", 0, nil); err != nil {
			return err
		}
		if heavy, err = tx.CreateRel(ctx, a, b, "X", 0, bulky("h")); err != nil { // body in a dynamic run
			return err
		}
		doomed, err = tx.CreateRel(ctx, b, a, "X", 0, bulky("d"))
		return err
	})
	lid, ok, err := g.TokenIDs().RelType(ctx, "X")
	if err != nil || !ok {
		t.Fatal(err)
	}
	xt := uint32(lid) + 1
	ti := g.Components().Indexes.RelTypes()
	old := view(ctx, t, g)
	defer old.Close()
	update(ctx, t, g, func(tx *paged.Tx[int, float64]) error {
		if err := tx.SetRelProperty(ctx, heavy, "k0", value.StringValue("moved")); err != nil {
			return err
		}
		return tx.DeleteRel(ctx, doomed)
	})
	cur := view(ctx, t, g)
	defer cur.Close()
	if got, want := scan(ctx, t, ti, xt, 0, 0, old.Snapshot()), ascending(plain, heavy, doomed); !slices.Equal(got, want) {
		t.Fatalf("old snapshot, X: %v, want %v", got, want)
	}
	if got, want := scan(ctx, t, ti, xt, 0, 0, cur.Snapshot()), ascending(plain, heavy); !slices.Equal(got, want) {
		t.Fatalf("current snapshot, X (deleted filtered): %v, want %v", got, want)
	}
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // read and write test transaction; nothing else to release
	if err := tx.DeleteRel(ctx, heavy); err != nil {
		t.Fatal(err)
	}
	if got, want := scan(ctx, t, ti, xt, 0, 0, tx.Snapshot()), ascending(plain); !slices.Equal(got, want) {
		t.Fatalf("own uncommitted delete, X: %v, want %v", got, want)
	}
	if got, want := scan(ctx, t, ti, xt, 0, 0, cur.Snapshot()), ascending(plain, heavy); !slices.Equal(got, want) {
		t.Fatalf("other snapshot during the writer, X: %v, want %v", got, want)
	}
}
