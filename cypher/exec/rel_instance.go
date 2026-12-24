package exec

// rel_instance.go — relationship identity by stable handle.
//
// A relationship is identified by its stable per-edge handle, never by its
// (src, dst) endpoint pair: a pair can hold several parallel relationships.
// The helpers below are the single
// place the write operators resolve a relationship instance's own type and
// properties, its stored endpoint order, and its removal, so MERGE, DELETE,
// SET and REMOVE all name the instance the read path resolves.
//
// The instance rule is the read path's rule (see buildEdgeProps in package
// cypher): a relationship whose handle a stored slot carries owns that slot's
// property cells, the one home of its properties (rmp #3137), so it is read and
// written by handle and never through the per-pair surface, which names any one
// of the parallel relationships of the pair. A handle no slot carries names a
// relationship this transaction has deleted: it has no type, no properties, and a
// write to it does nothing, as Neo4j does — on the pair, the write reached a parallel
// relationship (rmp #3907). Only handle 0, a slot without a handle, has no other
// identity and is read and written through the per-pair surface.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// relSlotTypeReader is the optional mutator capability that reads the types of
// a relationship without a by-handle type record from its own slot (rmp #3356).
// Both engine mutator adapters implement it.
type relSlotTypeReader interface {
	// EdgeSlotTypesByHandle returns the types the slot of (src, dst) carrying
	// handle holds through its label column and the pair's overflow list, and
	// whether a slot of the pair carries handle. The caller has found no
	// by-handle type record for handle.
	EdgeSlotTypesByHandle(src, dst string, handle uint64) ([]string, bool)
}

// relInstanceLabels returns the relationship type(s) of the instance handle
// stored as (src, dst). It reads the instance's own by-handle type record, else
// its own slot's column type and the pair's overflow (a relationship created
// through the Go API has no record), and falls back to the per-pair label union
// only for handle 0, or a mutator without [relSlotTypeReader]. Reading the union
// for a recordless instance reported a parallel sibling's type (rmp #3356).
func relInstanceLabels(mut GraphMutator, src, dst string, handle uint64) []string {
	if handle != 0 {
		if labels := mut.EdgeLabelsByHandle(src, dst, handle); len(labels) > 0 {
			return labels
		}
		if r, ok := mut.(relSlotTypeReader); ok {
			labels, _ := r.EdgeSlotTypesByHandle(src, dst, handle)
			return labels
		}
	}
	return mut.EdgeLabels(src, dst)
}

// relHasSlot reports whether handle names a stored relationship of the
// directed pair (src, dst): one whose properties are the cells of its own slot.
func relHasSlot(mut GraphMutator, src, dst string, handle uint64) bool {
	return handle != 0 && mut.HasEdgeHandle(src, dst, handle)
}

// relInstanceProps returns the property map of the instance handle stored as
// (src, dst): the cells of its own slot, none for a handle no slot carries. Only
// handle 0 is read from the per-pair store, which is a parallel sibling's as well.
func relInstanceProps(mut GraphMutator, src, dst string, handle uint64) map[string]lpg.PropertyValue {
	if handle != 0 {
		return mut.EdgePropertiesByHandle(src, dst, handle)
	}
	return mut.EdgeProperties(src, dst)
}

// relSourceProps returns the properties of the relationship ent names, as the source
// of a whole-entity copy (`SET n = r`). A relationship this transaction has deleted has
// none to copy: reading it is the error a property read of it is.
func relSourceProps(mut GraphMutator, ent entityBinding) (map[string]lpg.PropertyValue, error) {
	if ent.relHandle != 0 && !mut.HasEdgeHandle(ent.relSrcKey, ent.relDstKey, ent.relHandle) {
		return nil, &expr.EvalError{Msg: "EntityNotFound: DeletedEntityAccess: cannot read properties of deleted relationship"}
	}
	return relInstanceProps(mut, ent.relSrcKey, ent.relDstKey, ent.relHandle), nil
}

// setRelPropByHandleOrPair writes key=value on the relationship handle of
// (src, dst): on its own slot, through the per-pair surface for handle 0, and
// nowhere when no slot carries handle (see the file comment). It is the single
// write rule of every operator that sets a relationship property, so they all
// write what the read path reads (rmp #3137).
func setRelPropByHandleOrPair(mut GraphMutator, src, dst string, handle uint64, key string, value lpg.PropertyValue) error {
	if handle == 0 {
		return mut.SetEdgeProperty(src, dst, key, value)
	}
	if !relHasSlot(mut, src, dst, handle) {
		return nil
	}
	return mut.SetEdgePropertyByHandle(src, dst, handle, key, value)
}

