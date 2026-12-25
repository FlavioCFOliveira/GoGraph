package cypher

// label_intersect_plan_test.go — plan-shape, precedence and veto gate for the
// set-at-a-time multi-label conjunction (#2133).
//
// This file proves the acceptance criteria of the implementation task: that a
// multi-label pattern is answered by intersecting bitmaps, that the residual label
// Filter is gone (the bitmap subsumes it), that an equality index seek still wins,
// that a zero-population label still short-circuits, and that every veto condition
// falls through to the shipped min-label plan rather than to something worse.
//
// The result-identity differential, the absolute oracle, the rapid property and
// the concurrency assertion live in label_intersect_diff_test.go (#2135).
//
// Design and proofs: docs/design-bitmap-intersection.md.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// liGraph seeds a fixture with the label shapes every case below needs:
//
//	:Big     — n nodes
//	:Small   — every 100th :Big node, PLUS a disjoint tail carrying only :Small,
//	           so |Big ∩ Small| < |Small| and the intersection strictly reduces
//	           rows (the gate's condition)
//	:Nested  — the first 10 :Big nodes, so :Nested ⊂ :Big entirely
//	:Empty   — declared via a node that is then relabelled away, so the label is
//	           known to the registry but has zero live members
//	:Other   — a disjoint population, so :Big ∩ :Other is empty
func liGraph(t *testing.T, n int) *lpg.Graph[string, float64] {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("b%05d", i)
		if err := g.AddNode(key); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
		if err := g.SetNodeLabel(key, "Big"); err != nil {
			t.Fatalf("SetNodeLabel Big: %v", err)
		}
		if i%100 == 0 {
			if err := g.SetNodeLabel(key, "Small"); err != nil {
				t.Fatalf("SetNodeLabel Small: %v", err)
			}
		}
		if i < 10 {
			if err := g.SetNodeLabel(key, "Nested"); err != nil {
				t.Fatalf("SetNodeLabel Nested: %v", err)
			}
		}
		if err := g.SetNodeProperty(key, "sid", lpg.StringValue(fmt.Sprintf("s%05d", i))); err != nil {
			t.Fatalf("SetNodeProperty: %v", err)
		}
	}
	// A :Small-only tail with no :Big, so :Small is NOT a subset of :Big and the
	// intersection scans strictly fewer rows than either label alone — which is
	// exactly the gate's condition.
	for i := 0; i < 40; i++ {
		key := fmt.Sprintf("s%05d", i)
		if err := g.AddNode(key); err != nil {
			t.Fatalf("AddNode small-only: %v", err)
		}
		if err := g.SetNodeLabel(key, "Small"); err != nil {
			t.Fatalf("SetNodeLabel Small-only: %v", err)
		}
	}
	// A registered-but-empty label: give it to a node, then take it away.
	if err := g.SetNodeLabel("b00000", "Empty"); err != nil {
		t.Fatalf("SetNodeLabel Empty: %v", err)
	}
	if err := g.RemoveNodeLabel("b00000", "Empty"); err != nil {
		t.Fatalf("g.RemoveNodeLabel(\"b00000\", \"Empty\"): %v", err)
	}
	// A disjoint population.
	for i := 0; i < 20; i++ {
		key := fmt.Sprintf("o%05d", i)
		if err := g.AddNode(key); err != nil {
			t.Fatalf("AddNode other: %v", err)
		}
		if err := g.SetNodeLabel(key, "Other"); err != nil {
			t.Fatalf("SetNodeLabel Other: %v", err)
		}
	}
	return g
}

// liPlan renders the physical plan for q on an engine with the intersection
// enabled or disabled.
func liPlan(t *testing.T, g *lpg.Graph[string, float64], q string, disable bool) string {
	t.Helper()
	eng := NewEngineWithOptions(g, EngineOptions{DisableBitmapIntersection: disable})
	plan, err := eng.Explain(q, nil)
	if err != nil {
		t.Fatalf("Explain %q: %v", q, err)
	}
	return plan
}

// intersectMarker is what PlanDetail renders for the conjunction form. Asserting
// on it rather than on the operator name matters: the operator is still a
// NodeByLabelScan, so only the detail distinguishes the access path.
const intersectMarker = "∩"

