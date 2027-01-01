package cypher

// plan_estimate_synthesised_test.go — the estimate of every operator built OUTSIDE
// the buildOperator funnel matches the logical node it came from (rmp #2774,
// #2789).
//
// Each arm renders the PHYSICAL plan (Engine.Explain) and the LOGICAL plan
// (Engine.ExplainLogical) of one query and asserts that the operator's physical
// figure is the figure the logical tree prints on its own line for that node. A
// figure on one surface and a different one, or none, on the other is the failure.
// Every arm also requires the figure to be KNOWN, so agreement between two absent
// estimates cannot pass for coverage.
//
// The count-store leaves are the exception the file states rather than hides:
// their estimate is structural — one row by construction — and the logical
// EagerAggregation they replace carries none, so their arm asserts the 1 and that
// the label count was NOT propagated.
//
// Layer: short. Fixtures are the smallest that still fire each rewrite.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// synthEstRows returns the row figure of the "est. rows" annotation on line, and
// false when the line carries none. It reads both renderings — the logical
// "(est. rows=3, exact)" and the physical "(est. rows=3 exact)" — also of a figure that is no
// exact one: "(est. rows~3, sample)" and "(est. rows=~3 sample)".
func synthEstRows(line string) (string, bool) {
	i := strings.Index(line, "est. rows")
	if i < 0 {
		return "", false
	}
	rest := strings.TrimLeft(line[i+len("est. rows"):], "=~") // "=", "~" or "=~"
	j := 0
	for j < len(rest) && rest[j] >= '0' && rest[j] <= '9' {
		j++
	}
	if j == 0 {
		return "", false
	}
	return rest[:j], true
}

// synthLine returns the first line of tree whose operator name, after the indent
// glyphs, is op — so "Expand" does not also match "columnarExpand".
func synthLine(t *testing.T, tree, op string) string {
	t.Helper()
	for _, l := range strings.Split(tree, "\n") {
		bare := strings.TrimLeft(l, " │└├─")
		if bare == op || strings.HasPrefix(bare, op+" ") {
			return l
		}
	}
	t.Fatalf("no %s line, so this arm covers nothing:\n%s", op, tree)
	return ""
}

// synthAgree asserts that the physical line for physOp and the logical line for
// logOp carry the same KNOWN row figure, and returns it.
func synthAgree(t *testing.T, e *Engine, q, physOp, logOp string) string {
	t.Helper()
	physical, err := e.Explain(q, nil)
	if err != nil {
		t.Fatalf("Explain(%q): %v", q, err)
	}
	logical, err := e.ExplainLogical(q, nil)
	if err != nil {
		t.Fatalf("ExplainLogical(%q): %v", q, err)
	}
	p, pOK := synthEstRows(synthLine(t, physical, physOp))
	l, lOK := synthEstRows(synthLine(t, logical, logOp))
	if !lOK {
		t.Fatalf("the logical %s line carries no estimate, so agreement would be vacuous:\n%s",
			logOp, logical)
	}
	if !pOK || p != l {
		t.Errorf("the physical %s renders est. rows %q (present=%v) and the logical %s renders %q. "+
			"They describe ONE node of ONE plan:\nphysical:\n%s\nlogical:\n%s",
			physOp, p, pOK, logOp, l, physical, logical)
	}
	return l
}

// TestPlanEstimateSynthesised_RangeSeekLeaf: the NodeByIndexRangeScan a range seek
// substitutes for the Selection's scan child carries the in-range count the
// logical tree prints on its synthesised line.
func TestPlanEstimateSynthesised_RangeSeekLeaf(t *testing.T) {
	t.Parallel()
	// The seek's population floor and its 10% selectivity gate need about a thousand
	// rows; 50 of 1100 codes fall in range (see TestExplainEstimate_RangeSeekLeafExact).
	const n = 1100
	g := lpgtest.StringFloat64(t)
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("i%d", i)
		if err := g.AddNode(key); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
		if err := g.SetNodeLabel(key, "Item"); err != nil {
			t.Fatalf("SetNodeLabel: %v", err)
		}
		if err := g.SetNodeProperty(key, "code", lpg.StringValue(fmt.Sprintf("code%04d", i))); err != nil {
			t.Fatalf("SetNodeProperty: %v", err)
		}
	}
	e := NewEngine(g)
	t.Cleanup(func() { _ = e.Close() })
	if _, err := e.RunInTx(context.Background(),
		`CREATE INDEX item_code FOR (n:Item) ON (n.code) OPTIONS {indexType:'btree'}`, nil); err != nil {
		t.Fatalf("CREATE INDEX: %v", err)
	}
	got := synthAgree(t, e, `MATCH (n:Item) WHERE n.code <= 'code0049' RETURN n`,
		"NodeByIndexRangeScan", "NodeByIndexRangeScan")
	if got != "50" {
		t.Errorf("the range leaf's estimate is %s, want the exact in-range count 50", got)
	}
}

