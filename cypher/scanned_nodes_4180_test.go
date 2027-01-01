package cypher

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestScannedNodeVars_4180 checks the names that a plan binds to nodes for certain.
//
// Layer: short.
func TestScannedNodeVars_4180(t *testing.T) {
	testfw.Begin(t).Parallel()
	v := func(name string) ast.Expression { return &ast.Variable{Name: name} }
	scan := func(name string) ir.LogicalPlan { return &ir.AllNodesScan{NodeVar: name} }
	with := func(child ir.LogicalPlan, items ...ir.ProjectionItem) ir.LogicalPlan {
		return &ir.Projection{Child: child, Items: items}
	}
	as := func(e ast.Expression, name string) ir.ProjectionItem { return ir.ProjectionItem{Expr: e, Name: name} }
	for _, tc := range []struct {
		name string
		plan ir.LogicalPlan
		want []string
	}{
		{"scan", scan("n"), []string{"n"}},
		{"expansion", &ir.Expand{Child: scan("n"), FromVar: "n", RelVar: "r", ToVar: "m"}, []string{"m", "n"}},
		{"renamed", with(with(scan("n"), as(v("n"), "k")), as(v("k"), "j")), []string{"j", "k", "n"}},
		{"kept", with(scan("n"), as(v("n"), "n")), []string{"n"}},
		{"computed under the same name", with(scan("n"), as(&ast.IntLiteral{Value: 1}, "n")), nil},
		{"renamed from a dropped name", with(with(scan("n"), as(&ast.IntLiteral{Value: 1}, "n")), as(v("n"), "k")), nil},
		{"item without an expression", with(scan("n"), as(nil, "n")), nil},
		{"another binding of the name", &ir.Unwind{Child: scan("n"), ElementVar: "n"}, nil},
		{"unwound", &ir.Unwind{Child: scan("n"), ElementVar: "u"}, []string{"n"}},
		{"from outside", with(&ir.Argument{Variables: []string{"o"}}, as(v("o"), "k")), nil},
		{"two names for each other", with(with(scan("a"), as(v("a"), "b")), as(v("b"), "a")), []string{"a", "b"}},
		{"grouping", &ir.EagerAggregation{Child: scan("n"), GroupBy: []string{"n", "g"}, GroupByExprs: []ast.Expression{v("n")}, Aggregates: []ir.AggregateExpr{{OutputName: "c"}}}, []string{"n"}},
		{"aggregate under the name", &ir.EagerAggregation{Child: scan("n"), Aggregates: []ir.AggregateExpr{{OutputName: "n"}}}, nil},
		{"write", &ir.CreateNode{Child: scan("n"), NodeVar: "m"}, nil},
		{"call subquery", &ir.CallSubquery{Outer: scan("n"), Inner: scan("m")}, nil},
	} {
		var got []string
		for name := range scannedNodeVars(tc.plan) {
			if name != "" {
				got = append(got, name)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
