package exec

// call_subquery.go — the CALL { … } inline subquery operator (rmp #2046).
//
// For each outer row, CallSubquery seeds the [Argument] leaf of every branch of
// its inner plan with that row and re-initialises the inner plan, which is the
// Apply-family reset every operator's Init supports. Two modes:
//
//   - returning: one output row outer || inner per inner row. An outer row for
//     which the inner plan yields nothing produces no output row, which is the
//     Neo4j Cypher 5 contract for a returning subquery ("If the subquery does not
//     return any rows, there will be no rows available after the subquery").
//   - unit: the inner plan is drained for its side effects and the outer row is
//     emitted once, unchanged, so the row count never changes.
//
// The inner plan may hold more than one Argument leaf: a UNION body carries one
// per branch, because an Argument re-emits its row once per Init and a single
// instance therefore cannot feed two branches (exec.UnionAll initialises both
// sides up front). Every leaf is seeded with the same row.
//
// # Concurrency
//
// CallSubquery is NOT safe for concurrent use.
//
// # Cancellation
//
// ctx.Err() is checked at the top of every Next call and every 4096 rows of a
// unit drain, so a large inner plan is abortable mid-drain.

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// CallSubquery is a Volcano pipeline operator that runs a CALL { … } body once
// per outer row. See the file comment for its two modes.
//
// CallSubquery is NOT safe for concurrent use.
type CallSubquery struct {
	outer Operator
	inner Operator
	args  []*Argument
	unit  bool

	ctx context.Context //nolint:containedctx // stored for per-Next ctx check

	// seed is the copy of the current outer row every Argument re-emits. It is
	// rewritten in place for each outer row: the inner plan is re-initialised
	// before it reads the new row, and no inner operator reads a seed row after
	// the Init that follows it.
	seed     Row
	haveSeed bool // true while the inner plan is being drained for seed
	outerEOS bool
	outBuf   []expr.Value

	// pull receives every child Next call of this operator (see nextRow), so the
	// per-row pull does not heap-allocate its receiver.
	pull Row
}

// NewCallSubquery creates a CallSubquery operator.
//   - outer is the driving plan.
//   - inner is the body; every Argument in args is one of its leaves.
//   - args holds the Argument leaf of every branch of inner.
//   - unit selects the unit mode: drain inner, emit the outer row unchanged.
func NewCallSubquery(outer, inner Operator, args []*Argument, unit bool) *CallSubquery {
	return &CallSubquery{outer: outer, inner: inner, args: args, unit: unit}
}

// Init initialises the outer plan and stores ctx. The inner plan is
// initialised once per outer row, inside Next.
func (op *CallSubquery) Init(ctx context.Context) error {
	op.ctx = ctx
	op.haveSeed = false
	op.outerEOS = false
	return op.outer.Init(ctx)
}

// Next emits the next output row. Returns (false, nil) once the outer plan is
// exhausted.
func (op *CallSubquery) Next(out *Row) (bool, error) {
	for {
		if err := op.ctx.Err(); err != nil {
			return false, err
		}
		if op.haveSeed {
			innerRow, ok, err := nextRow(op.inner, &op.pull)
			if err != nil {
				return false, err
			}
			if ok {
				op.emit(out, op.seed, innerRow)
				return true, nil
			}
			op.haveSeed = false
		}
		if op.outerEOS {
			return false, nil
		}
		outerRow, ok, err := nextRow(op.outer, &op.pull)
		if err != nil {
			return false, err
		}
		if !ok {
			op.outerEOS = true
			return false, nil
		}
		if err := op.start(outerRow); err != nil {
			return false, err
		}
		if !op.unit {
			op.haveSeed = true
			continue
		}
		if err := op.drain(); err != nil {
			return false, err
		}
		op.emit(out, op.seed, nil)
		return true, nil
	}
}

// start copies outerRow into the seed, seeds every Argument with it, and
// re-initialises the inner plan.
func (op *CallSubquery) start(outerRow Row) error {
	if cap(op.seed) < len(outerRow) {
		op.seed = make(Row, len(outerRow))
	}
	op.seed = op.seed[:len(outerRow)]
	copy(op.seed, outerRow)
	for _, a := range op.args {
		a.SetOuterRow(op.seed)
	}
	return op.inner.Init(op.ctx)
}

// drain pulls every row of the inner plan and discards it.
func (op *CallSubquery) drain() error {
	for n := 1; ; n++ {
		if n%4096 == 0 {
			if err := op.ctx.Err(); err != nil {
				return err
			}
		}
		_, ok, err := nextRow(op.inner, &op.pull)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
	}
}

// emit writes outer || inner into out through the operator's reused buffer.
func (op *CallSubquery) emit(out *Row, outer, inner Row) {
	need := len(outer) + len(inner)
	if cap(op.outBuf) < need {
		op.outBuf = make([]expr.Value, need)
	}
	op.outBuf = op.outBuf[:need]
	copy(op.outBuf, outer)
	copy(op.outBuf[len(outer):], inner)
	*out = op.outBuf
}

// Close closes both plans and releases the operator's buffers.
func (op *CallSubquery) Close() error {
	outerErr := op.outer.Close()
	innerErr := op.inner.Close()
	op.seed = nil
	op.outBuf = nil
	op.haveSeed = false
	if outerErr != nil {
		return outerErr
	}
	return innerErr
}
