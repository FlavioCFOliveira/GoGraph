package relprop_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/relprop"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// TestIndex: a registered index tells the planner its kind and what it is on, and no change of the
// graph concerns it.
func TestIndex(t *testing.T) {
	testfw.Begin(t)
	m := index.NewManager()
	for _, tc := range []struct {
		name, relType, property string
		kind                    relprop.Kind
	}{
		{"hash", "T", "p", relprop.KindHash},
		{"btree", "T", "p", relprop.KindBTree},
		{"lookup", "", "", relprop.KindLookup},
	} {
		if err := m.CreateIndex(tc.name, relprop.New(tc.kind, tc.relType, tc.property)); err != nil {
			t.Fatal(err)
		}
		sub, err := m.GetIndex(tc.name)
		if err != nil {
			t.Fatal(err)
		}
		x := sub.(*relprop.Index)
		relType, property := x.BoundRelationship()
		if x.Kind() != tc.name || x.IndexKind() != tc.kind || relType != tc.relType || property != tc.property {
			t.Errorf("%s: kind %s, %d on %q(%q)", tc.name, x.Kind(), x.IndexKind(), relType, property)
		}
	}
	changes := []index.Change{{Op: index.OpAddEdgeLabel, Node: 1, Dst: 2}, {Op: index.OpSetNodeProperty, Node: 1}}
	if m.Concerns(changes) {
		t.Error("a change concerns a relationship index")
	}
	m.ApplyBatch(changes)
}
