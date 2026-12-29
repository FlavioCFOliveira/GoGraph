package cypher

import (
	"context"
	"errors"
	"sync"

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
//
// scan, when there is one, is charged for the evaluations of a worker in the place of the
// statement ([scanMemory]).
type workerSubEval struct {
	of   expr.SubqueryEvaluator
	scan *scanMemory
}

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

// OpenMemory opens an account for one evaluation: that of the parallel scans, or one of the
// statement as the evaluator it stands for.
func (w workerSubEval) OpenMemory(ctx context.Context) (*memtrack.Stmt, func(), error) {
	if w.scan != nil {
		return w.scan.OpenMemory(ctx)
	}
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

// scanMemory is the account of what the parallel scans of one statement hold ahead of their
// consumer: the rows in their windows and the evaluations of their workers. A serial plan holds
// one row there, so the account is not that of the statement: an operator that keeps rows gets
// the whole of its limit, as it does over the serial plan, and a refusal ends the workers and
// not the statement (rmp #4123). It takes a quarter of the limit at most, and draws from the
// pool of the engine.
//
// scanMemory is safe for concurrent use.
type scanMemory struct {
	pool  *memtrack.Pool
	limit int64

	mu   sync.Mutex
	uses int
	st   *memtrack.Stmt // nil while uses is 0
}

// newScanMemory returns the account of the scans of one statement of e, nil when no limit
// bounds its memory: there is no use in counting what it holds for a moment.
func newScanMemory(e *Engine) *scanMemory {
	if e.memPool == nil {
		return nil
	}
	limit := e.memPool.Limit()
	if e.maxStmtMemory > 0 && (limit <= 0 || e.maxStmtMemory < limit) {
		limit = e.maxStmtMemory
	}
	if limit <= 0 {
		return nil
	}
	return &scanMemory{pool: e.memPool, limit: max(limit/4, 1)}
}

// share is what one window holds before its workers wait for the consumer.
func (m *scanMemory) share() int64 { return m.limit / 2 }

// OpenMemory is an [exec.MemoryOpener]. The first use opens the account, and the last ends it.
func (m *scanMemory) OpenMemory(context.Context) (*memtrack.Stmt, func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.uses == 0 {
		// Without a reservation, Begin does not wait and reads nothing of the context.
		_, st, err := m.pool.Begin(context.Background(), 0, 0, m.limit)
		if err != nil {
			return nil, func() {}, err
		}
		m.st = st
	}
	m.uses++
	return m.st, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.uses--
		if m.uses == 0 {
			m.st.Close()
			m.st = nil
		}
	}, nil
}
