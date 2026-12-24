package cypher

import (
	"context"
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// openEvalMemory returns the account an evaluation of the statement of ctx charges the
// strings and lists it builds to (rmp #3986), and the function that ends its use.
//
// It is the account of the statement when it has one. A statement whose plan retains
// nothing has none, so the evaluation gets one of its own, under the same limits: what it
// builds is gone, or belongs to an operator, when it ends. It reads nothing but its
// arguments, so the workers of a parallel scan may call it at once.
func openEvalMemory(ctx context.Context, pool *memtrack.Pool, limit int64) (*memtrack.Stmt, func(), error) {
	if st := memtrack.FromContext(ctx); st != nil || pool == nil {
		return st, func() {}, nil
	}
	_, st, err := pool.Begin(ctx, 0, 0, limit)
	if err != nil {
		return nil, func() {}, err
	}
	return st, func() {
		switch _, refused := st.Finish(); {
		case errors.Is(refused, memtrack.ErrPoolExhausted):
			cmetrics.IncCounter("cypher.memory.rejected.pool", 1)
		case errors.Is(refused, memtrack.ErrStatementExceeded):
			cmetrics.IncCounter("cypher.memory.rejected.statement", 1)
		}
	}, nil
}

// OpenMemory gives an evaluation its memory account ([openEvalMemory]).
func (e *subqueryEvaluator) OpenMemory(ctx context.Context) (*memtrack.Stmt, func(), error) {
	return openEvalMemory(ctx, e.stmtPool, e.stmtLimit)
}

// OpenMemory gives an evaluation its memory account. It does not build the evaluators.
func (s *scaffoldSubEval) OpenMemory(ctx context.Context) (*memtrack.Stmt, func(), error) {
	return openEvalMemory(ctx, s.labelSrc.eng.memPool, s.labelSrc.eng.maxStmtMemory)
}

// MaxRegexSize gives an evaluation the size limit of a pattern of `=~` (rmp #3988).
func (e *subqueryEvaluator) MaxRegexSize() int { return resolveMaxRegexSize(e.maxRegexSize) }

// MaxRegexSize gives an evaluation the size limit of a pattern of `=~`.
func (s *scaffoldSubEval) MaxRegexSize() int { return s.labelSrc.eng.maxRegexSize }
