package cypher

// apply_rebase_steps_3350_internal_test.go — rmp #3350: the Apply-arm rebase
// ([shiftApplyMetaColumns]) shifted the steps of a named fixed-length path
// (pathVarChain) in place, so every holder sharing the entry's steps slice — a
// scope snapshot or a projection closure taken while the arm was built — saw the
// shifted columns. The rebase must shift a copy.
//
// Layer: short.

import (
	"slices"
	"testing"
)

func TestShiftApplyMetaColumns_PathChainStepsCopied_3350(t *testing.T) {
	t.Parallel()
	steps := []pathChainStep{
		{edgeType: "S", srcCol: 0, edgeCol: 1, dstCol: 2},
		{edgeType: "S", srcCol: 2, edgeCol: 3, dstCol: 4},
	}
	want := slices.Clone(steps)
	bopts := &buildOpts{pathVarChain: map[string]pathChainInfo{
		"p": {steps: steps, leadingCol: 0},
		"q": {steps: []pathChainStep{{srcCol: 7, edgeCol: 8, dstCol: 9}}, leadingCol: 7},
	}}
	// A holder of the pre-rebase entry, as a scope snapshot keeps it.
	held := bopts.pathVarChain["p"]

	const outerWidth = 3
	// q existed before the arm was built, so the rebase leaves it alone.
	shiftApplyMetaColumns(bopts, outerWidth, nil, map[string]struct{}{"q": {}}, nil, nil, 0)

	if !slices.Equal(held.steps, want) {
		t.Fatalf("pre-rebase steps mutated by the rebase: got %+v, want %+v", held.steps, want)
	}
	if !slices.Equal(steps, want) {
		t.Fatalf("original steps slice mutated by the rebase: got %+v, want %+v", steps, want)
	}

	got := bopts.pathVarChain["p"]
	if got.leadingCol != outerWidth {
		t.Fatalf("rebased leadingCol = %d, want %d", got.leadingCol, outerWidth)
	}
	wantShifted := []pathChainStep{
		{edgeType: "S", srcCol: 3, edgeCol: 4, dstCol: 5},
		{edgeType: "S", srcCol: 5, edgeCol: 6, dstCol: 7},
	}
	if !slices.Equal(got.steps, wantShifted) {
		t.Fatalf("rebased steps = %+v, want %+v", got.steps, wantShifted)
	}
	if q := bopts.pathVarChain["q"]; q.leadingCol != 7 || q.steps[0] != (pathChainStep{srcCol: 7, edgeCol: 8, dstCol: 9}) {
		t.Fatalf("pre-existing entry q was shifted: %+v", q)
	}
}
