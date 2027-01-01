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
// [createNode] and [addEdgeTypedWith] are the places the CREATE (and MERGE)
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

// KeylessNodeCreator is the optional mutator capability of a storage engine whose nodes need no
// user key (the paged engine's mutator). The CREATE and MERGE operators then mint no key: a later
// write names the node by the key that [GraphMutator.ResolveNodeLabel] gives for its NodeID.
//
// Implementations follow [GraphMutator]'s concurrency contract: one operator
// tree owns one instance.
type KeylessNodeCreator interface {
	// CreateNode creates a node without a user key carrying labels and props and returns its
	// NodeID. For the labels and props its effect is that of [NodeCreator]'s AddNodeWith.
	CreateNode(labels []string, props []PropEntry) (graph.NodeID, error)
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
	// RemoveNodeLabels has the effect of RemoveNodeLabel for each label, in order.
	RemoveNodeLabels(n string, labels []string) error
	// UniqueProperties returns the properties under a UNIQUE constraint of one of labels, and
	// for no labels those of every constraint, of relationship types too.
	UniqueProperties(labels []string) ([]string, error)
	// EditNodeProperties applies e to the properties of n.
	EditNodeProperties(n string, e *PropsEdit) error
	// EditEdgePropertiesByHandle applies e to the properties of the relationship handle.
	EditEdgePropertiesByHandle(src, dst string, handle uint64, e *PropsEdit) error
}

// PropsEdit is a change of the properties of one entity, written at once.
type PropsEdit struct {
	// Set are the properties to set, in order: a repeated key keeps its last value. Each
	// counts as one property set.
	Set []PropEntry
	// Remove are the keys to remove, before Set. One the entity has counts as removed.
	Remove []string
	// Replace removes every property before Set. Those Set gives a new value count as
	// removed too when CountReplaced is true.
	Replace, CountReplaced bool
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

// removeNodeLabels removes labels from the node keyed key: in one write when mut can.
func removeNodeLabels(mut GraphMutator, key string, labels []string) error {
	if w, ok := mut.(ListWriter); ok && len(labels) > 1 {
		return w.RemoveNodeLabels(key, labels)
	}
	for _, l := range labels {
		if err := mut.RemoveNodeLabel(key, l); err != nil {
			return err
		}
	}
	return nil
}

// setProps sets props on ent: see editProps.
func setProps(mut GraphMutator, ent *entityBinding, props []PropEntry) error {
	return editProps(mut, ent, &PropsEdit{Set: props})
}

// editProps applies e to ent: in one write when mut can. A relationship is written under
// the rule of [setRelPropByHandleOrPair].
func editProps(mut GraphMutator, ent *entityBinding, e *PropsEdit) error {
	if w, ok := mut.(ListWriter); ok && (e.Replace || len(e.Set)+len(e.Remove) > 1) {
		switch {
		case !ent.isRel:
			return w.EditNodeProperties(ent.nodeKey, e)
		case ent.relHandle != 0:
			if !relHasSlot(mut, ent.relSrcKey, ent.relDstKey, ent.relHandle) {
				return nil
			}
			return w.EditEdgePropertiesByHandle(ent.relSrcKey, ent.relDstKey, ent.relHandle, e)
		}
	}
	if e.Replace {
		var keys map[string]struct{}
		if ent.isRel {
			keys = relClearKeys(mut, ent.relSrcKey, ent.relDstKey, ent.relHandle)
		} else {
			keys = nodeClearKeys(mut, ent.nodeKey)
		}
		if !e.CountReplaced {
			for i := range e.Set {
				delete(keys, e.Set[i].Key)
			}
		}
		for k := range keys {
			if err := delProp(mut, ent, k); err != nil {
				return err
			}
		}
	}
	for _, k := range e.Remove {
		if err := delProp(mut, ent, k); err != nil {
			return err
		}
	}
	for i := range e.Set {
		if err := setProp(mut, ent, e.Set[i].Key, e.Set[i].Value); err != nil {
			return err
		}
	}
	return nil
}

// setNewRelProps sets props on the relationship handle, which the caller has just created.
func setNewRelProps(mut GraphMutator, src, dst string, handle uint64, props []propLiteral) error {
	if w, ok := mut.(ListWriter); ok && len(props) > 1 {
		return w.EditEdgePropertiesByHandle(src, dst, handle, &PropsEdit{Set: propEntries(props, new([]PropEntry))})
	}
	for _, p := range props {
		if err := mut.SetEdgePropertyByHandle(src, dst, handle, p.key, p.value); err != nil {
			return err
		}
	}
	return nil
}

func delProp(mut GraphMutator, ent *entityBinding, key string) error {
	if ent.isRel {
		return delRelPropByHandleOrPair(mut, ent.relSrcKey, ent.relDstKey, ent.relHandle, key)
	}
	return mut.DelNodeProperty(ent.nodeKey, key)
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

// createNode creates a node with labels and props through mut and returns its NodeID: without a
// user key when mut implements [KeylessNodeCreator], else under a key minted with infix
// ([mintNodeKey]). scratch is the caller's reusable conversion buffer.
func createNode(mut GraphMutator, infix string, labels []string, props []propLiteral, scratch *[]PropEntry) (graph.NodeID, error) {
	kc, ok := mut.(KeylessNodeCreator)
	if !ok {
		return addNodeWith(mut, mintNodeKey(mut, infix), labels, props, scratch)
	}
	ps := propEntries(props, scratch)
	id, err := kc.CreateNode(labels, ps)
	clear(ps)
	return id, err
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
