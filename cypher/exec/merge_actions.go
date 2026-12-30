package exec

// merge_actions.go — the items of ON CREATE SET and ON MATCH SET (rmp #4082).
//
// They are two plans of SET operators, the same a SET clause has, and not a part of the
// MERGE operators: an item means the same in both places because the same code does it.

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// mergeSource is a MERGE operator, which tells what the last row it gave stands for.
type mergeSource interface {
	Operator
	// branch reports whether the pattern was created for that row, and whether more rows
	// of the same search follow it.
	branch() (created, more bool)
}

// MergeBranch is the plan of the items of ON CREATE SET or of ON MATCH SET. Plan gives one
// row for the row Arg holds. The zero value has no items.
type MergeBranch struct {
	Plan Operator
	Arg  *Argument
}

// MergeActions runs, for each row of a MERGE, the items of ON CREATE SET when the pattern
// was created for the row, and those of ON MATCH SET when it was found.
//
// All rows of one search are written before the first of them goes on, and before the MERGE
// searches for its next input row, which finds what they wrote.
//
// It is NOT safe for concurrent use.
type MergeActions struct {
	child    Operator
	merge    mergeSource
	mutator  GraphMutator
	onCreate MergeBranch
	onMatch  MergeBranch
	ctx      context.Context //nolint:containedctx // stored for per-Next ctx check
	rows     []Row           // written, and not given yet
	mem      rowMemory       // of rows, but for those that the MERGE keeps and charges
	next     int
	pull     Row
}

// NewMergeActions returns the operator over merge, a [Merge], a [MergePattern] or a
// [MergeRelationship]; any other operator is an error.
func NewMergeActions(merge Operator, onCreate, onMatch MergeBranch, mutator GraphMutator) (*MergeActions, error) {
	src, ok := UnwrapProfiled(merge).(mergeSource)
	if !ok {
		return nil, fmt.Errorf("exec: MergeActions over %T, which is no MERGE", UnwrapProfiled(merge))
	}
	return &MergeActions{child: merge, merge: src, mutator: mutator, onCreate: onCreate, onMatch: onMatch}, nil
}

// Init initialises the MERGE. The branches are initialised for each row.
func (op *MergeActions) Init(ctx context.Context) error {
	op.ctx = ctx
	op.rows, op.next = op.rows[:0], 0
	op.mem.begin(ctx)
	return op.child.Init(ctx)
}

// Next gives the next row, after the items of its branch.
func (op *MergeActions) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	if op.next == len(op.rows) {
		clear(op.rows)
		op.rows, op.next = op.rows[:0], 0
		op.mem.drop()
		if err := op.fill(); err != nil || len(op.rows) == 0 {
			return false, err
		}
	}
	*out = op.rows[op.next]
	op.next++
	return true, nil
}

// fill pulls the rows of one search and runs their items.
func (op *MergeActions) fill() error {
	for more := true; more; {
		if err := op.ctx.Err(); err != nil {
			return err
		}
		row, ok, err := nextRow(op.child, &op.pull)
		if err != nil || !ok {
			return err
		}
		var created bool
		created, more = op.merge.branch()
		b := &op.onMatch
		if created {
			b = &op.onCreate
		}
		if b.Plan != nil {
			if len(op.rows) > 0 {
				refreshEntities(row, op.mutator) // the rows before it may hold the same entities
			}
			given := row
			if row, err = b.run(op.ctx, row, &op.pull); err != nil {
				return err
			}
			if len(row) > 0 && &row[0] != &given[0] { // a row of the items, not that of the MERGE
				if err := op.mem.keep(row); err != nil {
					return err
				}
			}
		}
		if err := op.mem.keepBytes(memEagerEntry); err != nil {
			return err
		}
		op.rows = append(op.rows, row)
	}
	if len(op.rows) > 1 {
		for _, row := range op.rows {
			refreshEntities(row, op.mutator)
		}
	}
	return nil
}

// run does the items over row, and returns it without the columns they added.
func (b *MergeBranch) run(ctx context.Context, row Row, pull *Row) (Row, error) {
	b.Arg.SetOuterRow(row)
	if err := b.Plan.Init(ctx); err != nil {
		return nil, err
	}
	out, ok, err := nextRow(b.Plan, pull)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("exec: MergeActions: the items of a row gave no row")
	}
	return out[:len(row):len(row)], nil
}

// Close closes the MERGE and both branches.
func (op *MergeActions) Close() error {
	op.rows = nil
	op.mem.end()
	err := op.child.Close()
	for _, b := range []*MergeBranch{&op.onCreate, &op.onMatch} {
		if b.Plan != nil {
			err = errors.Join(err, b.Plan.Close())
		}
	}
	return err
}

// refreshEntities gives every node and relationship value of row the labels and properties
// the entity now has. A node held by its id is read when it is used.
func refreshEntities(row Row, mut GraphMutator) {
	for _, cell := range row {
		switch v := cell.(type) {
		case expr.NodeValue:
			if key, ok := mut.ResolveNodeLabel(graph.NodeID(v.ID)); ok {
				refreshNodeCells(row, mut, key)
			}
		case expr.RelationshipValue:
			if ent, ok := relValueEntity(mut, v); ok {
				refreshRelCells(row, mut, ent.relSrcKey, ent.relDstKey, ent.relHandle)
			}
		}
	}
}
