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

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// memBigResultRows is the result size, in rows, from which a statement whose
// plan retains nothing is accounted on its next executions: its materialised
// result is then the memory worth bounding.
const memBigResultRows = 1024

// Heap overheads charged per retained value by the aggregators that grow per
// value, on top of the value's estimate (estimateValueSize). Calibrated against
// the runtime/metrics live heap with the Q073 shape (TestMemtrackCalibration).
const (
	// memDistinctAggBase: a group's distinctAggregator and its empty seen-map.
	memDistinctAggBase int64 = 128
	// memDistinctValueBytes: a seen-map slot and bucket element, plus the slot
	// of the collect buffer a DISTINCT collect also appends the value to.
	memDistinctValueBytes int64 = 80
	// memCollectItemBytes: one buffered element's slot, amortised over growth.
	memCollectItemBytes int64 = 24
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

// memAccounted reports whether executions of the entry are accounted: its plan
// retains memory, or an earlier execution returned a large result.
func (entry *planCacheEntry) memAccounted() bool {
	return entry.memRetains || entry.memBigResult.Load()
}

// beginStmtMemory opens the memory account of one execution of entry and returns
// ctx extended with it. Statements that are not accounted, and every statement
// of an engine with tracking off, get ctx back unchanged and a nil account.
//
// Admission happens here, before the caller opens its snapshot or write
// transaction: the statement reserves the peak its plan reached on the previous
// execution, waiting in FIFO order for at most the engine's admission wait or
// until ctx is done. A statement whose plan has no learned peak yet, or reached
// none, is admitted at once.
func (e *Engine) beginStmtMemory(ctx context.Context, entry *planCacheEntry) (context.Context, *memtrack.Stmt, error) {
	if e.memPool == nil || entry == nil || !entry.memAccounted() {
		return ctx, nil, nil
	}
	sctx, st, err := e.memPool.Begin(ctx, entry.memPeak.Load(), e.memAdmissionWait, e.maxStmtMemory)
	if err != nil {
		if errors.Is(err, memtrack.ErrPoolExhausted) {
			cmetrics.IncCounter("cypher.memory.rejected.admission", 1)
		}
		return ctx, nil, fmt.Errorf("cypher: memory admission: %w", err)
	}
	if w := st.AdmissionWait(); w > 0 {
		cmetrics.ObserveLatency("cypher.memory.admission.wait", w)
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
		if err := a.mem.Grow(estimateValueSize(v) + memCollectItemBytes); err != nil {
			return err
		}
	}
	return a.Aggregator.Step(v)
}

// isBufferingAggregate reports whether fn retains every input value of a group.
func isBufferingAggregate(fn string) bool {
	switch fn {
	case "collect", "percentilecont", "percentiledisc":
		return true
	}
	return false
}
