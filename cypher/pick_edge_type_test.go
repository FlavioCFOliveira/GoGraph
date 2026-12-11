package cypher

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// pickEdgeTypeBySet is the selection rule as it stood before rmp #3106 (a set
// of the accepted names, then the first stored label in it), kept as the oracle
// the allocation-free scan must reproduce exactly.
func pickEdgeTypeBySet(stored, accepted []string) string {
	if len(stored) == 0 {
		return ""
	}
	if len(accepted) > 0 {
		set := make(map[string]struct{}, len(accepted))
		for _, a := range accepted {
			set[a] = struct{}{}
		}
		for _, s := range stored {
			if _, ok := set[s]; ok {
				return s
			}
		}
	}
	best := stored[0]
	for _, s := range stored[1:] {
		if s < best {
			best = s
		}
	}
	return best
}

// TestPickEdgeTypeMatchesTheSetRule pins the selection order when several
// accepted types match (the FIRST stored label wins, whatever the accepted
// list's order), the no-match fallback to the smallest stored label, and the
// empty cases.
func TestPickEdgeTypeMatchesTheSetRule(t *testing.T) {
	for _, tc := range []struct {
		stored, accepted []string
		want             string
	}{
		{nil, []string{"A"}, ""},
		{[]string{"B", "A"}, nil, "A"},
		{[]string{"B", "A"}, []string{"A", "B"}, "B"},
		{[]string{"A", "B"}, []string{"B", "A"}, "A"},
		{[]string{"C", "B", "A"}, []string{"A", "B"}, "B"},
		{[]string{"C", "D"}, []string{"A", "B"}, "C"},
		{[]string{"A"}, []string{"A", "A"}, "A"},
		{[]string{"Z", "Y"}, []string{"Q", "R", "S", "T", "U", "V", "W", "X", "Y"}, "Y"},
	} {
		got := pickEdgeType(tc.stored, tc.accepted)
		if got != tc.want || got != pickEdgeTypeBySet(tc.stored, tc.accepted) {
			t.Errorf("pickEdgeType(%v, %v) = %q, want %q (set rule %q)",
				tc.stored, tc.accepted, got, tc.want, pickEdgeTypeBySet(tc.stored, tc.accepted))
		}
	}
	if n := testing.AllocsPerRun(100, func() {
		_ = pickEdgeType([]string{"C", "B"}, []string{"A", "B"})
	}); n != 0 {
		t.Errorf("pickEdgeType allocated %.0f times per call with an accepted list, want 0", n)
	}
}

// TestMultiTypePairTypeIsUnchanged drives the materialiser end to end on a
// Go-API pair carrying two parallel relationships of different types under a
// multi-type pattern. Each relationship surfaces its OWN type, read from its
// slot (rmp #3356): w=1 is B and w=2 is A, whatever the pattern's type order.
// Before #3356 both surfaced the pair-union pick, one type for two
// relationships.
func TestMultiTypePairTypeIsUnchanged(t *testing.T) {
	g := lpg.New[string, float64](adjlist.Config{})
	for _, k := range []string{"h", "t"} {
		if err := g.AddNode(k); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.AddEdgeLabeledWithProperty("h", "t", 1, "B", "w", lpg.Int64Value(1)); err != nil {
		t.Fatal(err)
	}
	if err := g.AddEdgeLabeledWithProperty("h", "t", 1, "A", "w", lpg.Int64Value(2)); err != nil {
		t.Fatal(err)
	}
	e := NewEngine(g)
	stored := g.ReadAt(nil).EdgeLabels("h", "t")
	if len(stored) != 2 {
		t.Fatalf("fixture stored %v, want two types on the pair", stored)
	}
	for _, pattern := range []string{"A|B", "B|A"} {
		query := "MATCH (h)-[r:" + pattern + "]->(t) RETURN r.w AS w, type(r) AS ty ORDER BY w"
		rows := drainRows(t, e, query)
		if want := []string{`w=1|ty="B"`, `w=2|ty="A"`}; !slices.Equal(rows, want) {
			t.Fatalf("%s: rows %v, want %v", query, rows, want)
		}
	}
}