// delRelPropByHandleOrPair removes key from the relationship handle of
// (src, dst), under the rule of [setRelPropByHandleOrPair]. When the mutator
// implements [relInstancePropRemover] the by-handle removal goes through it, so
// -properties is gated on the targeted instance's own cells (#2500, #2501).
func delRelPropByHandleOrPair(mut GraphMutator, src, dst string, handle uint64, key string) error {
	if handle == 0 {
		return mut.DelEdgeProperty(src, dst, key)
	}
	if !relHasSlot(mut, src, dst, handle) {
		return nil
	}
	if m, ok := mut.(relInstancePropRemover); ok {
		return m.DelEdgePropertyOnInstance(src, dst, handle, key)
	}
	return mut.DelEdgePropertyByHandle(src, dst, handle, key)
}

// relInstanceHasType reports whether the instance handle stored as (src, dst)
// carries relType. An empty relType matches every instance.
func relInstanceHasType(mut GraphMutator, src, dst string, handle uint64, relType string) bool {
	if relType == "" {
		return true
	}
	return containsLabel(relInstanceLabels(mut, src, dst, handle), relType)
}

// containsLabel reports whether labels contains want.
func containsLabel(labels []string, want string) bool {
	for _, l := range labels {
		if l == want {
			return true
		}
	}
	return false
}

// relStoredOrder returns the adjacency order (start, end) under which the
// relationship instance handle is stored, given its endpoints in either order,
// and whether handle names a stored instance of the pair at all. Storage is
// directed (rmp #3072), so a handle is held by exactly one order; a self-loop's
// two orders are the same pair.
func relStoredOrder(mut GraphMutator, a, b string, handle uint64) (start, end string, ok bool) {
	if handle == 0 {
		return a, b, false
	}
	if mut.HasEdgeHandle(a, b, handle) {
		return a, b, true
	}
	if a != b && mut.HasEdgeHandle(b, a, handle) {
		return b, a, true
	}
	return a, b, false
}

// relValueEntity resolves a post-projection relationship value to the stored
// instance it names: its endpoints in STORAGE order and its handle (the value's
// ID since rmp #2317). The value's StartID/EndID are normalised because a value
// bound through an undirected pattern can carry them in traversal order, and
// every edge mutator
// is keyed by the stored order (rmp #2945, the value-form twin of #2817).
func relValueEntity(mut GraphMutator, v expr.RelationshipValue) (entityBinding, bool) {
	srcKey, srcOK := mut.ResolveNodeLabel(graph.NodeID(v.StartID))
	dstKey, dstOK := mut.ResolveNodeLabel(graph.NodeID(v.EndID))
	if !srcOK || !dstOK {
		return entityBinding{}, false
	}
	st, en := relStorageDirection(mut, srcKey, dstKey, v.ID)
	return entityBinding{isRel: true, relSrcKey: st, relDstKey: en, relHandle: v.ID}, true
}

