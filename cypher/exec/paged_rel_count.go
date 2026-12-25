package exec

import (
	"context"
	"fmt"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// PagedRelCount is a Volcano leaf operator that emits one row holding the
// number of relationships, of one or more types, visible at the reader's
// snapshot: the relationship counterpart of [PagedNodeCount] (rmp #3582).
//
// The answer is the sum of the durable per-type counters E(type), which include
// the reader's own uncommitted changes, when they are exact for the snapshot
// (kernel.CountCursor, D24). A counter that declines is replaced by a walk of
// that type's entries of the relationship-type index at the same snapshot,
// each rechecked against the version the snapshot sees. A relationship has one
// type, so the types' counts never overlap.
//
// PagedRelCount is NOT safe for concurrent use.
type PagedRelCount struct {
	src   PagedSource
	types []string

	ctx     context.Context //nolint:containedctx // stored for the per-Next ctx check
	buf     [1]expr.Value
	count   int64
	hits    int64
	emitted bool
}

// NewPagedRelCount returns the count of the relationships whose type is one of
// types; a type named twice counts once. It keeps types and never writes it.
func NewPagedRelCount(src PagedSource, types []string) *PagedRelCount {
	return &PagedRelCount{src: src, types: types}
}

// Init computes the count.
func (op *PagedRelCount) Init(ctx context.Context) error {
	op.ctx = ctx
	op.emitted = false
	op.count = 0
	if err := ctx.Err(); err != nil {
		return err
	}
	// The snapshot is taken before the deltas: in a writing statement it makes
	// every write so far visible, which is what the deltas hold.
	snap := op.src.PagedSnapshot()
	k := op.src.PagedKernel()
	counts := k.Counts(snap, op.src.PagedCountDeltas())
	var counted smallSet[uint32]
	for _, name := range op.types {
		if err := ctx.Err(); err != nil {
			return err // a statement can name a hundred thousand types
		}
		tok, ok, err := pagedToken(ctx, op.src.PagedTokens(), record.TokenRelType, name)
		if err != nil {
			return err
		}
		if !ok || counted.has(tok) {
			continue // a type never created has no relationship; one named twice counts once
		}
		counted.add(tok)
		n, exact, err := counts.Relationships(ctx, count.AnyLabel, tok, count.AnyLabel)
		if err != nil {
			return fmt.Errorf("exec: paged relationship count: %w", err)
		}
		op.hits++
		if !exact {
			n = 0
			c := k.LabelScanCursor()
			c.InitRelType(ctx, snap, tok, 0, 0)
			for c.Next() {
				n++
			}
			err := c.Err()
			c.Close()
			if err != nil {
				return fmt.Errorf("exec: paged relationship count scan: %w", err)
			}
			op.hits += n
		}
		op.count += n
	}
	return nil
}

// PlanDetail reports the counted types, as written in the pattern.
func (op *PagedRelCount) PlanDetail() string { return strings.Join(op.types, "|") }

// storageAccesses reports one read per counter, plus the relationships a
// declined counter scanned.
func (op *PagedRelCount) storageAccesses() int64 { return op.hits }

// Next emits the single count row, then end-of-stream.
func (op *PagedRelCount) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	if op.emitted {
		return false, nil
	}
	op.emitted = true
	op.buf[0] = expr.IntegerValue(op.count)
	*out = op.buf[:]
	return true, nil
}

// Close releases nothing: Init holds no resource past its return.
func (op *PagedRelCount) Close() error { return nil }
