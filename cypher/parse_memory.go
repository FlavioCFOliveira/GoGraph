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

// parseMemory is the reservation of one parse. A nil one, that of a short text, reserves
// nothing, and neither does one of an engine with tracking off.
type parseMemory struct {
	e  *Engine
	st *memtrack.Stmt // nil until reserve
	// bytes is what the parse was estimated to hold.
	bytes int64
}

// parseMemoryOf returns the reservation the parse of query needs.
func (e *Engine) parseMemoryOf(query string) *parseMemory {
	if len(query) <= parseMemoryText {
		return nil
	}
	return &parseMemory{e: e}
}

// hook returns the function the parser calls with its estimate, or nil.
func (m *parseMemory) hook() func(context.Context, int64) error {
	if m == nil {
		return nil
	}
	return m.reserve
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
		m.st.Close()
	}
}

// The bytes a cached plan of a long text keeps: the plan, the AST it refers to, and what
// its executions remember of it. They are upper bounds, measured by
// TestPlanCacheEntryBytes.
const (
	// planShareOfParse is the part of the memory of its parse the AST of a plan is.
	planShareOfParse = 6
	// planOperatorKeeps is what a plan keeps for each of its operators.
	planOperatorKeeps = 2 << 10
)

// cachedPlanBytes returns the most bytes the cache keeps for p, whose text m was parsed
// from. It is 0 for a short text: the number of entries is the bound of those.
func (m *parseMemory) cachedPlanBytes(p ir.LogicalPlan) int64 {
	if m == nil {
		return 0
	}
	return m.bytes/planShareOfParse + planOperatorKeeps*operators(p)
}

// operators returns the number of operators of p.
func operators(p ir.LogicalPlan) int64 {
	if p == nil {
		return 0
	}
	n := int64(1)
	for _, child := range p.Children() {
		n += operators(child)
	}
	return n
}
