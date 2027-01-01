package cypher

import (
	"context"
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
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

// listMemory charges to the statement what grows outside the operators and outside an
// evaluation: the list an evaluator of a subquery or of a pattern comprehension builds, and
// the rows of a result whose statement has no account. Up to listMemoryFree the statement
// is told nothing, and close returns the rest.
type listMemory struct {
	ctx   context.Context //nolint:containedctx // the statement's, for the one call that builds the list
	open  memoryOpener    // nil when nothing bounds the memory
	held  int64
	local memtrack.Local
	done  func()
}

// listMemoryFree is what one list takes without telling the statement.
const listMemoryFree = 256 << 10

// memoryOpener is the capability to give an account of the statement of ctx.
type memoryOpener interface {
	OpenMemory(ctx context.Context) (*memtrack.Stmt, func(), error)
}

// poolMemory is the [memoryOpener] of an engine.
type poolMemory Engine

// OpenMemory opens an account under the limits of the engine ([openEvalMemory]).
func (p *poolMemory) OpenMemory(ctx context.Context) (*memtrack.Stmt, func(), error) {
	return openEvalMemory(ctx, p.memPool, p.maxStmtMemory)
}

// newListMemory returns the account of a list that sub, or an evaluation with sub, builds.
func newListMemory(ctx context.Context, sub expr.SubqueryEvaluator) listMemory {
	open, _ := sub.(memoryOpener)
	return listMemory{ctx: ctx, open: open}
}

// add charges v, which the list is about to hold.
func (m *listMemory) add(v expr.Value) error {
	return m.grow(expr.HeapSize(v) + memListItemBytes)
}

// grow charges n bytes.
func (m *listMemory) grow(n int64) error {
	m.held += n
	if m.held <= listMemoryFree || m.open == nil {
		return nil
	}
	if m.done == nil {
		st, done, err := m.open.OpenMemory(m.ctx)
		if err != nil {
			return err
		}
		m.done = done
		m.local.Bind(st)
	}
	return m.local.Grow(m.held - m.local.Used())
}

// tryGrow is grow for memory that the statement can do without: a refusal reports false,
// charges nothing, and is no refusal of the statement.
func (m *listMemory) tryGrow(n int64) bool {
	if m.held+n > listMemoryFree && m.open != nil {
		if m.done == nil {
			st, done, err := m.open.OpenMemory(m.ctx)
			if err != nil {
				return false
			}
			m.done = done
			m.local.Bind(st)
		}
		if !m.local.TryGrow(m.held + n - m.local.Used()) {
			return false
		}
	}
	m.held += n
	return true
}

// reset returns what was charged, for another list.
func (m *listMemory) reset() {
	m.held = 0
	m.local.Close()
}

// close returns what was charged, and ends the use of the account.
func (m *listMemory) close() {
	if m.done != nil {
		m.local.Close()
		m.done()
		m.done = nil
	}
}

// MaxRegexSize gives an evaluation the size limit of a pattern of `=~` (rmp #3988).
func (e *subqueryEvaluator) MaxRegexSize() int { return resolveMaxRegexSize(e.maxRegexSize) }

// MaxRegexSize gives an evaluation the size limit of a pattern of `=~`.
func (s *scaffoldSubEval) MaxRegexSize() int { return s.labelSrc.eng.maxRegexSize }
