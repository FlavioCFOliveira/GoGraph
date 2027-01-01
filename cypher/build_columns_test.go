package cypher

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestKnownWidth checks when a remembered width is trusted.
func TestKnownWidth(t *testing.T) {
	testfw.Begin(t).Parallel()
	leaf, parent := ir.NewAllNodesScan("n"), ir.NewAllNodesScan("m")
	schema := map[string]int{"n": 4, "expression key": 4}
	b := &buildOpts{}

	b.enterNode()
	b.noteWidth(leaf, schema, 5)
	b.leaveNode(leaf)
	if !b.width.fits(schema) || b.columns(schema) != 5 {
		t.Errorf("a noted width is forgotten: %+v", b.width)
	}
	schema["added"] = 9
	if got := b.columns(schema); got != 10 {
		t.Errorf("width %d after a column was added, want 10", got)
	}

	b.enterNode() // no parent handed the width in
	if b.width.fits(schema) {
		t.Error("a node starts from a width its parent did not hand it")
	}
	b.noteWidth(leaf, schema, 10)
	b.leaveNode(parent) // the parent of leaf noted nothing itself
	if b.width.fits(schema) {
		t.Error("a width survives a node that noted none")
	}

	b.columns(schema)
	b.handWidth()
	b.enterNode()
	if !b.width.fits(schema) {
		t.Error("a handed width is forgotten")
	}
	b.leaveNode(leaf)
	if b.width.fits(schema) {
		t.Error("a handed width survives a node that did not keep it")
	}
}

// TestPlanNames checks what planNames lists of a body, and that it refuses what it
// cannot list.
func TestPlanNames(t *testing.T) {
	testfw.Begin(t).Parallel()
	scan := ir.NewNodeByLabelScan("s", "N")
	expression := func(text string) ast.Expression {
		t.Helper()
		q, err := parser.Parse("RETURN " + text + " AS z")
		if err != nil {
			t.Fatal(err)
		}
		return q.(*ast.SingleQuery).Return.Projection.Items[0].Expr
	}
	filter := func(text string) ir.LogicalPlan {
		return &ir.Selection{PredicateExpr: expression(text), Child: scan}
	}
	for _, c := range []struct {
		name string
		plan ir.LogicalPlan
		want []string // nil: refused
	}{
		{"argument", ir.NewArgument([]string{"a", "b"}), []string{}},
		{"filter", filter("a.k = b.k"), []string{"s", "a", "b"}},
		{"subquery", filter("COUNT { MATCH (a)-[r]->(:L {k: b}) WHERE c.k = 1 } > 0"), []string{"s", "a", "r", "b", "c"}},
		{"pattern comprehension", filter("size([p = (a)-->(d) WHERE e | f]) > 0"), []string{"s", "a", "d", "e", "f"}},
		{"star in a subquery", filter("COUNT { MATCH (a) WITH * RETURN a } > 0"), nil},
		{"unparsed filter", ir.NewSelection("a.k = 1", scan), nil},
		{"projected text", &ir.Projection{Child: scan, Items: []ir.ProjectionItem{{Expr: expression("a.k"), Name: "x", Expression: "a.k"}}}, []string{"s", "a", "x", "a.k"}},
		{"merge", &ir.Merge{BoundVars: []string{"a"}}, nil},
		{"unknown below", &ir.Distinct{Child: &ir.ProcedureCall{}}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			names := map[string]struct{}{}
			if ok := planNames(c.plan, names); ok != (c.want != nil) {
				t.Fatalf("planNames = %v, names %v", ok, names)
			}
			for _, n := range c.want {
				if _, ok := names[n]; !ok {
					t.Errorf("%q is not listed: %v", n, names)
				}
			}
		})
	}
}

// TestJoinKey_AgreesWithWholeArms compares the key found through the plan index with
// the one found from every variable of both arms, and the write test with
// [ir.ContainsWrite], at every Apply of the plans.
func TestJoinKey_AgreesWithWholeArms(t *testing.T) {
	testfw.Begin(t).Parallel()
	e := linearEngine(t)
	keys := 0
	for _, q := range []string{
		`MATCH (a:N) MATCH (b:N) WHERE a.k = b.k MATCH (c) WHERE c.k > 1 AND c.k = a.k + b.k RETURN a, b, c`,
		`MATCH (a:N) MATCH (b:N) WHERE a.k = 1 AND b.k = 2 RETURN a, b`,
		`MATCH (a:N) MATCH (b:N) WHERE a.k + b.k = b.k RETURN a, b`,
		`UNWIND [1] AS x MATCH (a:N)-[r]->(b) MATCH (c)-[s]->(d) WHERE s.w = r.w OR s.w = x RETURN a`,
		`UNWIND [1] AS x MATCH (a:N)-[r]->(b) MATCH (c)-[s]->(d) WHERE d.k = x AND s.w = r.w RETURN a`,
		`MATCH (a:N) CALL { WITH a MATCH (b:N) MATCH (c:N) WHERE c.k = b.k AND c.k = a.k RETURN b } MATCH (d:N) WHERE d.k = b.k RETURN d`,
		`MATCH (a:N) WITH a.k AS k, [(a)-->(b) | b.k] AS l MATCH (c:N) WHERE c.k IN l AND c.k = k RETURN c`,
		`MERGE (a:N {k: 1}) WITH a MATCH (b:N) MATCH (c:N) WHERE b.k = c.k RETURN c`,
		`MATCH (b:N) CREATE (a:M {k: b.k}) WITH a, b MATCH (c:N) WHERE c.k = a.k RETURN c`,
	} {
		entry, _, err := e.parseAndAnalyse(q)
		if err != nil || entry.semaErr != nil {
			t.Fatalf("%s: %v, %v", q, err, entry.semaErr)
		}
		b := &buildOpts{}
		var walk func(p ir.LogicalPlan)
		walk = func(p ir.LogicalPlan) {
			if p == nil {
				return
			}
			if sel, ok := p.(*ir.Selection); ok {
				if apply, ok := sel.Child.(*ir.Apply); ok {
					conjuncts := splitConjuncts(sel.PredicateExpr)
					got, gotKey := b.joinKey(conjuncts, apply)
					want, wantKey := findEquiJoinKey(conjuncts, collectPlanVars(apply.Outer), collectPlanVars(apply.Inner))
					if got != want || gotKey != wantKey {
						t.Errorf("%s: key %d %v, want %d %v", q, got, gotKey, want, wantKey)
					}
					if want >= 0 {
						keys++
					}
				}
			}
			if apply, ok := p.(*ir.Apply); ok {
				lead := apply.Outer
				for lead != nil && len(lead.Children()) > 0 {
					lead = lead.Children()[0]
				}
				if _, span := b.indexOf(apply); span.lead != lead {
					t.Errorf("%s: the outer arm starts from %T, want %T", q, span.lead, lead)
				}
				if got, want := b.outerArmWrites(apply), ir.ContainsWrite(apply.Outer); got != want {
					t.Errorf("%s: outer arm writes = %v, want %v", q, got, want)
				}
			}
			for _, c := range p.Children() {
				walk(c)
			}
		}
		walk(entry.plan)
	}
	if keys < 5 {
		t.Errorf("only %d join keys were compared", keys)
	}
}
