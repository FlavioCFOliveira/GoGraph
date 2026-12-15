package cypher

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// reltype_instance.go — the type of ONE relationship instance (rmp #3356).
//
// A relationship's type is resolved per slot, by the rule MATCH applies
// ([lpg.Graph.slotCarriesTypeAsOf]): the by-handle type record is authoritative
// for its slot, else the slot's own label-column type, else the pair's
// overflow list. A relationship created through the Go API
// ([lpg.Graph.AddEdgeLabeled] and its relatives) has no record: its type lives
// in its slot's column. The readers below used to answer such a relationship
// from the pair's UNION over every parallel slot, so two parallel
// relationships of different types reported the same type, and a sibling added
// later changed the type an existing relationship reported. The union is now
// read only when no slot of the pair carries the handle: handle 0 (pre-handle
// storage) or an entry without a label column, where the union equals the
// slot's own answer.
//
// On the paged engine (task 3456) the handle is the relationship-record id and
// the type is the one the record holds (D6b): one relationship, one type, no
// slot or pair to recover.

// pagedRecordType returns the type name of relationship relID at ps's
// snapshot; ok is false when the record does not exist there or a read fails
// (recorded on the view, which fails the statement).
func pagedRecordType(ps exec.PagedSource, relID uint64) (string, bool) {
	r := pagedReader(ps)
	rv, ok, err := r.rel(relID, propsNone, nil)
	if err != nil {
		_ = r.fail(err) // recorded on the view, which fails the statement
		return "", false
	}
	if !ok || rv.Type == "" {
		return "", false
	}
	return rv.Type, true
}

// edgeSlotTypesByHandle is the write-path mutators' form of the per-handle
// read: the types the slot of (src, dst) carrying handle holds through its
// label column and the pair's overflow, and whether such a slot exists. It
// reads g at the view's instant, or the stored state when view is nil.
func edgeSlotTypesByHandle(g *lpg.Graph[string, float64], view *lpg.ReadView[string, float64], src, dst string, handle uint64) ([]string, bool) {
	ps := pagedOf(view)
	// The handle is the record id (D6b; 0 is a valid id): its record holds
	// its one type.
	typ, ok := pagedRecordType(ps, handle)
	if !ok {
		return nil, false
	}
	return []string{typ}, true
}
