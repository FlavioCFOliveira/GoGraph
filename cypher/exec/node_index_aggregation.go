package exec

// node_index_aggregation.go — NodeIndexAggregation (rmp #3200, design §5.3).
//
// NodeIndexAggregation is a single-row leaf that answers a group-by-less
// aggregate over one indexed node property from a bit-sliced index: sum, avg,
// min, max and count of n.p, over a label or a label restricted by an integer
// range on n.p. It never visits a node.
//
// # Result identity
//
// The planner admits only shapes whose answer the index can compute exactly,
// and the source ([IndexAggregateSource]) re-checks at execution the conditions
// that depend on the data: no non-integer value among the candidates, a SUM no
// partial sum of which overflows int64, an AVG whose float64 partial sums are
// all exact. When any condition fails, or when the index cannot be proven to
// describe the reader's snapshot, the operator runs the fallback it was built
// with — the ordinary aggregation pipeline — which returns the identical value
// or the identical error by construction.
//
// # Concurrency contract
//
// NodeIndexAggregation is NOT safe for concurrent use; the caller drives
// Init/Next/Close from one goroutine. The source reads an immutable index
// version.

import (
	"context"
)

// IndexAggregateSource computes an index-served aggregate row. ok is false when
// the index cannot answer this execution exactly; the caller then runs its
// fallback. The returned row is owned by the caller.
type IndexAggregateSource interface {
	Aggregate(ctx context.Context) (row Row, ok bool, err error)
}

// NodeIndexAggregation is the index-served aggregate leaf described in the file
// header. It is NOT safe for concurrent use.
type NodeIndexAggregation struct {
	src      IndexAggregateSource
	detail   string
	fallback Operator
	ctx      context.Context //nolint:containedctx // stored for the per-Next ctx check
	row      Row
	snap     snapshotGuard
	// fellBack reports that the current execution runs the fallback.
	fellBack bool
	// fallbackInit reports that the fallback was initialised and owes a Close.
	fallbackInit bool
	emitted      bool
}

// NewNodeIndexAggregation returns the leaf serving src, with fallback as the
// pipeline it runs when src declines. detail is the EXPLAIN detail naming the
// index.
func NewNodeIndexAggregation(src IndexAggregateSource, fallback Operator, detail string) *NodeIndexAggregation {
	return &NodeIndexAggregation{src: src, fallback: fallback, detail: detail}
}

// PlanDetail names the index the aggregate is read from.
func (op *NodeIndexAggregation) PlanDetail() string { return op.detail }

// PlanChildren reports the fallback pipeline, which runs when the index cannot
// answer an execution exactly.
func (op *NodeIndexAggregation) PlanChildren() []Operator { return []Operator{op.fallback} }

// AtSnapshot makes the operator ask proof, after reading the index, whether
// the index described the snapshot started at startTS, and run the fallback when
// it did not (rmp #2937).
func (op *NodeIndexAggregation) AtSnapshot(proof SnapshotProof, startTS uint64) *NodeIndexAggregation {
	op.snap = snapshotGuard{proof: proof, startTS: startTS}
	return op
}

// FellBack reports whether the last Init chose the fallback pipeline.
func (op *NodeIndexAggregation) FellBack() bool { return op.fellBack }

// Init computes the aggregate from the index, or initialises the fallback.
func (op *NodeIndexAggregation) Init(ctx context.Context) error {
	op.ctx = ctx
	op.emitted = false
	op.fellBack = false
	if err := ctx.Err(); err != nil {
		return err
	}
	row, ok, err := op.src.Aggregate(ctx)
	if err != nil {
		return err
	}
	// The proof is asked after the read it vouches for.
	if ok && !op.snap.declines() {
		op.row = row
		return nil
	}
	op.fellBack = true
	op.fallbackInit = true
	return op.fallback.Init(ctx)
}

// Next emits the index-computed row once, or the fallback's rows.
func (op *NodeIndexAggregation) Next(out *Row) (bool, error) {
	if op.fellBack {
		return op.fallback.Next(out)
	}
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	if op.emitted {
		return false, nil
	}
	op.emitted = true
	*out = op.row
	return true, nil
}

// Close closes the fallback when it was initialised.
func (op *NodeIndexAggregation) Close() error {
	if !op.fallbackInit {
		return nil
	}
	op.fallbackInit = false
	return op.fallback.Close()
}
