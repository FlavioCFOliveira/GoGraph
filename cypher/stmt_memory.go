package cypher

// stmt_memory.go — the engine side of statement memory accounting and admission
// (rmp #3378, DECISION 3942). internal/memtrack owns the pool, the statement and
// the per-operator accounts; this file decides WHICH statements are accounted,
// opens and closes their accounts around execution, learns each cached plan's
// peak for admission, and binds the aggregators that grow per value.

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/internal/exactsum"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// memBigResultRows is the result size, in rows, from which a statement whose
// plan retains nothing is accounted on its next executions: its materialised
// result is then the memory worth bounding.
const memBigResultRows = 1024

// memLongStatementBytes is the length of text from which a statement is accounted
// whatever its plan: a subquery of one of its expressions may hold a plan of its own
// (plan_memory.go), which is planned only when the expression is evaluated.
const memLongStatementBytes = 2 << 10

// Heap overheads charged per retained value by the aggregators that grow per
// value, on top of the value's estimate ([expr.HeapSize]). Calibrated against the
// live heap for every kind of value (TestAggregationsAgainstHeap).
const (
	// memDistinctAggBase: a group's distinctAggregator and its empty seen-map.
	memDistinctAggBase int64 = 128
	// memDistinctValueBytes: a seen-map slot and bucket element, plus the slot
	// of the collect buffer a DISTINCT collect also appends the value to.
	memDistinctValueBytes int64 = 96
	// memListItemBytes: the spare room of a buffer that grows, for one element. The slot
	// of the element is in the value's estimate.
	memListItemBytes int64 = 8
	// memCollectItemBytes: the same, and the slot in the list that is made of the buffer.
	memCollectItemBytes int64 = 32
	// memUnboxedCellBytes: what a cell of a typed column takes less than the value of a
	// row: the interface, against the spare room of a column that grows.
	memUnboxedCellBytes int64 = 8
	// memListHeaderBytes: the box of a list.
	memListHeaderBytes int64 = 24
)

// memMatRowBytes is the heap a row materialised into the flat backing slice
// costs beyond its values' estimates: the slice grows by doubling, so on average
// half of each slot's 16 bytes again is spare capacity.
func memMatRowBytes(cols int) int64 { return 8 * int64(cols) }

// planRetainsMemory reports whether executing p can retain memory that grows
// with its input: any operator other than the streaming ones listed here
// buffers rows, groups, lists or traversal state. The list is a whitelist so an
// operator added later is accounted until someone shows it streams.
func planRetainsMemory(p ir.LogicalPlan) bool {
	if p == nil {
		return false
	}
	switch p.(type) {
	case *ir.Argument, *ir.AllNodesScan, *ir.NodeByLabelScan, *ir.NodeByIndexSeek,
		*ir.NodeByIndexRangeScan, *ir.Expand, *ir.OptionalExpand, *ir.Selection,
		*ir.Projection, *ir.Limit, *ir.Skip, *ir.ProduceResults, *ir.ProjectEndpoints,
		*ir.NamedPath, *ir.Unwind:
	default:
		return true
	}
	for _, ch := range p.Children() {
		if planRetainsMemory(ch) {
			return true
		}
	}
	return false
}

// subqueryRetainsMemory reports whether a subquery in an expression of root can retain
// memory that grows with its input. Its plan is made when the statement runs, so
// [planRetainsMemory] does not see it. A body with clauses can sort, group and find
// duplicates, and a path of variable length holds its state (rmp #4123).
func subqueryRetainsMemory(root ast.Node) bool {
	inBody := func(body ast.Query, pattern *ast.Pattern) bool {
		if body != nil {
			return true
		}
		if pattern == nil {
			return false
		}
		for n := range ast.Walk(pattern) {
			if rel, ok := n.(*ast.RelationshipPattern); ok && rel.Range != nil {
				return true
			}
		}
		return false
	}
	for n := range ast.Walk(root) {
		switch sub := n.(type) {
		case *ast.CollectSubquery:
			return true
		case *ast.CountSubquery:
			if inBody(sub.Query, sub.Pattern) {
				return true
			}
		case *ast.ExistsSubquery:
			if inBody(sub.Query, sub.Pattern) {
				return true
			}
		}
	}
	return false
}

