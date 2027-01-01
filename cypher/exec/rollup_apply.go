package exec

// rollup_apply.go — RollUpApply operator (pattern comprehension execution) (task-259).
//
// RollUpApply implements pattern comprehension: for each outer row, it drains
// the inner sub-plan into an [expr.ListValue] and appends that list as a new
// column to the outer row. An empty inner plan produces an empty list (not
// NULL), consistent with openCypher's pattern comprehension semantics.
//
// # Schema
//
// Output row = outerRow || ListValue(inner rows projected through listEval).
// listEval is called once per inner row to extract the value to collect.
// If listEval is nil, the entire inner Row (as a ListValue of its column
// values) is collected.
//
// # Concurrency
//
// RollUpApply is NOT safe for concurrent use.
//
// # Memory cap
//
// The collected list is bounded by maxItems, sharing the buffering-aggregator
// budget so a pattern comprehension over a supernode anchor cannot grow an
// unbounded in-memory list — the same concern collect() faces. The default is
// [funcs.DefaultMaxCollectItems] and it is configurable through the same knob
// (EngineOptions.MaxCollectItems); exceeding it aborts the inner drain with
// [funcs.ErrCollectItemsExceeded] (#1298).
//
// # Cancellation
//
// ctx.Err() is checked at the top of every Next call and inside the inner drain
// loop (every 4096 collected items, and on every iteration before the cap
// check), so a huge enumeration is abortable mid-build.

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// RollUpApply is a Volcano pipeline operator that performs pattern-comprehension
// execution: for each outer row, it drains the entire inner sub-plan into a
// [expr.ListValue] and emits (outerRow... || listValue) as a single output row.
//
// RollUpApply is NOT safe for concurrent use.
type RollUpApply struct {
	outer    Operator
	inner    Operator
	ctx      context.Context //nolint:containedctx // stored for per-Next ctx check
	arg      *Argument
	listEval func(Row) (expr.Value, error) // optional: extract one value from each inner row
	outBuf   []expr.Value
	// maxItems bounds the collected list per outer row. It is the resolved
	// ceiling: a positive value is an active limit and zero disables the cap
	// (the explicit opt-out). See [resolveRollUpItems].
	maxItems int

	// mem is the operator's statement memory account (rmp #3378): each collected
	// element grows it by its size while the list is built, and listBytes is
	// returned when the next outer row starts, because the finished list belongs
	// to the consumer from then on.
	mem       memtrack.Local
	listBytes int64

	// appends reports that outer is a RollUpApply too, and chain is the number of them
	// over the lowest one, which they share.
	appends bool
	chain   *int

	// pull receives every child Next call of this operator (see nextRow), so the
	// per-row pull does not heap-allocate its receiver.
	pull Row
}

// NewRollUpApply creates a RollUpApply operator with the default per-list
// element budget ([funcs.DefaultMaxCollectItems]).
//   - outer is the driving (left) plan.
//   - inner is the correlated (right) sub-plan whose leaf is arg.
//   - arg is the [Argument] node seeded with each outer row before inner Init.
//   - listEval, when non-nil, is called for each inner row to extract the value
//     to collect into the list. When nil, the first column of each inner row is
//     collected.
func NewRollUpApply(outer, inner Operator, arg *Argument, listEval func(Row) (expr.Value, error)) *RollUpApply {
	return NewRollUpApplyN(outer, inner, arg, listEval, funcs.DefaultMaxCollectItems)
}

// NewRollUpApplyN is [NewRollUpApply] with an explicit per-list element budget.
// maxItems uses the EngineOptions.MaxCollectItems encoding so the cap is
// consistent with the buffering aggregators (#1294): 0 selects
// [funcs.DefaultMaxCollectItems], a negative value disables the cap entirely,
// and a positive value is used verbatim. The encoding is resolved once here so
// the drain loop compares against a single non-negative ceiling.
func NewRollUpApplyN(outer, inner Operator, arg *Argument, listEval func(Row) (expr.Value, error), maxItems int) *RollUpApply {
	lower, appends := outer.(*RollUpApply)
	chain := new(int)
	if appends {
		chain = lower.chain
		*chain++
	}
	return &RollUpApply{
		appends:  appends,
		chain:    chain,
		outer:    outer,
		inner:    inner,
		arg:      arg,
		listEval: listEval,
		maxItems: resolveRollUpItems(maxItems),
	}
}

