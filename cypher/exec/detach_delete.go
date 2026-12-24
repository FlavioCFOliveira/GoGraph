package exec

// detach_delete.go — DetachDelete write operator (task-274).
//
// DetachDelete removes all incident edges from a node, then "deletes" the node
// (strips its labels and properties). It is the safe form of DELETE for nodes
// that may have relationships.
//
// # Enumeration strategy
//
// Outgoing edges are removed in bulk via graphMutator.RemoveAllEdgesFrom.
// Incoming edges are enumerated in the transaction's own view via
// [inNeighboursInTx] (rmp #2884), one entry per incoming arc. Each incoming
// edge is removed with graphMutator.RemoveEdge, which takes out one slot per
// call, so a source with k parallel arcs is listed k times (rmp #2988), before
// the node itself is cleaned up.
//
// Snapshot before mutate: outgoing and incoming neighbour lists are
// captured into local slices before the removal loop begins so that the
// removal itself does not invalidate an in-progress iterator.
//
// # Concurrency
//
// DetachDelete is NOT safe for concurrent use.

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// DetachDelete removes all incident edges from a node and then strips the
// node's labels and properties.
//
// DetachDelete is NOT safe for concurrent use.
type DetachDelete struct {
	child        Operator
	mutator      GraphMutator
	ctx          context.Context //nolint:containedctx // stored for per-Next ctx check
	schema       map[string]int
	targetEvalFn TargetEvalFn
	reg          *ConstraintRegistry // nil means no registry maintenance
	nodeVar      string

	// pull receives every child Next call of this operator (see nextRow), so the
	// per-row pull does not heap-allocate its receiver.
	pull Row
}

// NewDetachDelete creates a DetachDelete operator.
func NewDetachDelete(
	nodeVar string,
	schema map[string]int,
	child Operator,
	mutator GraphMutator,
) *DetachDelete {
	return &DetachDelete{
		nodeVar: nodeVar,
		schema:  schema,
		child:   child,
		mutator: mutator,
	}
}

// WithConstraintRegistry attaches a ConstraintRegistry so DetachDelete
// releases unique-constraint value reservations when a node is deleted.
// Returns op for chaining.
func (op *DetachDelete) WithConstraintRegistry(reg *ConstraintRegistry) *DetachDelete {
	op.reg = reg
	return op
}

// WithTargetEvalFn attaches a per-row evaluator for non-variable DETACH
// DELETE targets (subscripts, property access, …).
func (op *DetachDelete) WithTargetEvalFn(fn TargetEvalFn) *DetachDelete {
	op.targetEvalFn = fn
	return op
}

// Init initialises the operator and its child.
func (op *DetachDelete) Init(ctx context.Context) error {
	op.ctx = ctx
	return op.child.Init(ctx)
}

