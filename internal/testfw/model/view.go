package model

import (
	"maps"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
)

// Node is one node of a View, returned by View.Node. It is a copy the caller
// owns.
type Node[N comparable] struct {
	// Key is the user key; meaningful only when HasKey is true.
	Key N
	// HasKey reports a node created by CreateKeyedNode or MergeNode.
	HasKey bool
	// Labels are the node's labels in ascending order.
	Labels []string
	// Props are the node's properties.
	Props map[string]value.PropertyValue
}

// Rel is one relationship of a View, returned by View.Rel. It is a copy the
// caller owns.
type Rel[W any] struct {
	Src, Dst uint64
	Type     string
	Weight   W
	Props    map[string]value.PropertyValue
}

// View is one immutable version of a Graph. It is safe for concurrent use.
type View[N comparable, W any] struct {
	st      *state[N, W]
	version uint64
}

// Version returns the version v shows.
func (v *View[N, W]) Version() uint64 { return v.version }

// Order returns the number of nodes.
func (v *View[N, W]) Order() int { return len(v.st.nodes) }

// Size returns the number of relationships.
func (v *View[N, W]) Size() int { return len(v.st.rels) }

// NodeIDs returns the node ids in ascending order.
func (v *View[N, W]) NodeIDs() []uint64 { return sortedKeys(v.st.nodes) }

// RelIDs returns the relationship ids in ascending order.
func (v *View[N, W]) RelIDs() []uint64 { return sortedKeys(v.st.rels) }

// Node returns node id, and false when it is not live at this version.
func (v *View[N, W]) Node(id uint64) (Node[N], bool) {
	n, ok := v.st.nodes[id]
	if !ok {
		return Node[N]{}, false
	}
	return Node[N]{Key: n.key, HasKey: n.hasKey, Labels: slices.Sorted(maps.Keys(n.labels)), Props: maps.Clone(n.props)}, true
}

// Rel returns relationship id, and false when it is not live at this version.
func (v *View[N, W]) Rel(id uint64) (Rel[W], bool) {
	r, ok := v.st.rels[id]
	if !ok {
		return Rel[W]{}, false
	}
	return Rel[W]{Src: r.src, Dst: r.dst, Type: r.typ, Weight: r.w, Props: maps.Clone(r.props)}, true
}

// Indexes returns the declared property indexes in creation order.
func (v *View[N, W]) Indexes() []paged.IndexSpec { return slices.Clone(v.st.indexes) }

// Constraints returns the declared constraints in creation order.
func (v *View[N, W]) Constraints() []paged.ConstraintSpec { return slices.Clone(v.st.uniques) }
