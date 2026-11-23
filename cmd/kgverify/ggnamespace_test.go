package main

import (
	"strings"
	"testing"
)

// curatedModel documents one curated label and one curated edge form, so any
// other label or edge type in a reply counts as undocumented.
func curatedModel() *model {
	return &model{
		labels:    map[string]struct{}{"Function": {}},
		edgeTypes: map[string]struct{}{"CALLS": {}},
		edgeForms: map[edgeForm]struct{}{{Src: "Function", Type: "CALLS", Dst: "Function"}: {}},
	}
}

func resultOf(t *testing.T, a *auditor, id string) result {
	t.Helper()
	for _, r := range a.results {
		if r.ID == id {
			return r
		}
	}
	t.Fatalf("check %s was not recorded", id)
	return result{}
}

func assertNoGG(t *testing.T, r result) {
	t.Helper()
	for _, v := range r.Violations {
		if strings.Contains(v, "GG") {
			t.Errorf("%s counts the gg namespace: %s", r.ID, v)
		}
	}
}

// TestGGNamespaceIsNotCounted is the regression test for rmp #3145: the gg
// skill's nodes (GG* labels) and relationships (GG_* types) reached the
// label-undocumented and edge-type-undocumented checks and failed ci-kg-verify.
// The replies below go through the same filter graphQuery applies, then through
// the real decoders and checks; only curated-KG defects may be counted.
func TestGGNamespaceIsNotCounted(t *testing.T) {
	labelReply := &rows{
		Columns: []string{"labels", "n"},
		Rows: [][]any{
			{[]any{"Function"}, float64(10)},
			{[]any{"Orphan"}, float64(2)},             // curated, undocumented: counted
			{[]any{"GGNode"}, float64(78144)},         // gg: never counted
			{[]any{"GGTri"}, float64(27514)},          // gg: never counted
			{[]any{"Function", "GGMeta"}, float64(1)}, // a node bearing a gg label is a gg node
		},
	}
	edgeReply := &rows{
		Columns: []string{"src", "type", "dst", "n"},
		Rows: [][]any{
			{[]any{"Function"}, "CALLS", []any{"Function"}, float64(5)},
			{[]any{"Function"}, "CALLS", []any{"Orphan"}, float64(1)},  // off-model: counted
			{[]any{"Function"}, "USES", []any{"Function"}, float64(1)}, // undocumented: counted
			{[]any{"GGNode"}, "GG_REL", []any{"GGNode"}, float64(1849560)},
			{[]any{"Function"}, "GG_REL", []any{"Function"}, float64(1)}, // gg relationship type
			{[]any{"GGNode"}, "CALLS", []any{"Function"}, float64(1)},    // touches a gg node
		},
	}
	for _, r := range []*rows{labelReply, edgeReply} {
		if err := excludeGGNamespace(r); err != nil {
			t.Fatalf("excludeGGNamespace: %v", err)
		}
	}

	counts := labelCountsFrom(labelReply)
	if counts["Function"] != 10 {
		t.Errorf("Function count = %d, want 10 (the node also labelled GGMeta must be dropped)", counts["Function"])
	}

	a := &auditor{mdl: curatedModel()}
	base := &baseline{}
	a.checkLabels(counts, base)
	a.checkEdges(edgeShapesFrom(edgeReply), base)

	for id, want := range map[string]int{
		checkLabelUndoc:    1,
		checkEdgeTypeUndoc: 1,
		checkEdgeOffModel:  1,
	} {
		r := resultOf(t, a, id)
		if r.Actual != want {
			t.Errorf("%s = %d, want %d; violations %q", id, r.Actual, want, r.Violations)
		}
		assertNoGG(t, r)
	}
}

// TestExcludeGGNamespaceRejectsReplyWithoutLabels pins the guard that keeps the
// exclusion in one place: a query whose reply carries no label column could
// count gg nodes unseen, so it must fail rather than pass through.
func TestExcludeGGNamespaceRejectsReplyWithoutLabels(t *testing.T) {
	r := &rows{Columns: []string{"id", "status"}, Rows: [][]any{{float64(1), "DOING"}}}
	if err := excludeGGNamespace(r); err == nil {
		t.Fatal("a reply with rows and no label column was accepted")
	}
	empty := &rows{Columns: []string{"id"}}
	if err := excludeGGNamespace(empty); err != nil {
		t.Fatalf("an empty reply was rejected: %v", err)
	}
}

func TestGGNamespacePrefixes(t *testing.T) {
	for _, tc := range []struct {
		s           string
		label, rtyp bool
	}{
		{"GGNode", true, false},
		{"GG_REL", true, true},
		{"GoGraph", false, false},
		{"Function", false, false},
		{"gGNode", false, false},
		{"CALLS", false, false},
	} {
		if got := isGGLabel(tc.s); got != tc.label {
			t.Errorf("isGGLabel(%q) = %t, want %t", tc.s, got, tc.label)
		}
		if got := isGGRelType(tc.s); got != tc.rtyp {
			t.Errorf("isGGRelType(%q) = %t, want %t", tc.s, got, tc.rtyp)
		}
	}
}
