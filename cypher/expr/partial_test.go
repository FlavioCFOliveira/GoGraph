package expr

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestPartialEntity reads a loaded, an absent and an unloaded property of a node
// and of a relationship, through every form that names one property. Of a partial
// value, only the first two have an answer.
func TestPartialEntity(t *testing.T) {
	testfw.Begin(t)
	props := MapValue{"loaded": IntegerValue(7), "absent": Null}
	v := &ast.Variable{Name: "v"}
	forms := map[string]func(key string) ast.Expression{
		"v.key": func(key string) ast.Expression { return &ast.Property{Receiver: v, Key: key} },
		"v['key']": func(key string) ast.Expression {
			return &ast.SubscriptExpr{Expr: v, Index: &ast.StringLiteral{Value: key}}
		},
		"v {.key}.key": func(key string) ast.Expression {
			return &ast.Property{Receiver: &ast.MapProjection{Subject: v, Items: []*ast.MapProjectionItem{{Key: key}}}, Key: key}
		},
	}
	for _, c := range []struct {
		name    string
		entity  Value
		partial bool
	}{
		{"whole node", NodeValue{ID: 1, Properties: props}, false},
		{"partial node", markPartialNode(NodeValue{ID: 1, Properties: props}), true},
		{"whole relationship", RelationshipValue{ID: 1, Properties: props}, false},
		{"partial relationship", markPartialRel(RelationshipValue{ID: 1, Properties: props}), true},
	} {
		row := RowContext{}
		row.Set("v", c.entity)
		for name, form := range forms {
			for key, want := range map[string]Value{"loaded": IntegerValue(7), "absent": Null, "unloaded": Null} {
				got, err := Eval(form(key), row, nil, nil)
				if c.partial && key == "unloaded" {
					var ee *EvalError
					if !errors.As(err, &ee) {
						t.Errorf("%s: %s of an unloaded property = %v, error %v, want an EvalError", c.name, name, got, err)
					}
					continue
				}
				if err != nil || got != want {
					t.Errorf("%s: %s of the property %q = %v, error %v, want %v", c.name, name, key, got, err, want)
				}
			}
		}
		all := &ast.MapProjection{Subject: v, Items: []*ast.MapProjectionItem{{IsAll: true}}}
		if _, err := Eval(all, row, nil, nil); (err != nil) != c.partial {
			t.Errorf("%s: v {.*}: error %v, want one: %t", c.name, err, c.partial)
		}
	}
}