// memAccounted reports whether executions of the entry are accounted: its plan
// retains memory, for its input or for its length, or an earlier execution returned a
// large result.
func (entry *planCacheEntry) memAccounted() bool {
	return entry.memRetains || entry.planBytes > 0 || entry.memBigResult.Load()
}

// beginStmtMemory opens the memory account of one execution of entry and returns
// ctx extended with it. Statements that are not accounted, and every statement
// of an engine with tracking off, get ctx back unchanged and a nil account.
//
// Admission happens here, before the caller opens its snapshot or write
// transaction: the statement reserves the peak its plan reached on the previous
// execution, waiting in FIFO order for at most the engine's admission wait or
// until ctx is done. A statement whose plan has no learned peak yet, or reached
// none, is admitted at once. A plan that holds much memory for its length alone
// (plan_memory.go) is refused here when it is over the limit of a statement, and
// charged otherwise.
func (e *Engine) beginStmtMemory(ctx context.Context, entry *planCacheEntry) (context.Context, *memtrack.Stmt, error) {
	if entry != nil && entry.planBytes > 0 {
		if err := checkPlanMemory(entry.planBytes, planMemoryLimit(e.maxStmtMemory)); err != nil {
			return ctx, nil, err
		}
	}
	if e.memPool == nil || entry == nil || !entry.memAccounted() {
		return ctx, nil, nil
	}
	sctx, st, err := e.memPool.Begin(ctx, max(entry.memPeak.Load(), entry.planBytes), e.memAdmissionWait, e.maxStmtMemory)
	if err != nil {
		if errors.Is(err, memtrack.ErrPoolExhausted) {
			cmetrics.IncCounter("cypher.memory.rejected.admission", 1)
		}
		return ctx, nil, fmt.Errorf("cypher: memory admission: %w", err)
	}
	if w := st.AdmissionWait(); w > 0 {
		cmetrics.ObserveLatency("cypher.memory.admission.wait", w)
	}
	if entry.planBytes > 0 {
		if err := chargePlan(sctx, entry.planBytes); err != nil {
			endStmtMemory(entry, st)
			return ctx, nil, fmt.Errorf("cypher: plan of %d MiB: %w", entry.planBytes>>20, err)
		}
	}
	return sctx, st, nil
}

// endStmtMemory records the statement's peak on entry for the next admission,
// counts a refusal, and returns every byte the statement reserved. A nil st is
// a no-op.
func endStmtMemory(entry *planCacheEntry, st *memtrack.Stmt) {
	if st == nil {
		return
	}
	peak, refused := st.Finish()
	// Written only when it changed: the entry is shared by every execution of
	// the plan, and a steady plan must not write its cache line per execution.
	if entry != nil && entry.memPeak.Load() != peak {
		entry.memPeak.Store(peak)
	}
	switch err := refused; {
	case errors.Is(err, memtrack.ErrPoolExhausted):
		cmetrics.IncCounter("cypher.memory.rejected.pool", 1)
	case errors.Is(err, memtrack.ErrStatementExceeded):
		cmetrics.IncCounter("cypher.memory.rejected.statement", 1)
	}
}

// learnResultSize marks entry accounted once one of its executions materialised
// a large result, so the next execution's result is bounded by the pool.
func learnResultSize(entry *planCacheEntry, r *Result) {
	if entry == nil || r == nil || entry.memRetains || r.matRecords < memBigResultRows {
		return
	}
	if !entry.memBigResult.Load() {
		entry.memBigResult.Store(true)
	}
}

// BindMemory implements the exec aggregation operator's binding of an aggregator
// that grows per value: every distinct value the set retains from now on is
// charged to account. It is a method of an unexported type and so not part of
// the package API.
func (d *distinctAggregator) BindMemory(account *memtrack.Local) { d.mem = account }

// chargeDistinct charges one newly seen value of size sz (its estimate) to the
// bound account, with the set's own base cost on the first value.
func (d *distinctAggregator) chargeDistinct(sz int64) error {
	n := sz + memDistinctValueBytes
	if d.count == 0 {
		n += memDistinctAggBase
	}
	return d.mem.Grow(n)
}

