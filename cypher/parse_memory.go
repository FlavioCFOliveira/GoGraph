package cypher

// parse_memory.go — the memory of parsing a statement (rmp #4031).
//
// A parse holds up to some 1,300 bytes for each byte of its text, long before the plan
// of the statement can be charged. A text of more than parseMemoryText bytes therefore
// reserves what its parse will hold ([parser.Options]) in the pool of the statements, as
// a statement of its own: it waits for room in arrival order, like an admission, and
// holds nothing of the pool while it waits. The reservation ends with the compilation,
// before the statement is admitted to run, so no statement ever waits for the pool with
// memory of its own compilation in hand. A result the caller keeps open can hold the
// memory a parse waits for; the wait then ends with [EngineOptions.MemoryAdmissionWait].

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// parseMemoryText is the length of text up to which a parse is not accounted: it holds
// at most some 3 MiB, and it does not touch the pool.
const parseMemoryText = 2 << 10

// parseMemory is the memory of compiling one text: the reservation of its parse, and the
// columns its `*` stand for. It belongs to one compilation.
type parseMemory struct {
	e    *Engine
	text int            // its length
	st   *memtrack.Stmt // nil until reserve or columns needs it
	// account charges st with the columns.
	account memtrack.Local
	// bytes is what the parse was estimated to hold, 0 for a short text, and starred what
	// the columns written out for a `*` hold.
	bytes, starred int64
}

// parseMemoryOf returns the memory of compiling query.
func (e *Engine) parseMemoryOf(query string) *parseMemory {
	return &parseMemory{e: e, text: len(query)}
}

// hook returns the function the parser calls with its estimate, or nil.
func (m *parseMemory) hook() func(context.Context, int64) error {
	if m.text <= parseMemoryText {
		return nil
	}
	return m.reserve
}

const (
	// starredFree is the memory of written out columns up to which they are not charged.
	starredFree = 1 << 20
	// defaultStarred bounds them when there is no limit for a statement.
	defaultStarred = 128 << 20
)

// columns returns the function the translation calls with the bytes of the columns a `*`
// stands for ([ir.FromASTReserved]). They are refused above the limit of a statement, or
// [defaultStarred] without one, and charged to the pool. Like all growth, the charge never
// waits.
func (m *parseMemory) columns(ctx context.Context) func(int64) error {
	return func(bytes int64) error {
		before := m.starred
		m.starred += bytes
		limit := m.e.maxStmtMemory
		if limit <= 0 {
			limit = defaultStarred
		}
		if m.starred > limit {
			cmetrics.IncCounter("cypher.memory.rejected.statement", 1)
			return fmt.Errorf("the columns its * stand for need more than %d MiB: %w", limit>>20, ErrStatementMemoryExceeded)
		}
		if m.e.memPool == nil || m.starred <= starredFree {
			return nil
		}
		if m.st == nil {
			var err error
			if _, m.st, err = m.e.memPool.Begin(ctx, 0, -1, 0); err != nil {
				return fmt.Errorf("memory admission: %w", err)
			}
		}
		if !m.account.Active() {
			m.account.Bind(m.st)
			bytes += before // what was free so far
		}
		if err := m.account.Grow(bytes); err != nil {
			cmetrics.IncCounter("cypher.memory.rejected.pool", 1)
			return fmt.Errorf("the columns its * stand for, %d MiB: %w", mebibytes(m.starred), err)
		}
		return nil
	}
}

// reserve takes bytes from the pool, and waits for them as an admission does. A parse
// that can never fit, because it is over the limit of a statement or over the whole
// pool, is refused at once with [ErrStatementMemoryExceeded]: waiting or trying again
// does not help it.
func (m *parseMemory) reserve(ctx context.Context, bytes int64) error {
	m.bytes = bytes
	pool, limit := m.e.memPool, m.e.maxStmtMemory
	if pool == nil {
		return nil
	}
	if most := pool.Limit(); most > 0 && (limit <= 0 || most < limit) {
		limit = most
	}
	if limit > 0 && bytes > limit {
		cmetrics.IncCounter("cypher.memory.rejected.statement", 1)
		return fmt.Errorf("the text needs about %d MiB to be parsed, over the limit of %d MiB: %w",
			mebibytes(bytes), limit>>20, ErrStatementMemoryExceeded)
	}
	sctx, st, err := pool.Begin(ctx, bytes, m.e.memAdmissionWait, 0)
	if err != nil {
		if errors.Is(err, memtrack.ErrPoolExhausted) {
			cmetrics.IncCounter("cypher.memory.rejected.admission", 1)
		}
		return fmt.Errorf("memory admission of a parse of %d MiB: %w", mebibytes(bytes), err)
	}
	m.st = st
	if w := st.AdmissionWait(); w > 0 {
		cmetrics.ObserveLatency("cypher.memory.admission.wait", w)
	}
	// Within the reservation, or in a pool that only tracks: it is never refused.
	return chargePlan(sctx, bytes)
}

// mebibytes returns bytes in MiB, rounded up.
func mebibytes(bytes int64) int64 { return (bytes + 1<<20 - 1) >> 20 }

// release gives the memory back. It may be called more than once.
func (m *parseMemory) release() {
	if m != nil && m.st != nil {
		m.st.Close() // with what account holds
	}
}

// The bytes a cached plan keeps: the plan, the AST it refers to, and what its executions
// remember of it. They are upper bounds, measured by TestPlanCacheEntryBytes.
const (
	// planShareOfParse is the part of the memory of its parse the AST of a plan is.
	planShareOfParse = 6
	// planBytesPerText is the AST for each byte of a text whose parse was not estimated.
	planBytesPerText = 100
	// planOperatorKeeps is what a plan keeps for each of its operators, and
	// planColumnKeeps for each column of a projection, with the layouts of its rows.
	planOperatorKeeps = 2 << 10
	planColumnKeeps   = 384
)

// cachedPlanBytes returns the most bytes the cache keeps for p, compiled with m.
func (m *parseMemory) cachedPlanBytes(p ir.LogicalPlan) int64 {
	text := m.bytes / planShareOfParse
	if m.bytes == 0 {
		text = planBytesPerText * int64(m.text)
	}
	return text + planKeeps(p)
}

// planKeeps returns what the operators of p and their columns keep.
func planKeeps(p ir.LogicalPlan) int64 {
	if p == nil {
		return 0
	}
	n := int64(planOperatorKeeps)
	switch o := p.(type) {
	case *ir.Projection:
		n += planColumnKeeps * int64(len(o.Items))
	case *ir.EagerAggregation:
		n += planColumnKeeps * int64(len(o.GroupBy)+len(o.Aggregates))
	}
	for _, child := range p.Children() {
		n += planKeeps(child)
	}
	return n
}
