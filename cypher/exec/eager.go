package exec

// eager.go — Eager pipeline barrier for write-before-read isolation.
//
// Eager fully consumes its child during Init and re-emits the buffered rows
// on subsequent Next calls. The eager drain in Init guarantees write-side
// operators run to completion even when a downstream short-circuit operator
// (LIMIT 0 in particular) would otherwise return false before pulling its
// child. An error of the drain reaches the caller through Next, Close or the next
// Init, whichever comes first.
//
// # Memory cap
//
// The number of buffered rows is bounded by maxRows (default 10 000 000).
// Exceeding the cap aborts the Init drain with [ErrEagerMemoryExceeded],
// mirroring the sibling pipeline breakers [Sort], [Distinct] and
// [EagerAggregation].
//
// # Concurrency
//
// Eager is NOT safe for concurrent use.

import (
	"context"
	"errors"
)

// DefaultMaxEagerRows is the default upper bound on rows that Eager holds in
// memory. It matches the sibling pipeline-breaker caps ([DefaultMaxSortRows],
// [DefaultMaxDistinct]).
const DefaultMaxEagerRows = 10_000_000

// ErrEagerMemoryExceeded is returned by Eager.Init when the drained child
// produces more than maxRows rows.
var ErrEagerMemoryExceeded = errors.New("exec: eager memory cap exceeded")

// Eager is a pipeline-breaking barrier. Init drains every row from the child
// into an internal buffer; Next then re-emits the buffered rows in insertion
// order.
//
// Eager is NOT safe for concurrent use: it holds unsynchronised buffer and
// cursor state mutated across Init/Next/Close, so a single goroutine must
// drive one operator tree, like every other [Operator].
type Eager struct {
	child Operator

	// Runtime state.
	ctx context.Context //nolint:containedctx // stored for per-Next ctx check

	budget byteBudget // estimated-byte cap on the buffered rows (#1841)

	rows    []Row
	maxRows int
	emitIdx int

	// drainErr is the error the child returned while Init drained it,
	// returned unchanged by the first Next (rmp #3738): an Eager the planner
	// inserts for clause isolation must be transparent, so a child's error
	// reaches the caller through the same call (Next), with the same text and
	// identity, as it does when the plan has no Eager. An operator above that
	// never calls Next — LIMIT 0 — gets it from Close or from the next Init
	// instead (rmp #3927): the writes below have run, and a statement that lost
	// their error would commit a part of them.
	drainErr error
	// errGiven is set once an operator above has been given drainErr.
	errGiven bool
}

// pendingErr returns the error of the drain when no operator above has been given it.
func (op *Eager) pendingErr() error {
	if op.errGiven {
		return nil
	}
	op.errGiven = true
	return op.drainErr
}

// WithByteBudget bounds the estimated retained size of the buffered rows by
// maxBytes. It complements the maxRows count cap so a few large-valued rows
// cannot exceed the engine's result-byte budget before the count cap fires
// (#1841). A non-positive maxBytes or nil estimateRow leaves the byte dimension
// disabled. Returns op for chaining and must be called before Init.
func (op *Eager) WithByteBudget(maxBytes int64, estimateRow func(Row) int64) *Eager {
	op.budget.set(maxBytes, estimateRow)
	return op
}

// NewEager wraps child in an Eager barrier.
//
//   - child: the upstream operator to drain.
//   - maxRows: upper bound on rows held in memory; pass 0 to use
//     [DefaultMaxEagerRows].
func NewEager(child Operator, maxRows int) *Eager {
	if maxRows <= 0 {
		maxRows = DefaultMaxEagerRows
	}
	return &Eager{child: child, maxRows: maxRows}
}

// Init initialises the operator AND drains every child row into the buffer
// so the downstream pipeline can apply LIMIT / SKIP / DISTINCT without
// starving any write-side child of its driving rows.
//
// The drain is bounded by maxRows ([ErrEagerMemoryExceeded] when exceeded) and
// honours context cancellation: a cancelled or expired ctx aborts the drain
// promptly rather than buffering the entire child first. An error of the run before
// it that nothing has read, in the body of a CALL { … }, is returned at once.
func (op *Eager) Init(ctx context.Context) error {
	if err := op.pendingErr(); err != nil {
		return err
	}
	op.ctx = ctx
	op.rows = nil
	op.emitIdx = 0
	op.drainErr, op.errGiven = nil, false
	op.budget.begin(ctx, memEagerEntry)
	if err := op.child.Init(ctx); err != nil {
		return err
	}
	var row Row
	iter := 0
	for {
		if iter%4096 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		iter++

		ok, err := op.child.Next(&row)
		if err != nil {
			// Held for Next, unwrapped; the buffered rows are never emitted.
			op.drainErr = err
			op.rows = nil
			return nil //nolint:nilerr // held in drainErr and returned unchanged by the first Next, as without an Eager
		}
		if !ok {
			break
		}
		if len(op.rows) >= op.maxRows {
			return ErrEagerMemoryExceeded
		}
		if op.budget.charge(row) {
			return op.budget.fail(ErrEagerMemoryExceeded)
		}
		// The copy is REQUIRED and cannot be elided (rmp #2702): op.rows is
		// replayed from Next AFTER the child has been drained to exhaustion, so
		// by the time a buffered row is read its producer's buffer has been
		// overwritten many times over ([Row]'s contract lets the producer reuse
		// one backing slice across Next calls).
		//
		// It costs nothing on a READ workload, because Eager cannot appear in a
		// read-only plan: its only IR producer is ir.mergeClause under
		// ContainsDelete (cypher/ir/writes.go:240), and the two remaining
		// exec.NewEager sites are both gated on ir.ContainsWrite
		// (cypher/api.go:10078, 10126).
		cp := make(Row, len(row))
		copy(cp, row)
		op.rows = append(op.rows, cp)
	}
	return nil
}

// Next emits the next buffered row.
func (op *Eager) Next(out *Row) (bool, error) {
	if op.drainErr != nil {
		op.errGiven = true
		return false, op.drainErr
	}
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	if op.emitIdx >= len(op.rows) {
		return false, nil
	}
	*out = op.rows[op.emitIdx]
	op.emitIdx++
	return true, nil
}

// Close releases the buffer and closes the child. It returns the error of the drain when
// no Next has returned it.
func (op *Eager) Close() error {
	op.rows = nil
	op.budget.end()
	err := op.pendingErr()
	if cerr := op.child.Close(); err == nil {
		err = cerr
	}
	return err
}
