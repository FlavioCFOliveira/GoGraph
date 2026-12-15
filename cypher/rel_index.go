package cypher

// rel_index.go — relationship-property and relationship-type (LOOKUP) indexes
// (rmp #2166, docs/design-schema-indexes-376.md §6).
//
// The index structure and its maintenance live in graph/index/relprop. This
// file is the engine's side of it:
//
//   - how a relationship instance is READ ([relResolver]): the stable edge
//     handle, the per-handle type record and the per-handle property, exactly
//     the route a query reads a bound relationship through (lazyRelResolver's
//     ByHandle route), so the index can never disagree with the scan it
//     replaces;
//   - the commit-time state ([commitNodeState.RelationshipInstances]), which
//     resolves a pair as the committing transaction's commit produces it
//     (rmp #2931), never from other transactions' uncommitted writes;
//   - the DDL ([Engine.runCreateRelIndex]), the backfill and the recovery
//     rebuild ([Engine.registerRecoveredRelIndex]).
//
// # Atomic DDL and backfill under concurrent writes
//
// CREATE INDEX for a relationship index uses the catch-up build protocol; see
// [Engine.runCreateRelIndex]. Writers are not held during the O(E) backfill
// (audit F5 of rmp #2166).

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/index/relprop"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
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

// txnRelKind maps a relationship index flavour to its durable wire kind.
func txnRelKind(k relprop.Kind) txn.IndexKind {
	switch k {
	case relprop.KindBTree:
		return txn.IndexKindRelBTree
	case relprop.KindLookup:
		return txn.IndexKindRelLookup
	default:
		return txn.IndexKindRelHash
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

// recordRelIndexDef records a relationship index definition; see
// [Engine.recordIndexDef].
func (e *Engine) recordRelIndexDef(name string, kind relprop.Kind, relType, prop string) {
	e.indexDefReg.record(name, indexDefEntry{rel: kind, label: relType, property: prop})
}
