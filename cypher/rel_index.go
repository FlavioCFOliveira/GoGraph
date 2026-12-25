package cypher

// rel_index.go — relationship-property and relationship-type (LOOKUP) indexes
// (rmp #2166, docs/design-schema-indexes-376.md §6).
//
// The index structure and its maintenance live in graph/index/relprop. This
// file maps a parsed CREATE INDEX to an index kind and projects a property value
// to its key. The store builds and keeps the index; the statement itself is in
// paged_ddl.go.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/relprop"
)

// relKindOfIR maps a parsed CREATE INDEX to the relationship index flavour.
func relKindOfIR(t ir.IndexType) relprop.Kind {
	switch t {
	case ir.IndexTypeBTree:
		return relprop.KindBTree
	case ir.IndexTypeLookup:
		return relprop.KindLookup
	default:
		return relprop.KindHash
	}
}

// projectRelKey is the relprop key projection: a string, or an integer or
// float as a float64 key (NaN excluded, as the node numeric companion does).
// Every other kind is carried unindexed.
func projectRelKey(v any) (s string, f float64, str, ok bool) {
	if s, ok := projectStringPropValue(v); ok {
		return s, 0, true, true
	}
	if f, ok := projectNumericPropValue(v); ok {
		return "", f, false, true
	}
	return "", 0, false, false
}

// newRelIndex builds the catalogue descriptor of a relationship index: an
// unpopulated index that names its type and property. On the paged engine the
// store serves every relationship-index seek and nothing maintains this
// descriptor, so it resolves no instance and carries no interned ids (D645).
func newRelIndex(kind relprop.Kind, relType, prop string) *relprop.Index {
	return relprop.New(kind, relprop.Binding{
		Type:     relType,
		Property: prop,
		Project:  projectRelKey,
		Resolve:  func(graph.NodeID, graph.NodeID, string, func(relprop.Instance)) {},
	})
}