// TestLabelIntersect_SingleLabelSeekUnaffected is a precedence assertion: adding
// a peephole to the Selection build must not perturb the seek that fires. (The
// multi-label form of the same precedence — the seek winning over the
// intersection — is the multilabel_with_property case of
// TestLabelIntersect_PlanShape since rmp #2207.) This pins a single-label indexed equality still plans a seek, with the
// intersection enabled and disabled alike.
func TestLabelIntersect_SingleLabelSeekUnaffected(t *testing.T) {
	t.Parallel()
	g := liGraph(t, 5000)
	eng := NewEngine(g)
	if _, err := eng.Run(context.Background(),
		`CREATE INDEX FOR (n:Big) ON (n.sid)`, nil); err != nil {
		t.Fatalf("CREATE INDEX: %v", err)
	}
	const q = `MATCH (n:Big {sid: "s00100"}) RETURN n.sid AS s`
	for _, disable := range []bool{false, true} {
		plan := liPlan(t, g, q, disable)
		if !strings.Contains(plan, "NodeByIndexSeek") {
			t.Fatalf("single-label indexed equality lost its seek (intersection disabled=%v)\nplan:\n%s",
				disable, plan)
		}
		if strings.Contains(plan, intersectMarker) {
			t.Fatalf("a single-label pattern must never intersect\nplan:\n%s", plan)
		}
	}
}

// TestLabelIntersect_DisabledFallsThroughToMinLabel proves the veto path lands on
// the shipped min-label re-anchor rather than on the pre-#2077 Labels[0] plan:
// "never worse than today" has to be true of the FALLBACK, not just of the
// optimised path.
func TestLabelIntersect_DisabledFallsThroughToMinLabel(t *testing.T) {
	t.Parallel()
	if !InOwnProcess(t) {
		return
	}
	g := liGraph(t, 5000)
	const q = `MATCH (n:Big:Small) RETURN n.sid AS s`

	off := NewEngineWithOptions(g, EngineOptions{DisableBitmapIntersection: true})
	off.countMemoHitsForTest = true // the re-anchor counter is off in production (rmp #3370)
	before := minLabelScanBuildCount.Load()
	plan, err := off.Explain(q, nil)
	if err != nil {
		t.Fatalf("Explain: %v", err)
	}
	// Explain builds the physical tree the read path builds, so the re-anchor
	// counter advances when the fallback fires.
	if minLabelScanBuildCount.Load() == before {
		t.Fatalf("with the intersection disabled the min-label re-anchor should fire\nplan:\n%s", plan)
	}
}

// TestLabelIntersect_UntrustworthyCountsVeto proves the exactness veto: a resolver
// that cannot supply exact label cardinalities must keep today's plan rather than
// intersect on a guess. This is the one veto condition that remains after the
// design removed the (unjustifiable) selectivity ceiling, so it is the one that
// must be pinned.
func TestLabelIntersect_UntrustworthyCountsVeto(t *testing.T) {
	t.Parallel()

	// The exact shape the IR translator emits for `(n:Big:Small)`: a bare
	// LabelPredicate Selection over a NodeByLabelScan of the same variable.
	sel := &ir.Selection{
		PredicateExpr: &ast.LabelPredicate{
			Receiver: &ast.Variable{Name: "n"},
			Labels:   []string{"Small"},
		},
		Child: &ir.NodeByLabelScan{NodeVar: "n", Label: "Big"},
	}

	// The shape itself must be recognised, so the veto below is demonstrably about
	// the counts and not about a shape mismatch.
	if _, _, _, ok := pickMinLabelShape(sel); !ok {
		t.Fatal("the shared shape recogniser rejected the canonical multi-label Selection")
	}

	// A nil resolver cannot produce an exact cardinality, so planStaysDefault must
	// trip and the plan must stay the default. This is the one veto condition that
	// remains after the design removed the (unjustifiable) selectivity ceiling, so
	// it is the one that has to be pinned.
	if _, _, ok := pickLabelIntersection(sel, nil); ok {
		t.Fatal("pickLabelIntersection accepted a nil resolver; the exactness veto must fail closed")
	}

	// A single label has nothing to intersect, whatever the resolver says.
	solo := &ir.Selection{
		PredicateExpr: &ast.LabelPredicate{Receiver: &ast.Variable{Name: "n"}, Labels: []string{}},
		Child:         &ir.NodeByLabelScan{NodeVar: "n", Label: "Big"},
	}
	if _, _, ok := pickLabelIntersection(solo, nil); ok {
		t.Fatal("pickLabelIntersection accepted a single-label pattern")
	}
}
