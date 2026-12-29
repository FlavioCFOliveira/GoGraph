package cypher

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// hostRegistry adds my.pure and my.fn and replaces abs.
type hostRegistry struct{}

func (hostRegistry) Resolve(name string) (expr.BuiltinFn, bool) {
	switch name {
	case "my.pure", "my.fn", "abs":
		return func([]expr.Value) (expr.Value, error) { return expr.IntegerValue(1), nil }, true
	}
	return funcs.DefaultRegistry.Resolve(name)
}

type declaringRegistry struct{ hostRegistry }

func (declaringRegistry) IsPure(name string) bool { return name == "my.pure" }

func TestMarkHostCalls_3864(t *testing.T) {
	testfw.Begin(t).Parallel()
	const query = "WITH my.pure() AS a, my.fn() AS b, abs(1) AS c, sign(1) AS d, count(*) AS e, rand() AS f RETURN *"
	for _, c := range []struct {
		name string
		reg  expr.FunctionRegistry
		want map[string]bool // the calls no pass may repeat
	}{
		{"built-in", funcs.DefaultRegistry, map[string]bool{"rand": true}},
		{"host", hostRegistry{}, map[string]bool{"rand": true, "pure": true, "fn": true, "abs": true}},
		{"host declares", declaringRegistry{}, map[string]bool{"rand": true, "fn": true, "abs": true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			q, err := parser.Parse(query)
			if err != nil {
				t.Fatal(err)
			}
			NewEngineWithRegistry(lpgtest.StringFloat64(t), c.reg).markHostCalls(q)
			seen := map[string]bool{}
			for n := range ast.Walk(q) {
				if fn, ok := n.(*ast.FunctionInvocation); ok {
					seen[fn.Name] = true
					if got := ir.IsNonDeterministicCall(fn); got != c.want[fn.Name] {
						t.Errorf("%s: non-deterministic = %v, want %v", fn, got, c.want[fn.Name])
					}
				}
			}
			if len(seen) != 6 {
				t.Errorf("saw the calls %v, want 6", seen)
			}
		})
	}
}

// The pruned shortest-path search evaluates an element predicate another number of
// times than the whole-path one, so a volatile call keeps the predicate out of it.
func TestVolatileCallIsNotElementLocal_3864(t *testing.T) {
	testfw.Begin(t).Parallel()
	for _, volatile := range []bool{false, true} {
		call := &ast.FunctionInvocation{Name: "fn", Args: []ast.Expression{&ast.Variable{Name: "n"}}, Volatile: volatile}
		if got := elemLocal(call, "p", "r"); got == volatile {
			t.Errorf("volatile = %v: element-local = %v", volatile, got)
		}
	}
}