// Next pulls one row from the child, removes all incident edges of the bound
// node, then strips the node's labels and properties.
func (op *DetachDelete) Next(out *Row) (bool, error) {
	if err := op.ctx.Err(); err != nil {
		return false, err
	}

	childRow, ok, err := nextRow(op.child, &op.pull)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	var nodeID graph.NodeID
	if op.targetEvalFn != nil {
		v, evalErr := op.targetEvalFn(childRow)
		if evalErr != nil {
			return false, fmt.Errorf("exec: DetachDelete %q: %w", op.nodeVar, evalErr)
		}
		if v == nil || expr.IsNull(v) {
			*out = childRow
			return true, nil
		}
		switch tv := v.(type) {
		case expr.NodeValue:
			nodeID = graph.NodeID(tv.ID)
		case expr.IntegerValue:
			nodeID = graph.NodeID(tv)
		case expr.RelationshipValue:
			srcKey, srcOK := op.mutator.ResolveNodeLabel(graph.NodeID(tv.StartID))
			dstKey, dstOK := op.mutator.ResolveNodeLabel(graph.NodeID(tv.EndID))
			if srcOK && dstOK {
				removeBoundRelationship(op.mutator, srcKey, dstKey, tv.ID, false)
			}
			*out = childRow
			return true, nil
		case expr.PathValue:
			// DETACH DELETE on a path: detach-delete every node in
			// the path. Relationships are removed implicitly via the
			// per-node incident-edge sweep. Per-node delete uses the
			// helper below.
			if err := op.detachDeletePath(tv); err != nil {
				return false, err
			}
			*out = childRow
			return true, nil
		default:
			*out = childRow
			return true, nil
		}
	} else {
		// Schema-direct path: peek for RelationshipValue / PathValue
		// before delegating to resolveNodeIDFromRow (which only
		// handles node IDs).
		if colIdx, ok := op.schema[op.nodeVar]; ok && colIdx < len(childRow) {
			switch tv := childRow[colIdx].(type) {
			case expr.RelationshipValue:
				srcKey, srcOK := op.mutator.ResolveNodeLabel(graph.NodeID(tv.StartID))
				dstKey, dstOK := op.mutator.ResolveNodeLabel(graph.NodeID(tv.EndID))
				if srcOK && dstOK {
					removeBoundRelationship(op.mutator, srcKey, dstKey, tv.ID, false)
				}
				*out = childRow
				return true, nil
			case expr.PathValue:
				if err := op.detachDeletePath(tv); err != nil {
					return false, err
				}
				*out = childRow
				return true, nil
			}
		}
		var err error
		nodeID, err = resolveNodeIDFromRow(op.nodeVar, op.schema, childRow)
		if err != nil {
			if errors.Is(err, errNullTarget) {
				*out = childRow
				return true, nil
			}
			return false, fmt.Errorf("exec: DetachDelete %q: %w", op.nodeVar, err)
		}
	}
	nodeKey, resolved := op.mutator.ResolveNodeLabel(nodeID)
	if !resolved {
		*out = childRow
		return true, nil
	}

	// Snapshot incoming neighbours before mutation (required for directed
	// graphs: RemoveAllEdgesFrom only removes outgoing edges from the
	// adjacency layer; incoming edges from other nodes pointing at nodeKey
	// must still be removed one-by-one via RemoveEdge).
	// Read in THIS transaction's view (rmp #2884): an incoming relationship its
	// snapshot holds is removed even when a concurrent transaction has already
	// taken it out of the present — the removal then collides with that
	// transaction's adjacency claim instead of silently leaving the arc for its
	// rollback to restore into a deleted node.
	incoming := inNeighboursInTx(op.mutator, nodeKey)

	// The per-Next ctx check above is per node; a supernode's incident-edge
	// sweep is O(degree), so poll ctx.Err()
	// every 4096 edges (canonical stride) to keep a high-degree DETACH
	// DELETE interruptible. Returning an error here propagates out of
	// Next; the surrounding write path rolls the storage transaction back.

	// Remove all outgoing edges in O(degree) via the bulk path.
	if err := op.ctx.Err(); err != nil {
		return false, err
	}
	op.mutator.RemoveAllEdgesFrom(nodeKey)

	// Remove all incoming edges (directed-graph case: not covered by
	// RemoveAllEdgesFrom; undirected mirrors are already gone).
	swept := 0
	for _, src := range incoming {
		if swept&0xFFF == 0 {
			if err := op.ctx.Err(); err != nil {
				return false, err
			}
		}
		swept++
		op.mutator.RemoveEdge(src, nodeKey)
	}

	// Strip all labels. Every constrained value the node holds is given back by
	// RemoveNodeLabel itself, at the mutator choke point (rmp #2358): detaching a
	// label releases exactly the values reserved under it, and the labels are
	// stripped BEFORE the properties, so each value is still readable when its
	// label goes. The bulk release that used to stand here would now be a SECOND
	// release of the same reservations, and a release is not idempotent — it would
	// hand a live value back and admit a genuine duplicate afterwards.
	nodeLabels := labelsInTx(op.mutator, nodeKey)
	// Stripping the node's labels and properties is internal teardown, not a
	// user-visible side effect: openCypher declares DELETE as -nodes only
	// (#2212). Suppress effect counting for the span.
	resumeCounting := suppressEffectCounting(op.mutator)
	for _, lbl := range nodeLabels {
		if err := op.mutator.RemoveNodeLabel(nodeKey, lbl); err != nil {
			resumeCounting()
			return false, err
		}
	}
	// Strip all properties.
	for k := range op.mutator.NodeProperties(nodeKey) {
		if err := op.mutator.DelNodeProperty(nodeKey, k); err != nil {
			resumeCounting()
			return false, err
		}
	}
	resumeCounting()
	// Tombstone the node so subsequent scans treat it as absent.
	op.mutator.RemoveNode(nodeKey)

	*out = op.markRowDeleted(childRow, nodeID)
	return true, nil
}

