package cypher

// rel_index.go — relationship-property and relationship-type (LOOKUP) indexes
// (rmp #2166, docs/design-schema-indexes-376.md §6).
//
// The store builds and keeps the index; graph/index/relprop describes it to the
// planner. This file maps a parsed CREATE INDEX to an index kind; the statement
// itself is in paged_ddl.go.

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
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
