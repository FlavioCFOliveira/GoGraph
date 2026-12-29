package exec

// merge_setall.go — whole-entity ON CREATE / ON MATCH SET support for the node
// Merge and MergePattern operators.
//
// A whole-entity SET action inside a MERGE clause — `SET n = <expr>` or
// `SET n += <expr>` where the target is a node variable (not a property) — is
// handled here rather than by the per-property [parseMergeActions] path, which
// only recognises `var.key = value` and `var:Label` forms and silently drops a
// keyless `var = <rhs>` action (#2031). The right-hand side is evaluated per
// row and dispatched on the value's runtime kind, exactly as the standalone
// [SetAllProperties] operator does:
//
//   - map: write its entries (replace clears the node first; null-valued keys
//     are removed per openCypher SET-map semantics);
//   - node/relationship: copy every property from that entity;
//   - null: clear the node for `=` (replace); a no-op for `+=` (append);
//   - any other kind (scalar, list): a runtime TypeError.
//
// The MergeRelationship fast path runs the literal-map form on its relationship
// itself; every other whole-entity item of a relationship runs here, on
// MergePattern.

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// MergeSetAllAction is a whole-entity ON CREATE / ON MATCH SET action
// (`SET n = <expr>` / `SET n += <expr>`) evaluated per row. TargetVar names the
// node variable the action writes to; IsReplace selects `=` (true, replace all)
// vs `+=` (false, merge) semantics; Eval evaluates the right-hand side against
// the merged/created row.
//
// Deprecated: the engine no longer uses it: it runs the items of ON CREATE SET and ON MATCH SET with
// [MergeActions]. The items given here are skipped when their target has another form than
// a variable or `variable.key`.
type MergeSetAllAction struct {
	Eval      ExprValueEvalFn
	TargetVar string
	IsReplace bool
	// Ord is the item's position in its ON CREATE / ON MATCH list; see
	// [applyMergeItemsInOrder] (rmp #2953).
	Ord int
}

// applyMergeItemsInOrder applies one ON CREATE / ON MATCH list in source order.
// The list reaches the operators split in two — the per-property and label
// items as mergeActions, the whole-entity items as [MergeSetAllAction]s — and
// both halves are ordered by position, so a merge walk restores the order.
//
// openCypher evaluates a clause's items against a state that includes the
// changes the clause itself has made (CIP2015-10-27 "State visibility between
// clauses": "Each clause lives in its own state, which includes all the changes
// of clauses coming before it, including changes performed by itself"), and the
// plain SET clause applies its items one after another. Applying every
// per-property item before every whole-entity item made `ON MATCH SET
// n += {a: 1}, n.b = n.a + 1` read a as null, and `n += {a: 1}, n.a = 2` end with
// a = 1 (rmp #2953).
func applyMergeItemsInOrder(
	actions []mergeAction,
	setAll []MergeSetAllAction,
	applyAction func(*mergeAction) error,
	applySetAll func(MergeSetAllAction) error,
) error {
	i, j := 0, 0
	for i < len(actions) || j < len(setAll) {
		if j >= len(setAll) || (i < len(actions) && actions[i].ord <= setAll[j].Ord) {
			if err := applyAction(&actions[i]); err != nil {
				return err
			}
			i++
			continue
		}
		if err := applySetAll(setAll[j]); err != nil {
			return err
		}
		j++
	}
	return nil
}

// applyWholeEntityValueToNode applies a whole-entity SET value v to the node
// identified by nodeKey with `=` (isReplace) / `+=` semantics, dispatching on
// v's runtime kind. Constraint enforcement happens inside the mutator's property
// writes (rmp #2358); a violation is returned as an error, so the transaction
// aborts rather than the write being silently skipped.
func applyWholeEntityValueToNode(
	mut GraphMutator,
	targetVar, nodeKey string,
	isReplace bool,
	v expr.Value,
) error {
	if v == nil || expr.IsNull(v) {
		// `SET n = null` clears all properties; `SET n += null` is a no-op.
		if isReplace {
			return editNodeProps(mut, nodeKey, &PropsEdit{Replace: true, CountReplaced: true})
		}
		return nil
	}
	switch src := v.(type) {
	case expr.MapValue:
		props, nullKeys, err := exprMapValueToEntries(targetVar, src)
		if err != nil {
			return err
		}
		return editNodeProps(mut, nodeKey, &PropsEdit{Set: propEntries(props, new([]PropEntry)), Remove: nullKeys, Replace: isReplace, CountReplaced: true})
	case expr.NodeValue, expr.RelationshipValue:
		props, ok, err := entitySourceProps(mut, src)
		if err != nil || !ok {
			return err
		}
		return copyPropsToNode(mut, props, nodeKey, isReplace)
	default:
		return &expr.EvalError{Msg: fmt.Sprintf("TypeError: SET %s: expected a Map, Node or Relationship but was %s", targetVar, v.Kind())}
	}
}