// markRowDeleted returns row with the target variable's column marked Deleted,
// so a later property or label read raises EntityNotFound, as after DELETE
// ([DeleteNode.markRowDeleted]), instead of answering from a node value an
// earlier projection materialised (rmp #3782). The row is returned unchanged when
// the target is not a variable of the row.
func (op *DetachDelete) markRowDeleted(row Row, nodeID graph.NodeID) Row {
	col, ok := op.schema[op.nodeVar]
	if !ok || col >= len(row) {
		return row
	}
	out := make(Row, len(row))
	copy(out, row)
	out[col] = expr.NodeValue{ID: uint64(nodeID), Deleted: true}
	return out
}

// Close closes the child operator.
func (op *DetachDelete) Close() error {
	return op.child.Close()
}

// detachDeletePath performs DETACH DELETE on every node in p. Each node
// has its incident edges removed and its labels and properties stripped.
// Relationships are deleted implicitly via the incident-edge sweep, so
// duplicate or path-internal edges are handled automatically.
func (op *DetachDelete) detachDeletePath(p expr.PathValue) error {
	// One counter spans every node in the path: a path through a
	// supernode still sweeps O(degree) edges in this single Next(), so
	// poll ctx.Err() every 4096 edges (canonical stride). An error is
	// returned to Next, and the write path rolls the storage transaction
	// back.
	swept := 0
	for _, n := range p.Nodes {
		nodeKey, resolved := op.mutator.ResolveNodeLabel(graph.NodeID(n.ID))
		if !resolved {
			continue
		}
		// Snapshot incoming before the bulk outgoing removal.
		incoming := inNeighboursInTx(op.mutator, nodeKey)

		// Remove all outgoing edges in O(degree) via the bulk path.
		if swept&0xFFF == 0 {
			if err := op.ctx.Err(); err != nil {
				return err
			}
		}
		op.mutator.RemoveAllEdgesFrom(nodeKey)
		swept++ // count the bulk call as one unit for ctx-check pacing

		for _, src := range incoming {
			if swept&0xFFF == 0 {
				if err := op.ctx.Err(); err != nil {
					return err
				}
			}
			swept++
			op.mutator.RemoveEdge(src, nodeKey)
		}
		// See the twin above: RemoveNodeLabel releases, so a bulk release here would
		// be a second one (rmp #2358).
		pathLabels := labelsInTx(op.mutator, nodeKey)
		// Stripping the node's labels and properties is internal teardown, not a
		// user-visible side effect: openCypher declares DELETE as -nodes only
		// (#2212). Suppress effect counting for the span.
		resumeCounting := suppressEffectCounting(op.mutator)
		for _, lbl := range pathLabels {
			if err := op.mutator.RemoveNodeLabel(nodeKey, lbl); err != nil {
				resumeCounting()
				return err
			}
		}
		for k := range op.mutator.NodeProperties(nodeKey) {
			if err := op.mutator.DelNodeProperty(nodeKey, k); err != nil {
				resumeCounting()
				return err
			}
		}
		resumeCounting()
		op.mutator.RemoveNode(nodeKey)
	}
	return nil
}
