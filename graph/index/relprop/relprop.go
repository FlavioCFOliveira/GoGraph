// Package relprop describes the relationship indexes of a graph in the catalogue of an
// [index.Manager] (rmp #2166): a relationship-property index over one (relationship type, property)
// pair, and the relationship-type (LOOKUP) index over every relationship type.
//
// # Responsibility
//
// An [Index] says that an index exists, of which kind, and on what; the planner reads that. It holds
// no entry. The store builds the index, keeps it with every write and answers every seek
// (store/index, exec.PagedRelIndex), so nothing here is maintained from changes (rmp #3616).
//
// # Concurrency
//
// An Index is immutable and safe for concurrent use.
package relprop

import "github.com/FlavioCFOliveira/GoGraph/graph/index"

// Kind is the flavour of a relationship index.
type Kind uint8

const (
	// KindHash is a property index served by equality seeks only.
	KindHash Kind = iota + 1
	// KindBTree is a property index served by equality and range seeks.
	KindBTree
	// KindLookup is the relationship-type index over every type.
	KindLookup
)

// Index describes one relationship index. See the package documentation.
type Index struct {
	relType, property string
	kind              Kind
}

var (
	_ index.Subscriber   = (*Index)(nil)
	_ index.ChangeFilter = (*Index)(nil)
)

// New returns the description of an index of kind on property of the relationships of type
// relType, both "" for [KindLookup].
func New(kind Kind, relType, property string) *Index {
	return &Index{kind: kind, relType: relType, property: property}
}

// Kind implements index.Subscriber: "hash", "btree" or "lookup", the type
// SHOW INDEXES reports.
func (x *Index) Kind() string {
	switch x.kind {
	case KindHash:
		return "hash"
	case KindBTree:
		return "btree"
	default:
		return "lookup"
	}
}

// IndexKind returns the flavour of x.
func (x *Index) IndexKind() Kind { return x.kind }

// BoundRelationship returns the bound relationship type and property ("" for
// a lookup index).
func (x *Index) BoundRelationship() (relType, property string) { return x.relType, x.property }

// Apply implements index.Subscriber. It does nothing: the store keeps the index.
func (x *Index) Apply(index.Change) {}

// Concerns implements index.ChangeFilter: no change does.
func (x *Index) Concerns(index.Change) bool { return false }
