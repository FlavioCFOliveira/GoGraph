package lpg

// column_slot_type_3356_test.go — the per-handle cell read registered with
// internal/reltypeseam (rmp #3356): one relationship's own types, never a
// parallel sibling's.
//
// Layer: short.

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/reltypeseam"
)

func TestSlotCellOfHandle3356(t *testing.T) {
	g := New[string, float64](adjlist.Config{})
	for _, k := range []string{"a", "b", "c"} {
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
	}
	for _, typ := range []string{"C", "A"} {
		if err := g.AddEdgeLabeled("a", "b", 1, typ); err != nil {
			t.Fatalf("AddEdgeLabeled: %v", err)
		}
	}
	if err := g.AddEdgeLabeled("a", "c", 1, "B"); err != nil {
		t.Fatalf("AddEdgeLabeled: %v", err)
	}
	m := g.AdjList().Mapper()
	a, _ := m.Lookup("a")
	b, _ := m.Lookup("b")
	cID, _ := m.Lookup("c")

	// The handles of a's slots, by the type the slot was created with.
	ev := g.ReadAt(nil).EntryView(a)
	byType := map[string]uint64{}
	for i, lab := range ev.Labels {
		lid, ok := decodeSlotLabel(lab)
		if !ok {
			t.Fatalf("slot %d carries no column type", i)
		}
		name, _ := g.reg.Resolve(lid)
		byType[name] = ev.Handles[i]
	}
	if len(byType) != 3 || byType["C"] == 0 || byType["A"] == 0 {
		t.Fatalf("handles by type %v, want three non-zero handles", byType)
	}

	// The cell names the slot's own types through ForEachSlotRelTypeByIDAsOf,
	// the reader the Cypher engine pairs it with.
	read := func(view any, src, dst graph.NodeID, h uint64) ([]string, bool) {
		var out []string
		cell, found := reltypeseam.SlotCellOfHandle(view, src, dst, h)
		if found {
			g.ForEachSlotRelTypeByIDAsOf(src, dst, cell, nil, func(n string) { out = append(out, n) })
		}
		return out, found
	}
	wv := g.WriterView()
	if n := testing.AllocsPerRun(100, func() { _, _ = reltypeseam.SlotCellOfHandle(wv, a, b, byType["C"]) }); n != 0 {
		t.Fatalf("SlotCellOfHandle on a snapshot view allocated %.0f times per call, want 0", n)
	}
	for _, view := range []any{g, g.ReadAt(nil), wv} {
		for _, c := range []struct {
			name     string
			src, dst graph.NodeID
			h        uint64
			want     []string
			found    bool
		}{
			{"C slot", a, b, byType["C"], []string{"C"}, true},
			{"A slot", a, b, byType["A"], []string{"A"}, true},
			{"handle of another pair", a, b, byType["B"], nil, false},
			{"wrong orientation", b, a, byType["C"], nil, false},
			{"handle 0", a, b, 0, nil, false},
			{"B slot", a, cID, byType["B"], []string{"B"}, true},
		} {
			got, found := read(view, c.src, c.dst, c.h)
			if found != c.found || !slices.Equal(got, c.want) {
				t.Fatalf("%T %s: (%v, %v), want (%v, %v)", view, c.name, got, found, c.want, c.found)
			}
		}
	}
}
