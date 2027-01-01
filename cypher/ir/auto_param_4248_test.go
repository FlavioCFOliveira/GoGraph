package ir

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestAutoParamCountsAsLiteral checks that a property map whose literals the plan cache
// replaced has the plan of the literals, without an expression to compute for each row, and
// that no other parameter, nor one inside a list, is taken for a literal.
func TestAutoParamCountsAsLiteral(t *testing.T) {
	_ = testfw.Begin(t)
	auto := "$`" + parser.AutoParamPrefix + "i0`"
	for _, c := range []struct {
		value   string
		literal bool
	}{
		{"5", true}, {auto, true}, {"$p", false}, {"[1, " + auto + "]", false}, {auto + " + 1", false},
	} {
		tree, err := parser.Parse("CREATE (n {k: " + c.value + "})-[r:R {k: " + c.value + "}]->(m)")
		if err != nil {
			t.Fatal(err)
		}
		plan, err := FromAST(tree)
		if err != nil {
			t.Fatal(err)
		}
		found := 0
		var visit func(LogicalPlan)
		visit = func(p LogicalPlan) {
			if p == nil {
				return
			}
			switch n := p.(type) {
			case *CreateNode:
				if n.Properties != nil {
					found++
					if (n.PropertiesExpr == nil) != c.literal {
						t.Errorf("node with %s: literal %v, want %v", c.value, n.PropertiesExpr == nil, c.literal)
					}
				}
			case *CreateRelationship:
				found++
				if (n.PropertiesExpr == nil) != c.literal {
					t.Errorf("relationship with %s: literal %v, want %v", c.value, n.PropertiesExpr == nil, c.literal)
				}
			}
			for _, child := range p.Children() {
				visit(child)
			}
		}
		visit(plan)
		if found != 2 {
			t.Fatalf("%s: %d writes with properties in the plan, want 2", c.value, found)
		}
	}
}
