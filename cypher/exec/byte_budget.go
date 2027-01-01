package exec

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// byte_budget.go — shared estimated-byte accounting for the pipeline-breaking
// operators (Sort, Distinct, Eager, EagerAggregation, HashJoin).
//
// Every breaker already bounds the COUNT of rows/groups it retains. That count
// cap alone does not bound PEAK MEMORY: a handful of rows carrying large values
// (e.g. a 9-million-element list per row, each under the per-eval element cap)
// can hold tens of gigabytes while the row count stays far below the cap. The
// engine's aggregate-byte budget (EngineOptions.MaxResultBytes) is charged only
// at the drain (Result.materialize), which pulls from the TOP of the plan and so
// runs strictly AFTER a breaker child has finished buffering — it therefore
// cannot bound a breaker's own transient buffer. This helper threads the same
// byte budget into each breaker so buffering stops (with the breaker's typed
// memory-cap sentinel) once its retained estimate exceeds the budget (#1841).
//
// The estimate reuses the engine's own per-row size function (cypher/api.go
// estimateRowSize), injected so the breaker's accounting matches the drain's.
// A non-positive maxBytes or a nil estimateRow disables the byte dimension, in
// which case the breaker behaves exactly as before (bounded only by its count
// cap) and its result multiset is unchanged.

// byteBudget accumulates the estimated retained size of a breaker's buffer and
// reports when it crosses a configured ceiling. Its zero value is a disabled
// budget. It is NOT safe for concurrent use; each breaker owns one and drives it
// from its single-goroutine collect/drain loop.
//
// # Cumulative versus retained
//
// For every breaker that only ever GROWS its buffer — Sort, Distinct, Eager,
// EagerAggregation, HashJoin — the cumulative sum of what it charged and the
// size of what it currently retains are the same number, and [byteBudget.charge]
// alone expresses both. [Top] is the exception: it EVICTS, replacing the worst
// retained row with a better arrival, so a purely cumulative total would grow
// with the INPUT rather than with the buffer and would trip at exactly the point
// an unbounded Sort does — defeating the purpose of bounding the operator at all
// (#2509). The [byteBudget.retain] / [byteBudget.release] pair expresses the
// retained quantity for that case; charge is retain(sizeOf(row)) and the two
// spellings share one running total, so a breaker may use either but must not
// mix them.
type byteBudget struct {
	estimateRow func(Row) int64
	maxBytes    int64
	used        int64

	// mem is the breaker's account in the statement memory tracker (rmp #3378),
	// bound in Init from the statement context and returned in Close. Every
	// charge also grows it by the row's estimate plus memEntry, the heap the
	// breaker spends per retained entry beyond the values themselves (slice
	// headers, map slots, sort keys), calibrated against the live heap. memErr
	// is the tracker's refusal, reported by fail in place of the breaker's own
	// cap sentinel.
	mem      memtrack.Local
	memEntry int64
	memErr   error
}

// set configures the budget. A non-positive maxBytes or a nil estimateRow
// leaves the byte dimension disabled.
func (b *byteBudget) set(maxBytes int64, estimateRow func(Row) int64) {
	b.maxBytes = maxBytes
	b.estimateRow = estimateRow
}

// begin resets the budget and binds it to the statement tracker ctx carries, if
// any, charging entryBytes of heap overhead per retained entry. A budget with no
// estimator is never bound: without a size there is nothing to account. Call it
// from the breaker's Init; [byteBudget.end] from its Close.
func (b *byteBudget) begin(ctx context.Context, entryBytes int64) {
	b.used = 0
	b.memErr = nil
	b.memEntry = entryBytes
	var st *memtrack.Stmt
	if b.estimateRow != nil {
		st = memtrack.FromContext(ctx)
	}
	b.mem.Bind(st)
}

// end returns the breaker's grant to the statement tracker and lets go of the tracker: a
// breaker of a kept operator tree lives longer than its statement.
func (b *byteBudget) end() {
	b.mem.Bind(nil)
}

// reset zeroes the running totals; call it when a breaker (re)initialises or
// rebuilds its retained set.
func (b *byteBudget) reset() {
	b.used = 0
	if u := b.mem.Used(); u != 0 {
		b.mem.Shrink(u)
	}
}

// tracked reports whether the budget feeds the statement tracker.
func (b *byteBudget) tracked() bool { return b.estimateRow != nil && b.mem.Active() }

// charge adds the estimated size of row to the running total and reports whether
// the budget is now exceeded, or the statement tracker refused the growth (see
// [byteBudget.fail]). When neither the cap nor the tracker is configured it is a
// no-op that returns false, so a breaker never rejects a row that fits within its
// count cap unless a finite byte budget was configured or the tracker refused.
func (b *byteBudget) charge(row Row) bool {
	if !b.active() && !b.tracked() {
		return false
	}
	return b.retain(b.estimateRow(row))
}