// applyWholeEntityValueToEdge is [applyWholeEntityValueToNode] for a
// relationship target: the same kind dispatch (map / node / relationship / null
// / TypeError), writing to the edge identified by (srcKey, dstKey) and, when
// resolved, the stable per-instance handle.
//
// MergePattern needs this because it — not [MergeRelationship] — is the operator
// that runs whenever a MERGE pattern has an unbound endpoint, or an item other than
// a property or an all-literal map of the relationship (rmp #2510).
//
// Each write names the instance ([editEdgeProps]) and counts one +properties. This is
// the rule [MergePattern.applyItems] and [SetAllProperties] use.
func applyWholeEntityValueToEdge(
	mut GraphMutator,
	targetVar, srcKey, dstKey string,
	handle uint64,
	isReplace bool,
	v expr.Value,
) error {
	if v == nil || expr.IsNull(v) {
		// `SET r = null` clears all properties; `SET r += null` is a no-op.
		if isReplace {
			return editEdgeProps(mut, srcKey, dstKey, handle, &PropsEdit{Replace: true, CountReplaced: true})
		}
		return nil
	}
	switch src := v.(type) {
	case expr.MapValue:
		props, nullKeys, err := exprMapValueToEntries(targetVar, src)
		if err != nil {
			return err
		}
		return editEdgeProps(mut, srcKey, dstKey, handle, &PropsEdit{Set: propEntries(props, new([]PropEntry)), Remove: nullKeys, Replace: isReplace, CountReplaced: true})
	case expr.NodeValue, expr.RelationshipValue:
		props, ok, err := entitySourceProps(mut, src)
		if err != nil || !ok {
			return err
		}
		return copyPropsToEdge(mut, props, srcKey, dstKey, handle, isReplace)
	default:
		return &expr.EvalError{Msg: fmt.Sprintf("TypeError: SET %s: expected a Map, Node or Relationship but was %s", targetVar, v.Kind())}
	}
}

// nodeSourceProps returns the properties of the node nodeKey names, as the source of a
// whole-entity copy (`SET a = b`). One this transaction has deleted has none to copy:
// reading it is the error a property read of it is, as for a relationship
// ([relSourceProps]).
func nodeSourceProps(mut GraphMutator, nodeKey string) (map[string]lpg.PropertyValue, error) {
	props := mut.NodeProperties(nodeKey)
	if len(props) == 0 {
		if id, ok := mut.ResolveNodeID(nodeKey); ok && mut.IsTombstoned(id) {
			return nil, &expr.EvalError{Msg: "EntityNotFound: DeletedEntityAccess: cannot read properties of deleted node"}
		}
	}
	return props, nil
}

// entitySourceProps returns the properties of src, the node or relationship a
// whole-entity item copies. ok is false for an entity whose nodes do not resolve, which
// is copied from as nothing.
func entitySourceProps(mut GraphMutator, src expr.Value) (props map[string]lpg.PropertyValue, ok bool, err error) {
	switch v := src.(type) {
	case expr.NodeValue:
		key, found := mut.ResolveNodeLabel(graph.NodeID(v.ID))
		if !found {
			return nil, false, nil
		}
		props, err = nodeSourceProps(mut, key)
		return props, err == nil, err
	case expr.RelationshipValue:
		// The value's ID names the relationship; its nodes may hold others (rmp #3907).
		ent, found := relValueEntity(mut, v)
		if !found {
			return nil, false, nil
		}
		props, err = relSourceProps(mut, ent)
		return props, err == nil, err
	}
	return nil, false, nil
}

// copyPropsToEdge writes every entry of srcProps onto the edge with =/+=
// semantics. srcProps is snapshotted first so copying an edge onto itself is
// safe.
func copyPropsToEdge(
	mut GraphMutator,
	srcProps map[string]lpg.PropertyValue,
	srcKey, dstKey string,
	handle uint64,
	isReplace bool,
) error {
	snap := make([]PropEntry, 0, len(srcProps))
	for k, v := range srcProps {
		snap = append(snap, PropEntry{Key: k, Value: v})
	}
	return editEdgeProps(mut, srcKey, dstKey, handle, &PropsEdit{Set: snap, Replace: isReplace, CountReplaced: true})
}

// editEdgeProps applies e to the bound relationship alone: the cells of its own slot, or the
// per-pair store for a handle-less slot (rmp #3137). A key only a parallel relationship has
// does not count as removed (#2501, #2502).
func editEdgeProps(mut GraphMutator, srcKey, dstKey string, handle uint64, e *PropsEdit) error {
	ent := entityBinding{isRel: true, relSrcKey: srcKey, relDstKey: dstKey, relHandle: handle}
	if err := editProps(mut, &ent, e); err != nil {
		return fmt.Errorf("exec: MERGE ON action SetEdgeProperty: %w", err)
	}
	return nil
}

// copyPropsToNode writes every entry of srcProps onto nodeKey with =/+=
// semantics. srcProps is snapshotted first so copying a node onto itself is
// safe.
func copyPropsToNode(
	mut GraphMutator,
	srcProps map[string]lpg.PropertyValue,
	nodeKey string,
	isReplace bool,
) error {
	snap := make([]PropEntry, 0, len(srcProps))
	for k, v := range srcProps {
		snap = append(snap, PropEntry{Key: k, Value: v})
	}
	return editNodeProps(mut, nodeKey, &PropsEdit{Set: snap, Replace: isReplace, CountReplaced: true})
}

// editNodeProps applies e to nodeKey. The write enforces UNIQUE — a value the node gives up
// in it is free, so setting its own value again is no duplicate — and this returns the
// violation as an error so the enclosing statement aborts rather than silently skipping.
func editNodeProps(mut GraphMutator, nodeKey string, e *PropsEdit) error {
	if serr := editProps(mut, &entityBinding{nodeKey: nodeKey}, e); serr != nil {
		// A violation must reach the caller UNWRAPPED so errors.As recovers the
		// typed *ConstraintViolationError; only a genuine write failure is wrapped.
		if isConstraintViolation(serr) {
			return serr
		}
		return fmt.Errorf("exec: MERGE ON action SetNodeProperty: %w", serr)
	}
	return nil
}
