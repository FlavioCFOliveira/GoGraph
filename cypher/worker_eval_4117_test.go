package cypher

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestWorkerEvaluatorsRefuse_4117: a worker that comes to a pattern or a subquery, because a
// screen missed it, fails the statement and never touches the evaluators of the statement.
func TestWorkerEvaluatorsRefuse_4117(t *testing.T) {
	testfw.Begin(t)
	b := (&buildOpts{subEval: &subqueryEvaluator{}, patEval: &patternEvaluator{}}).forWorker()
	for _, e := range []ast.Expression{
		&ast.ExistsSubquery{}, &ast.CountSubquery{}, &ast.CollectSubquery{}, &ast.PathPattern{}, &ast.PatternComprehension{},
		&ast.MapLiteral{Keys: []string{"a"}, Values: []ast.Expression{&ast.CountSubquery{}}},
		&ast.BinaryOp{Operator: ">", Left: &ast.CountSubquery{}, Right: &ast.IntLiteral{Value: 0}},
		&ast.ListLiteral{Elements: []ast.Expression{&ast.PatternComprehension{}}},
	} {
		if _, err := expr.EvalWith(t.Context(), e, expr.RowContext{}, nil, nil, b.subEval, b.patEval); !errors.Is(err, errWorkerPattern) {
			t.Errorf("%T: %v, want errWorkerPattern", e, err)
		}
	}
}