// resolveRollUpItems maps the EngineOptions.MaxCollectItems encoding to the
// resolved per-list ceiling, matching the resolution buildEagerAggregation
// applies to the buffering aggregators (#1294):
//
//   - 0  → unset; apply the finite [funcs.DefaultMaxCollectItems]
//   - <0 → the explicit opt-out; 0 disables the cap entirely
//   - >0 → an active budget, used verbatim
func resolveRollUpItems(maxItems int) int {
	switch {
	case maxItems < 0:
		return 0 // opt-out: 0 disables the cap
	case maxItems > 0:
		return maxItems
	default:
		return funcs.DefaultMaxCollectItems
	}
}

// Init initialises the outer plan.
func (op *RollUpApply) Init(ctx context.Context) error {
	op.ctx = ctx
	op.outBuf = op.outBuf[:0]
	op.mem.Bind(memtrack.FromContext(ctx))
	op.listBytes = 0
	return op.outer.Init(ctx)
}

// Next emits one output row per outer row. For each outer row, the entire inner
// plan is drained into a ListValue appended as a new column.
func (op *RollUpApply) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	if op.listBytes != 0 {
		op.mem.Shrink(op.listBytes)
		op.listBytes = 0
	}

	outerRow, ok, err := nextRow(op.outer, &op.pull)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	// The output row, outerRow... || list, is also the stable snapshot the inner plan
	// reads: a statement can hold as many of these operators as it has columns.
	// The operators of a chain append to one row, in which the lowest left room.
	n := len(outerRow)
	if op.appends && cap(outerRow) > n {
		op.outBuf = outerRow[:n+1]
	} else {
		if cap(op.outBuf) < n+1+*op.chain {
			op.outBuf = make([]expr.Value, n+1, n+1+*op.chain)
		}
		op.outBuf = op.outBuf[:n+1]
		copy(op.outBuf, outerRow)
	}

	// Seed and re-init the inner plan.
	op.arg.SetOuterRow(op.outBuf[:n:n])
	if err := op.inner.Init(op.ctx); err != nil {
		return false, err
	}

	// Drain inner plan into a list.
	list, err := op.drainInner()
	if err != nil {
		return false, err
	}

	op.outBuf[n] = list
	*out = op.outBuf
	return true, nil
}

// drainInner drains all rows from the inner plan into an [expr.ListValue].
// An empty inner plan produces an empty (non-nil) list.
//
// The list is bounded by op.maxItems (the shared collect() budget): once the
// next append would push the list past the ceiling, the drain aborts with
// [funcs.ErrCollectItemsExceeded] so a supernode anchor cannot build an
// unbounded list. A zero ceiling
// is the explicit opt-out (no cap). Cancellation is honoured per inner row and,
// for very large lists, every 4096 collected items.
func (op *RollUpApply) drainInner() (expr.ListValue, error) {
	var list expr.ListValue
	var nested expr.NestedElements
	for {
		if err := op.ctx.Err(); err != nil {
			return nil, err
		}
		innerRow, ok, err := nextRow(op.inner, &op.pull)
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		var v expr.Value
		if op.listEval != nil {
			v, err = op.listEval(innerRow)
			if err != nil {
				return nil, err
			}
		} else {
			// Default: collect first column, or Null if row is empty.
			if len(innerRow) > 0 {
				v = innerRow[0]
			} else {
				v = expr.Null
			}
		}
		// Bound the list with the shared buffering-aggregator budget before the
		// append (#1298). len(list) is the count already collected, so the check
		// fires when adding this element would exceed the ceiling.
		if op.maxItems > 0 && len(list) >= op.maxItems || nested.Exceed(v, op.maxItems) {
			return nil, funcs.ErrCollectItemsExceeded
		}
		if op.mem.Active() {
			size := expr.HeapSize(v) + memRollUpItem
			if err := op.mem.Grow(size); err != nil {
				return nil, err
			}
			op.listBytes += size
		}
		list = append(list, v)
		// Per-collected-item cancellation: the outer per-inner-row ctx.Err()
		// above already fires per emitted row, but an inner Next that emits in
		// bursts (or a long-running listEval) benefits from a second checkpoint
		// at the canonical 4096 stride.
		if len(list)%4096 == 0 {
			if err := op.ctx.Err(); err != nil {
				return nil, err
			}
		}
	}
	if list == nil {
		list = expr.ListValue{} // empty list, not nil
	}
	return list, nil
}

// Close closes both the outer and inner plans.
func (op *RollUpApply) Close() error {
	outerErr := op.outer.Close()
	innerErr := op.inner.Close()
	op.outBuf = nil
	op.mem.Close()
	op.listBytes = 0
	if outerErr != nil {
		return outerErr
	}
	return innerErr
}