// removeBoundRelationship removes the ONE relationship a DELETE target names,
// given its endpoints (in either order) and its handle, and returns the removed
// instance's type and properties for the row's deleted-entity snapshot.
//
// A handle that names a stored instance of the pair removes exactly that
// instance ([GraphMutator.RemoveEdgeByHandle]) and snapshots its own metadata.
// A value that names no stored instance falls back to the pair removal only
// when the pair holds a slot without a handle — handle 0, or the positional
// identity a graph without handles emits — because that is the only identity
// such a slot has. A non-zero handle that no slot carries names an instance
// already removed, and removes nothing (rmp #2940); its removal by handle is
// still issued so that an instance a concurrent transaction removed records a
// serialization conflict instead of a silent no-op (rmp #2986).
//
// wantType selects whether the removed instance's type is resolved; callers
// whose deleted-row value already carries its type pass false and skip the read.
func removeBoundRelationship(mut GraphMutator, srcKey, dstKey string, handle uint64, wantType bool) (relType string, props expr.MapValue) {
	if st, en, ok := relStoredOrder(mut, srcKey, dstKey, handle); ok {
		// The rule of relInstanceProps: relStoredOrder found the slot, so the
		// instance's own cells are its properties, even when there are none.
		raw := mut.EdgePropertiesByHandle(st, en, handle)
		if wantType {
			if labels := relInstanceLabels(mut, st, en, handle); len(labels) > 0 {
				relType = labels[0]
			}
		}
		props = exprMapFromLPGProps(raw)
		mut.RemoveEdgeByHandle(st, en, handle)
		mut.DecEdgeCreateCount(st, en)
		return relType, props
	}
	if handle != 0 && !pairHasHandlelessSlot(mut, srcKey, dstKey) {
		// The value names a handled instance that is no longer stored. Removing
		// the pair's first slot here would delete a DIFFERENT relationship, so
		// nothing is removed by position. Two causes reach this point, and the
		// stored-entry probe above cannot tell them apart:
		//
		//   - this transaction already deleted it — an earlier row of the same
		//     statement (an undirected match binds one relationship on two rows)
		//     or an earlier statement (rmp #2940);
		//   - a concurrent transaction removed it, with its removal still in
		//     flight or committed after this transaction's snapshot (rmp #2986).
		//
		// The removal by handle is still issued: the engine's first-updater-wins
		// check on the endpoints runs before its presence probe, so the second
		// cause records a serialization conflict on this transaction, while the
		// first finds the claim already held and removes nothing. Returning
		// without the call lost the peer case silently: the peer rolled back,
		// the relationship came back, and this transaction committed a delete
		// that never happened.
		mut.RemoveEdgeByHandle(srcKey, dstKey, handle)
		return "", nil
	}
	st, en := srcKey, dstKey
	if !mut.HasEdge(st, en) && mut.HasEdge(en, st) {
		st, en = en, st
	}
	if wantType {
		if labels := mut.EdgeLabels(st, en); len(labels) > 0 {
			relType = labels[0]
		}
	}
	props = exprMapFromLPGProps(mut.EdgeProperties(st, en))
	removeEdgeEitherDirection(mut, st, en)
	return relType, props
}

// pairHasHandlelessSlot reports whether either order of the pair stores a slot
// stamped without a handle. Only such a slot can be named by a relationship
// value whose identity is not a stored handle.
func pairHasHandlelessSlot(mut GraphMutator, a, b string) bool {
	for _, h := range mut.EdgeHandles(a, b, nil) {
		if h == 0 {
			return true
		}
	}
	for _, h := range mut.EdgeHandles(b, a, nil) {
		if h == 0 {
			return true
		}
	}
	return false
}

// RelationshipValueFromCols resolves the relationship a row binds through the
// Expand triplet rc to the value a read of the same variable produces: its
// stable handle as ID, its endpoints in STORAGE order, and the properties of
// the instance's own slot. It also returns the instance's stored type set, from which the
// caller picks the type its pattern accepted.
//
// The instance is resolved exactly as a SET on the same variable resolves its
// target ([resolveRelBinding]): by handle, and normalised to storage order, so
// a value read from a write-path map names the instance the write path
// mutates (rmp #2960). ok is false when the triplet does not hold resolvable
// endpoint ids.
func RelationshipValueFromCols(mut GraphMutator, rc RelCols, row Row) (v expr.RelationshipValue, types []string, ok bool) {
	ent, err := resolveRelBinding(&rc, row, mut)
	if err != nil {
		return expr.RelationshipValue{}, nil, false
	}
	// resolveRelBinding verified both endpoint cells are IntegerValue.
	srcIV, srcOK := row[rc.SrcCol].(expr.IntegerValue)
	dstIV, dstOK := row[rc.DstCol].(expr.IntegerValue)
	if !srcOK || !dstOK {
		return expr.RelationshipValue{}, nil, false
	}
	srcID, dstID := uint64(srcIV), uint64(dstIV)
	if srcKey, _ := mut.ResolveNodeLabel(graph.NodeID(srcID)); ent.relSrcKey != srcKey {
		srcID, dstID = dstID, srcID
	}
	return expr.RelationshipValue{
		ID:         ent.relHandle,
		StartID:    srcID,
		EndID:      dstID,
		Properties: exprMapFromLPGProps(relInstanceProps(mut, ent.relSrcKey, ent.relDstKey, ent.relHandle)),
	}, relInstanceLabels(mut, ent.relSrcKey, ent.relDstKey, ent.relHandle), true
}
