package exec

// union.go — Union and UnionAll operators.
//
// UnionAll emits all rows from the left child followed by all rows from the
// right child, without deduplication. It validates that both children produce
// rows with the same number of columns.
//
// The branches run one after the other: the right child is initialised when the
// left one is exhausted. A child may read or write as soon as it is initialised
// (a scan fixes the nodes it walks, an [Eager] runs its whole child), so with an
// earlier Init the left branch would see the writes of the right one, and the
// right branch would miss those of the left (rmp #3207, #4089).
//
// Union wraps UnionAll with a Distinct operator to remove duplicate rows.
//
// Schema validation: if the left and right children produce rows with different
// column counts, [ErrSchemaMismatch] is returned on the first row from the
// right child that reveals the difference. The check is done lazily on the
// first right-side row because column widths are not known at construction time
// in this executor model.
//
// # Concurrency
//
// UnionAll and Union are NOT safe for concurrent use.

import (
	"context"
	"errors"
	"fmt"
)

// ErrSchemaMismatch is returned when the left and right operands of a UNION
// produce rows with different column counts.
var ErrSchemaMismatch = errors.New("exec: union schema mismatch: column counts differ")

// ─────────────────────────────────────────────────────────────────────────────
// UnionAll
// ─────────────────────────────────────────────────────────────────────────────

// UnionAll is a Volcano operator that concatenates the output of left and right
// children without deduplication. It validates that both sides produce rows of
// the same width (column count).
//
// UnionAll is NOT safe for concurrent use.
type UnionAll struct {
	left  Operator
	right Operator

	// Runtime state.
	ctx       context.Context //nolint:containedctx // looked at when a child ends
	leftDone  bool
	rightInit bool
	leftWidth int // width of the first emitted row from the left side; -1 = unset
}

// NewUnionAll creates a UnionAll operator that concatenates left then right.
func NewUnionAll(left, right Operator) *UnionAll {
	return &UnionAll{left: left, right: right, leftWidth: -1}
}

// Init initialises the left child. [UnionAll.Next] initialises the right one.
func (op *UnionAll) Init(ctx context.Context) error {
	op.ctx = ctx
	op.leftDone, op.rightInit = false, false
	op.leftWidth = -1
	if err := op.left.Init(ctx); err != nil {
		return fmt.Errorf("exec: UnionAll left init: %w", err)
	}
	return nil
}

// Next emits rows from left until exhausted, then initialises right and emits
// its rows.
// Returns ErrSchemaMismatch if the first right-side row has a different column
// count than the first left-side row.
func (op *UnionAll) Next(out *Row) (bool, error) {
	if !op.leftDone {
		ok, err := op.left.Next(out)
		if err != nil {
			return false, err
		}
		if ok {
			if op.leftWidth < 0 {
				op.leftWidth = len(*out)
			}
			return true, nil
		}
		if err := op.ctx.Err(); err != nil {
			return false, err
		}
		op.leftDone = true
		// If left emitted zero rows we have no reference width — skip schema check.
	}

	// Right side.
	if !op.rightInit {
		op.rightInit = true
		if err := op.right.Init(op.ctx); err != nil {
			return false, fmt.Errorf("exec: UnionAll right init: %w", err)
		}
	}
	ok, err := op.right.Next(out)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, op.ctx.Err()
	}

	// Schema check on first right-side row.
	if op.leftWidth >= 0 && len(*out) != op.leftWidth {
		return false, ErrSchemaMismatch
	}

	return true, nil
}

// Close closes both child operators, the right one even when it was never
// initialised. Both are always attempted; if both fail the errors are joined.
func (op *UnionAll) Close() error {
	lErr := op.left.Close()
	rErr := op.right.Close()
	if lErr != nil && rErr != nil {
		return fmt.Errorf("exec: UnionAll close: left: %w; right: %w", lErr, rErr)
	}
	if lErr != nil {
		return fmt.Errorf("exec: UnionAll close left: %w", lErr)
	}
	if rErr != nil {
		return fmt.Errorf("exec: UnionAll close right: %w", rErr)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Union
// ─────────────────────────────────────────────────────────────────────────────

// Union emits the set-union of left and right: all rows from both sides with
// duplicates removed. It is implemented as UnionAll wrapped in a Distinct
// operator.
//
// Schema mismatch detection is inherited from [UnionAll].
//
// Union is NOT safe for concurrent use.
type Union struct {
	// inner is the Distinct wrapping a UnionAll — or, on a profiled build, that
	// Distinct behind its measuring wrapper, which is why the field is an
	// [Operator] rather than a *Distinct. Only Init/Next/Close are ever called on
	// it, and [PlanTree] sees through the wrapper.
	inner Operator
	// distinct is that Distinct itself.
	distinct *Distinct
}

// WithByteBudget bounds the rows kept to find duplicates, as [Distinct.WithByteBudget]
// does, and with estimateRow charges them to the memory of the statement (rmp #4123).
// It returns op and must be called before Init.
func (op *Union) WithByteBudget(maxBytes int64, estimateRow func(Row) int64) *Union {
	op.distinct.WithByteBudget(maxBytes, estimateRow)
	return op
}

// NewUnion creates a Union operator that deduplicates the concatenation of left
// and right.
//
//   - maxDistinct: upper bound on distinct rows; pass 0 to use DefaultMaxDistinct.
func NewUnion(left, right Operator, maxDistinct int) *Union {
	return NewUnionInstrumented(left, right, maxDistinct, nil)
}

// NewUnionInstrumented is [NewUnion] with instrument applied to each operator of
// the composition BELOW the Union itself.
//
// UNION lowers to THREE operators, not one — Union over Distinct over UnionAll —
// and only the outermost is returned to the caller. A caller that instruments what
// it gets back therefore leaves the other two unmeasured, and a profiled UNION
// rendered `Distinct (not measured)` over `UnionAll (not measured)` until rmp #2665
// added the gate that noticed. This is the same obligation every composite
// lowering in the plan builder carries; it lives here because the composition does.
//
// instrument may be nil, in which case this is exactly [NewUnion].
func NewUnionInstrumented(left, right Operator, maxDistinct int, instrument func(Operator) Operator) *Union {
	var inner Operator = NewUnionAll(left, right)
	if instrument != nil {
		inner = instrument(inner)
	}
	distinct := NewDistinct(inner, maxDistinct)
	inner = distinct
	if instrument != nil {
		inner = instrument(inner)
	}
	return &Union{inner: inner, distinct: distinct}
}

// Init initialises the operator.
func (op *Union) Init(ctx context.Context) error {
	return op.inner.Init(ctx)
}

// Next emits the next unique row from the union.
func (op *Union) Next(out *Row) (bool, error) {
	return op.inner.Next(out)
}

// Close releases all resources.
func (op *Union) Close() error {
	return op.inner.Close()
}
