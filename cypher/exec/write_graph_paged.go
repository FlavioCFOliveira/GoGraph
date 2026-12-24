package exec

// write_graph_paged.go — node and relationship creation in one record write
// (sprint 382 task 3450, D6b).
//
// The in-memory engine creates a node with AddNode and then gives it its
// labels and properties one call at a time (SetNodeLabel, SetNodeProperty); it
// creates a relationship untyped ([GraphMutator.AddEdgeH]) and types it and
// sets its properties afterwards. The paged engine stores a node or a
// relationship as one record whose every change writes a new version, and a
// relationship's type is fixed when its record is written, so its mutator
// creates the entity with its labels or type and its properties in one call.
// [addNodeWith] and [addEdgeTypedWith] are the places the CREATE (and MERGE)
// operators create entities: they take the one-write route when the mutator
// offers it and the old route otherwise, so the in-memory engine's behaviour
// is unchanged (D16a).

import (
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TypedRelCreator is the optional mutator capability of a storage engine whose
// relationship type is fixed at creation (the paged engine's mutator).
//
// After AddEdgeTyped and AddEdgeTypedWith the operators still issue the
// in-memory engine's typing calls (SetEdgeLabel, SetEdgeLabelAt,
// SetEdgeLabelByHandle) with the same type; an implementation accepts them as
// no-ops.
//
// Implementations follow [GraphMutator]'s concurrency contract: one operator
// tree owns one instance.
type TypedRelCreator interface {
	// AddEdgeTyped creates a relationship of type relType from src to dst with
	// weight w and returns the endpoints' NodeIDs and the relationship's
	// identity — on the paged engine its relationship id, which id(r) reports.
	AddEdgeTyped(src, dst string, w float64, relType string) (srcID, dstID graph.NodeID, handle uint64, err error)
	// AddEdgeTypedWith is AddEdgeTyped writing props with the relationship, in
	// the same record version. Its effect is AddEdgeTyped followed by one
	// by-handle property write per entry, in order: a repeated key keeps its
	// last value, and constraint enforcement and effect counting are those of
	// the property writes.
	AddEdgeTypedWith(src, dst string, w float64, relType string, props []PropEntry) (srcID, dstID graph.NodeID, handle uint64, err error)
}

// NodeCreator is the optional mutator capability of a storage engine that
// writes a created node with its labels and properties as one record version
// (the paged engine's mutator).
//
// Implementations follow [GraphMutator]'s concurrency contract: one operator
// tree owns one instance.
type NodeCreator interface {
	// AddNodeWith creates the node keyed key carrying labels and props and
	// returns its NodeID. Its effect is AddNode(key) followed by
	// SetNodeLabel for each label and SetNodeProperty for each entry, in
	// order — a repeated label is added once, a repeated key keeps its last
	// value — with their validation, constraint enforcement and effect
	// counting.
	AddNodeWith(key string, labels []string, props []PropEntry) (graph.NodeID, error)
}

// ListWriter is the optional mutator capability of a storage engine that writes several
// labels or properties of one entity as one record version (the paged engine's mutator).
// One write for each of n items stores the list of the entity n times (rmp #4048).
//
// Implementations follow [GraphMutator]'s concurrency contract: one operator
// tree owns one instance.
type ListWriter interface {
	// SetNodeLabels has the effect of SetNodeLabel for each label, in order.
	SetNodeLabels(n string, labels []string) error
	// SetNodeProperties has the effect of SetNodeProperty for each entry, in order.
	SetNodeProperties(n string, props []PropEntry) error
	// SetEdgePropertiesByHandle has the effect of SetEdgePropertyByHandle for each entry,
	// in order.
	SetEdgePropertiesByHandle(src, dst string, handle uint64, props []PropEntry) error
}

// setNodeLabels adds labels to the node keyed key: in one write when mut can.
func setNodeLabels(mut GraphMutator, key string, labels []string) error {
	if w, ok := mut.(ListWriter); ok && len(labels) > 1 {
		return w.SetNodeLabels(key, labels)
	}
	for _, l := range labels {
		if err := mut.SetNodeLabel(key, l); err != nil {
			return err
		}
	}
	return nil
}

// setProps sets props on ent: in one write when mut can. A relationship is written under
// the rule of [setRelPropByHandleOrPair].
func setProps(mut GraphMutator, ent *entityBinding, props []PropEntry) error {
	if w, ok := mut.(ListWriter); ok && len(props) > 1 {
		switch {
		case !ent.isRel:
			return w.SetNodeProperties(ent.nodeKey, props)
		case ent.relHandle != 0:
			if !relHasSlot(mut, ent.relSrcKey, ent.relDstKey, ent.relHandle) {
				return nil
			}
			return w.SetEdgePropertiesByHandle(ent.relSrcKey, ent.relDstKey, ent.relHandle, props)
		}
	}
	for i := range props {
		if err := setProp(mut, ent, props[i].Key, props[i].Value); err != nil {
			return err
		}
	}
	return nil
}

// setNewRelProps sets props on the relationship handle, which the caller has just created.
func setNewRelProps(mut GraphMutator, src, dst string, handle uint64, props []propLiteral) error {
	if w, ok := mut.(ListWriter); ok && len(props) > 1 {
		return w.SetEdgePropertiesByHandle(src, dst, handle, propEntries(props, new([]PropEntry)))
	}
	for _, p := range props {
		if err := mut.SetEdgePropertyByHandle(src, dst, handle, p.key, p.value); err != nil {
			return err
		}
	}
	return nil
}

func setProp(mut GraphMutator, ent *entityBinding, key string, v lpg.PropertyValue) error {
	if ent.isRel {
		return setRelPropByHandleOrPair(mut, ent.relSrcKey, ent.relDstKey, ent.relHandle, key, v)
	}
	return mut.SetNodeProperty(ent.nodeKey, key, v)
}

// addEdgeTyped creates the relationship (src, dst) of type relType through mut:
// with [TypedRelCreator.AddEdgeTyped] when mut implements it, with
// [GraphMutator.AddEdgeH] otherwise, the caller then typing it as before.
func addEdgeTyped(mut GraphMutator, src, dst string, w float64, relType string) (srcID, dstID graph.NodeID, handle uint64, err error) {
	if tc, ok := mut.(TypedRelCreator); ok {
		return tc.AddEdgeTyped(src, dst, w, relType)
	}
	return mut.AddEdgeH(src, dst, w)
}

// addEdgeTypedWith is [addEdgeTyped] that also writes props with the
// relationship when mut implements [TypedRelCreator]; propsWritten reports it,
// and the caller then skips its own property writes. scratch is the caller's
// reusable conversion buffer, so a row costs no allocation once it has grown.
func addEdgeTypedWith(mut GraphMutator, src, dst string, w float64, relType string, props []propLiteral, scratch *[]PropEntry) (srcID, dstID graph.NodeID, handle uint64, propsWritten bool, err error) {
	tc, ok := mut.(TypedRelCreator)
	if !ok {
		srcID, dstID, handle, err = mut.AddEdgeH(src, dst, w)
		return srcID, dstID, handle, false, err
	}
	ps := propEntries(props, scratch)
	srcID, dstID, handle, err = tc.AddEdgeTypedWith(src, dst, w, relType, ps)
	clear(ps)
	return srcID, dstID, handle, true, err
}

// addNodeWith creates the node keyed key with labels and props through mut:
// in one call when mut implements [NodeCreator], otherwise as AddNode, then
// SetNodeLabel per label, then SetNodeProperty per property — the labels
// before any property, so a property write sees the node's full label set and
// is checked under exactly the constraints the new node is subject to.
// scratch is the caller's reusable conversion buffer.
func addNodeWith(mut GraphMutator, key string, labels []string, props []propLiteral, scratch *[]PropEntry) (graph.NodeID, error) {
	if nc, ok := mut.(NodeCreator); ok {
		ps := propEntries(props, scratch)
		id, err := nc.AddNodeWith(key, labels, ps)
		clear(ps)
		return id, err
	}
	id, err := mut.AddNode(key)
	if err != nil {
		return 0, err
	}
	for _, lbl := range labels {
		if err := mut.SetNodeLabel(key, lbl); err != nil {
			return 0, err
		}
	}
	for _, p := range props {
		if err := mut.SetNodeProperty(key, p.key, p.value); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// propEntries converts props into the reusable buffer *scratch and returns
// it.
func propEntries(props []propLiteral, scratch *[]PropEntry) []PropEntry {
	ps := (*scratch)[:0]
	for _, p := range props {
		ps = append(ps, PropEntry{Key: p.key, Value: p.value})
	}
	*scratch = ps
	return ps
}