// TestPlanEstimateSynthesised_MinLabelReanchoredScan: the scan the min-label
// rewrite re-anchors on the smaller label carries that label's count — not the
// count of the label written first.
func TestPlanEstimateSynthesised_MinLabelReanchoredScan(t *testing.T) {
	t.Parallel()
	// 12 :A, of which 3 are also :B. The paged label intersection (task 3531)
	// admits whenever its bound does not exceed the smallest label, so it would
	// pre-empt the re-anchor here; it is disabled so the re-anchor fires (rmp
	// #3532, lane E).
	g := lpgtest.StringFloat64(t)
	for i := 0; i < 12; i++ {
		key := fmt.Sprintf("a%d", i)
		if err := g.AddNode(key); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
		if err := g.SetNodeLabel(key, "A"); err != nil {
			t.Fatalf("SetNodeLabel: %v", err)
		}
		if i < 3 {
			if err := g.SetNodeLabel(key, "B"); err != nil {
				t.Fatalf("SetNodeLabel: %v", err)
			}
		}
	}
	e := NewEngineWithOptions(g, EngineOptions{DisableBitmapIntersection: true})
	t.Cleanup(func() { _ = e.Close() })
	got := synthAgree(t, e, `MATCH (n:A:B) RETURN n`, "NodeByLabelScan", "NodeByLabelScan [n:B]")
	if got != "3" {
		t.Errorf("the re-anchored scan's estimate is %s, want the :B count 3", got)
	}
}

// TestPlanEstimateSynthesised_ColumnarExpandChain: on the columnar traversal chain
// the columnar expand carries its ir.Expand's figure and the ColumnarFilter its
// ir.Selection's — the figures the row plan's Expand and Filter carry.
func TestPlanEstimateSynthesised_ColumnarExpandChain(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	for i := 0; i < 3; i++ {
		a, b := fmt.Sprintf("a%d", i), fmt.Sprintf("b%d", i)
		for _, k := range []string{a, b} {
			if err := g.AddNode(k); err != nil {
				t.Fatalf("AddNode: %v", err)
			}
			if err := g.SetNodeProperty(k, "k", lpg.StringValue(k)); err != nil {
				t.Fatalf("SetNodeProperty: %v", err)
			}
		}
		if err := g.SetNodeLabel(a, "A"); err != nil {
			t.Fatalf("SetNodeLabel: %v", err)
		}
		if err := g.SetNodeProperty(b, "v", lpg.Int64Value(int64(i))); err != nil {
			t.Fatalf("SetNodeProperty: %v", err)
		}
		if err := g.AddEdgeLabeled(a, b, 1, "L"); err != nil {
			t.Fatalf("AddEdgeLabeled: %v", err)
		}
	}
	e := NewEngine(g)
	t.Cleanup(func() { _ = e.Close() })
	const q = `MATCH (a:A)-[:L]->(b) WHERE b.v = 0 RETURN b.k`
	if got := synthAgree(t, e, q, "columnarPagedExpand", "Expand"); got != "3" {
		t.Errorf("the columnar expand's estimate is %s, want the degree count 3", got)
	}
}

// TestPlanEstimateSynthesised_CountStoreLeaves: both count-store leaves claim one
// exact row — the leaf's own output — and never the label or node count of the
// scan they replaced (rmp #2789).
func TestPlanEstimateSynthesised_CountStoreLeaves(t *testing.T) {
	t.Parallel()
	const n = 4 // not 1, so a propagated count is distinguishable from the leaf's row
	e, _, _ := seedPersonGraph(t, n, 0.0)
	// On the paged engine both counts are served by the PagedNodeCount leaf
	// (the in-memory engine's LabelCountScan and AllNodesCountScan are gone).
	for _, arm := range []struct{ q, op string }{
		{"MATCH (p:Person) RETURN count(p) AS c", "PagedNodeCount"},
		{"MATCH (p) RETURN count(*) AS c", "PagedNodeCount"},
	} {
		table := estProfileTable(t, e, arm.q)
		col, ok := estTableColumn(table, "Est.Rows")
		if !ok {
			t.Fatalf("%q rendered no Est.Rows column:\n%s", arm.q, table)
		}
		cell, found := estTableCell(table, arm.op, col)
		if !found {
			t.Fatalf("%q did not plan a %s:\n%s", arm.q, arm.op, table)
		}
		if cell != "1" {
			t.Errorf("the %s's Est.Rows cell is %q, want the exact 1 the leaf emits by "+
				"construction; %d would be the scan's count, propagated:\n%s", arm.op, cell, n, table)
		}
	}
}