// memAggregator wraps a buffering aggregator (collect, percentileCont,
// percentileDisc) of an accounted statement so every value it buffers is charged
// to the aggregation operator's statement memory account (rmp #3378).
//
// memAggregator is NOT safe for concurrent use, like the aggregator it wraps.
type memAggregator struct {
	funcs.Aggregator
	mem *memtrack.Local
}

// BindMemory implements the exec aggregation operator's binding; see
// [distinctAggregator.BindMemory].
func (a *memAggregator) BindMemory(account *memtrack.Local) { a.mem = account }

// Step charges v, which a buffering aggregator retains unless it is null, then
// forwards it.
func (a *memAggregator) Step(v expr.Value) error {
	if a.mem != nil && !expr.IsNull(v) {
		if err := a.mem.Grow(expr.HeapSize(v) + memCollectItemBytes); err != nil {
			return err
		}
	}
	return a.Aggregator.Step(v)
}

// SumErr passes on the error that the wrapped aggregator has after its last Step; see
// [exactsum.Err].
func (a *memAggregator) SumErr() error { return exactsum.Err(a.Aggregator) }

// isBufferingAggregate reports whether fn retains every input value of a group.
func isBufferingAggregate(fn string) bool {
	switch fn {
	case "collect", "percentilecont", "percentiledisc":
		return true
	}
	return false
}

// sharedBudgetSource is implemented by a graph whose storage owns the process's
// one memory budget (sprint 382 decision D17a): a store with a page cache, whose
// arena is reserved at open and whose remainder is shared by query memory and
// the store's RAM metadata. The engine discovers it on the graph it is built
// over, so an engine over a store with a finite budget needs no option to bind
// its statements to the budget. The interface is unexported and adds nothing to the public API.
type sharedBudgetSource interface {
	// SharedMemoryBudget returns the graph's budget, or nil when it has none.
	SharedMemoryBudget() *memtrack.Budget
}

// newStmtMemoryPool resolves the statement memory pool of an engine over g and
// the per-statement cap applied to it.
//
// When g carries a shared budget with a finite total, statements draw from
// that budget's pool, so query memory and RAM metadata are bounded together by
// what the page cache leaves (rmp #3457): opts.MemoryBudget is ignored,
// tracking is always on, and a zero or negative opts.MaxStatementMemory
// selects half of the shared remainder (defaultSharedStmtShare), never no
// bound. Every breaker keeps charging through its byteBudget, and a refusal
// still wraps memtrack.ErrPoolExhausted or memtrack.ErrStatementExceeded.
//
// Otherwise — no shared budget, or one that only tracks (total 0, which
// bounds nothing) — opts.MemoryBudget keeps its meaning (sprint 382 D650): a
// negative value switches tracking off (nil pool, no cap), and any other value
// bounds a pool owned by the engine. The engine's pool then holds query memory
// only: the store's metadata accounts stay in the store's tracking budget.
func newStmtMemoryPool(g any, opts *EngineOptions) (*memtrack.Pool, int64) {
	stmtCap := max(opts.MaxStatementMemory, 0)
	if src, ok := g.(sharedBudgetSource); ok {
		if b := src.SharedMemoryBudget(); b != nil && b.Total() > 0 {
			if stmtCap == 0 {
				stmtCap = max(b.Shared()/defaultSharedStmtShare, 1)
			}
			return b.Pool(), stmtCap
		}
	}
	if opts.MemoryBudget < 0 {
		return nil, 0
	}
	return memtrack.NewPool(opts.MemoryBudget), stmtCap
}

// defaultSharedStmtShare is the divisor of a finite shared remainder that gives
// the default per-statement cap under a shared budget: one statement may hold at
// most half of it. Spike 3389 (FINDING 4258) measured statement grant peaks with
// a p99 of 117 MB and a heavy tail, so a fixed per-operator share would refuse
// real queries; the remainder is divided by demand instead, under this one
// statement cap, which leaves the other half for concurrent statements and for
// the metadata accounts, whose reservations never wait.
const defaultSharedStmtShare = 2