// active reports whether the byte dimension is configured. A disabled budget
// never rejects anything, so the breaker stays bounded by its count cap alone.
func (b *byteBudget) active() bool { return b.maxBytes > 0 && b.estimateRow != nil }

// sizeOf returns the estimated size of row, or 0 when neither the cap nor the
// tracker is configured so the caller can store the result unconditionally
// without a branch of its own. The value is meant to be REMEMBERED by an evicting
// breaker and handed back to [byteBudget.release]: re-estimating the row at
// eviction time would be exact only while its values keep the same shape, and
// storing the number removes that assumption along with a second walk over the
// row's columns.
func (b *byteBudget) sizeOf(row Row) int64 {
	if !b.active() && !b.tracked() {
		return 0
	}
	return b.estimateRow(row)
}

// retain adds a size obtained from [byteBudget.sizeOf] to the running total and
// reports whether the budget is now exceeded or the tracker refused it.
func (b *byteBudget) retain(size int64) bool {
	if b.tracked() {
		n := size + b.memEntry
		if err := b.mem.Grow(n); err != nil {
			b.memErr = err
			return true
		}
	}
	if !b.active() {
		return false
	}
	b.used += size
	return b.used > b.maxBytes
}

// release subtracts a size previously passed to [byteBudget.retain], for a row
// the breaker no longer holds. Sizes are remembered per retained row rather than
// recomputed, so the total returns to exactly the value it had before that row
// was admitted.
func (b *byteBudget) release(size int64) {
	if b.tracked() {
		b.mem.Shrink(size + b.memEntry)
	}
	if !b.active() {
		return
	}
	b.used -= size
}

// keyBytes returns the memory of the values that the evaluators among keys returned, the
// matching elements of kv, besides their slots. The value of a column is in its row, which
// is charged. It is 0 when the budget does not feed the tracker, and for an operator that
// keeps no keys, whose kv is empty.
func (b *byteBudget) keyBytes(keys []SortKey, kv []expr.Value) int64 {
	if !b.tracked() {
		return 0
	}
	var n int64
	for j := range kv {
		if keys[j].Eval != nil {
			n += expr.HeapSize(kv[j]) - expr.HeapSize(expr.Null)
		}
	}
	return n
}

// fail returns the error a breaker reports after charge or retain returned
// true: the statement tracker's refusal when there was one, otherwise the
// breaker's own cap sentinel capErr.
func (b *byteBudget) fail(capErr error) error {
	if b.memErr != nil {
		return b.memErr
	}
	return capErr
}

// memoryBinder is implemented by an aggregator whose state grows per input value
// — a DISTINCT seen-set, a collect or percentile buffer. The aggregation operator
// hands it the operator's own statement memory account when it creates the
// aggregator, so that growth is charged to the statement and returned when the
// operator closes (rmp #3378). The aggregator charges through the account and
// returns its refusal from Step.
//
// The interface is unexported and its implementations are unexported types of
// package cypher, so it adds nothing to the public API of either package.
type memoryBinder interface {
	BindMemory(account *memtrack.Local)
}

// bindAggregator binds a to the budget's statement memory account when the
// budget is tracked and a retains memory per value. A nil budget binds nothing.
func (b *byteBudget) bindAggregator(a funcs.Aggregator) {
	if b == nil || !b.mem.Active() {
		return
	}
	if mb, ok := a.(memoryBinder); ok {
		mb.BindMemory(&b.mem)
	}
}

// Per-entry heap overheads charged to the statement memory tracker on top of a
// retained row's value estimate (rmp #3378). The value estimate (estimateRowSize
// in package cypher) counts each value's interface slot and payload; these add
// what the operator itself spends per retained entry. They were calibrated
// against the live heap for every kind of value (TestBreakersAgainstHeap).
const (
	// memSortEntry: the row copy's slice header in the spine, its rounded-up
	// backing array, one decorated sort key and one permutation slot.
	memSortEntry int64 = 72
	// memTopEntry: the row copy and its heap entry.
	memTopEntry int64 = 72
	// memDistinctEntry: the row copy and its seen-map slot and bucket slice.
	memDistinctEntry int64 = 96
	// memEagerEntry: the row copy and its spine slot.
	memEagerEntry int64 = 40
	// memHashEntry: the key, its hash and its slots in the table; the row's cells are stored by
	// column, scalars without a value of their own, which pays for a part of these.
	memHashEntry int64 = 24
	// memColumnarHashEntry: the key column slot, the row-id and its map slot; the
	// row's cells are stored unboxed in the build chunk.
	memColumnarHashEntry int64 = 32
	// memAggGroupBase and memAggPerAggregator: a new group's key slice, entry,
	// map slot and aggregator slice, plus each aggregator's own state.
	memAggGroupBase     int64 = 128
	memAggPerAggregator int64 = 48
	// memRollUpItem: the spare room of the list that grows, for one collected element.
	memRollUpItem int64 = 8
)
