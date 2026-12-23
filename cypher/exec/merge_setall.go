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
			if err := clearNodeProps(mut, nodeKey); err != nil {
				return err
			}
		}
		return nil
	}
	switch src := v.(type) {
	case expr.MapValue:
		props, nullKeys, err := exprMapValueToEntries(targetVar, src)
		if err != nil {
			return err
		}
		if isReplace {
			if err := clearNodeProps(mut, nodeKey); err != nil {
				return err
			}
		}
		for _, k := range nullKeys {
			if err := delNodeProp(mut, nodeKey, k); err != nil {
				return err
			}
		}
		for _, p := range props {
			if err := setNodeProp(mut, nodeKey, p.key, p.value); err != nil {
				return err
			}
		}
		return nil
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
// Each write names the instance ([setEdgeProp]) and counts one +properties. This is
// the rule [MergePattern.applyRelAction] and [SetAllProperties.writeOne] use.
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
			if err := clearEdgeProps(mut, srcKey, dstKey, handle); err != nil {
				return err
			}
		}
		return nil
	}
	switch src := v.(type) {
	case expr.MapValue:
		props, nullKeys, err := exprMapValueToEntries(targetVar, src)
		if err != nil {
			return err
		}
		if isReplace {
			if err := clearEdgeProps(mut, srcKey, dstKey, handle); err != nil {
				return err
			}
		}
		for _, k := range nullKeys {
			if err := delEdgeProp(mut, srcKey, dstKey, handle, k); err != nil {
				return err
			}
		}
		for _, p := range props {
			if err := setEdgeProp(mut, srcKey, dstKey, handle, p.key, p.value); err != nil {
				return err
			}
		}
		return nil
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
	snap := make(map[string]lpg.PropertyValue, len(srcProps))
	for k, v := range srcProps {
		snap[k] = v
	}
	if isReplace {
		if err := clearEdgeProps(mut, srcKey, dstKey, handle); err != nil {
			return err
		}
	}
	for k, v := range snap {
		if err := setEdgeProp(mut, srcKey, dstKey, handle, k, v); err != nil {
			return err
		}
	}
	return nil
}

// clearEdgeProps removes every property a whole-entity replace must tear down:
// the keys of the targeted instance's own slot, or of the per-pair store for a
// handle no slot carries ([relClearKeys]); the pair aggregate would also name
// keys only a parallel twin carries (#2502).
func clearEdgeProps(mut GraphMutator, srcKey, dstKey string, handle uint64) error {
	for k := range relClearKeys(mut, srcKey, dstKey, handle) {
		if err := delEdgeProp(mut, srcKey, dstKey, handle, k); err != nil {
			return err
		}
	}
	return nil
}

// delEdgeProp removes one property from the bound relationship alone, under
// the rule of [setEdgeProp]; -properties is not counted for a key only a
// parallel sibling carried (#2501).
func delEdgeProp(mut GraphMutator, srcKey, dstKey string, handle uint64, key string) error {
	return delRelPropByHandleOrPair(mut, srcKey, dstKey, handle, key)
}

// setEdgeProp writes one (key, value) pair to the bound relationship alone: the
// cell of its own slot, or the per-pair store for a handle-less slot (rmp
// #3137). Either write counts the +properties side effect once.
func setEdgeProp(
	mut GraphMutator,
	srcKey, dstKey string,
	handle uint64,
	key string,
	val lpg.PropertyValue,
) error {
	if err := setRelPropByHandleOrPair(mut, srcKey, dstKey, handle, key, val); err != nil {
		return fmt.Errorf("exec: MERGE ON action SetEdgeProperty %q: %w", key, err)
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
	snap := make(map[string]lpg.PropertyValue, len(srcProps))
	for k, v := range srcProps {
		snap[k] = v
	}
	if isReplace {
		if err := clearNodeProps(mut, nodeKey); err != nil {
			return err
		}
	}
	for k, v := range snap {
		if err := setNodeProp(mut, nodeKey, k, v); err != nil {
			return err
		}
	}
	return nil
}

// clearNodeProps removes every property from nodeKey. Each removal releases its
// constrained value at the mutator choke point, so none leaks as a phantom
// reservation (rmp #2358).
//
// The keys come from [nodeClearKeys], not the raw present; see its rmp #2943
// commentary. It returns a fresh set, so deleting while ranging over it is safe.
func clearNodeProps(mut GraphMutator, nodeKey string) error {
	for k := range nodeClearKeys(mut, nodeKey) {
		if err := delNodeProp(mut, nodeKey, k); err != nil {
			return err
		}
	}
	return nil
}

// delNodeProp removes one property from nodeKey. DelNodeProperty releases its
// constrained value at the mutator choke point (rmp #2358), so this no longer
// carries a registry — which is why it lost the "Constrained" suffix its old name
// promised and no longer delivered.
func delNodeProp(mut GraphMutator, nodeKey, key string) error {
	if err := mut.DelNodeProperty(nodeKey, key); err != nil {
		return err
	}
	return nil
}

// setNodeProp writes one (key,value) pair to nodeKey. SetNodeProperty enforces
// UNIQUE — releasing the node's own prior value before the check, so an idempotent
// self-set is not rejected as its own duplicate — and this returns the violation as
// an error so the enclosing statement aborts rather than silently skipping.
func setNodeProp(
	mut GraphMutator,
	nodeKey, key string,
	val lpg.PropertyValue,
) error {
	if serr := mut.SetNodeProperty(nodeKey, key, val); serr != nil {
		// A violation must reach the caller UNWRAPPED so errors.As recovers the
		// typed *ConstraintViolationError; only a genuine write failure is wrapped.
		if isConstraintViolation(serr) {
			return serr
		}
		return fmt.Errorf("exec: MERGE ON action SetNodeProperty %q: %w", key, serr)
	}
	return nil
}
