package cypher

import (
	"context"
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// errWorkerPattern ends a statement in which a parallel worker comes to a pattern or a subquery.
var errWorkerPattern = errors.New("cypher: internal: a pattern or a subquery was given to a parallel worker")

// workerSubEval stands for the subquery evaluator in a parallel worker. The evaluators of a
// statement are not safe for concurrent use, and a map written by two workers ends the process,
// which no recover contains (rmp #4117). It refuses every subquery, and hands on what is safe:
// the memory account and the limit of regular expressions.
type workerSubEval struct{ of expr.SubqueryEvaluator }

// EvalExists implements [expr.SubqueryEvaluator].
func (workerSubEval) EvalExists(context.Context, *ast.ExistsSubquery, expr.RowContext, map[string]expr.Value) (expr.Value, error) {
	return nil, errWorkerPattern
}

// EvalCount implements [expr.SubqueryEvaluator].
func (workerSubEval) EvalCount(context.Context, *ast.CountSubquery, expr.RowContext, map[string]expr.Value) (expr.Value, error) {
	return nil, errWorkerPattern
}

// EvalCollect implements [expr.CollectEvaluator].
func (workerSubEval) EvalCollect(context.Context, *ast.CollectSubquery, expr.RowContext, map[string]expr.Value) (expr.Value, error) {
	return nil, errWorkerPattern
}

// OpenMemory opens an account of the statement for one evaluation, as the evaluator it stands for.
func (w workerSubEval) OpenMemory(ctx context.Context) (*memtrack.Stmt, func(), error) {
	if o, ok := w.of.(interface {
		OpenMemory(context.Context) (*memtrack.Stmt, func(), error)
	}); ok {
		return o.OpenMemory(ctx)
	}
	return nil, func() {}, nil
}

// MaxRegexSize is the limit of the evaluator it stands for.
func (w workerSubEval) MaxRegexSize() int {
	if l, ok := w.of.(interface{ MaxRegexSize() int }); ok {
		return l.MaxRegexSize()
	}
	return resolveMaxRegexSize(0)
}

// workerPatEval is [workerSubEval] for the pattern evaluator.
type workerPatEval struct{}

// EvalPattern implements [expr.PatternEvaluator].
func (workerPatEval) EvalPattern(context.Context, *ast.PathPattern, expr.RowContext, map[string]expr.Value) (expr.Value, error) {
	return nil, errWorkerPattern
}

// EvalPatternComp implements [expr.PatternEvaluator].
func (workerPatEval) EvalPatternComp(context.Context, *ast.PatternComprehension, expr.RowContext, map[string]expr.Value, expr.FunctionRegistry) (expr.Value, error) {
	return nil, errWorkerPattern
}
