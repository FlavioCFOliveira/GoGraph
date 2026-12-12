package cypher

import (
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/reltypeseam"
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

// edgeTypePick applies the selection rule of [pickEdgeType] to a stream of type
// names: the first name accepted wins, else the smallest name.
//
// NOT safe for concurrent use.
type edgeTypePick struct {
	accepted     []string
	best, hit    string
	seen, hasHit bool
}

// visit offers one type name to the pick.
func (p *edgeTypePick) visit(name string) {
	if !p.seen || name < p.best {
		p.best = name
	}
	p.seen = true
	if p.hasHit {
		return
	}
	for _, a := range p.accepted {
		if name == a {
			p.hit, p.hasHit = name, true
			return
		}
	}
}

// result returns the picked name; ok is false when no name was offered.
func (p *edgeTypePick) result() (string, bool) {
	if p.hasHit {
		return p.hit, true
	}
	return p.best, p.seen
}

// pickSlotOrPairEdgeType picks the type to surface for the relationship handle
// stored as stID → enID when it has no by-handle type record: from its own
// slot's types when a slot of the pair carries handle, else from the pair's
// derived union. The selection is [pickEdgeType]'s: the first accepted name,
// else the smallest. ok is false when nothing carries a type, and the caller
// then keeps its declared type.
func pickSlotOrPairEdgeType(g *lpg.ReadView[string, float64], stID, enID graph.NodeID, handle uint64, accepted []string) (string, bool) {
	if ps := pagedOf(g); ps != nil {
		return pagedRecordType(ps, handle)
	}
	p := edgeTypePick{accepted: accepted}
	if cell, ok := reltypeseam.SlotCellOfHandle(g, stID, enID, handle); ok {
		// The slot's own column type plus the pair's overflow, the rule MATCH
		// applies to a slot without a by-handle record.
		g.ForEachSlotRelTypeByID(stID, enID, cell, p.visit)
	} else {
		g.ForEachEdgeLabelByID(stID, enID, p.visit)
	}
	return p.result()
}

// instanceEdgeType resolves the type to surface for the relationship handle
// stored as stID → enID: from its by-handle record when it has one (hasRecord),
// else as [pickSlotOrPairEdgeType] does. ok is false when nothing carries a
// type.
func instanceEdgeType(g *lpg.ReadView[string, float64], stID, enID graph.NodeID, handle uint64, accepted []string) (typ string, hasRecord, ok bool) {
	if ps := pagedOf(g); ps != nil {
		// Every paged relationship has its record.
		typ, ok = pagedRecordType(ps, handle)
		return typ, ok, ok
	}
	if handle != 0 {
		if rec := g.EdgeLabelsByHandleID(stID, enID, handle); len(rec) > 0 {
			return pickEdgeType(rec, accepted), true, true
		}
	}
	typ, ok = pickSlotOrPairEdgeType(g, stID, enID, handle, accepted)
	return typ, false, ok
}

// edgeSlotTypesByHandle is the write-path mutators' form of the per-handle
// read: the types the slot of (src, dst) carrying handle holds through its
// label column and the pair's overflow, and whether such a slot exists. It
// reads g at the view's instant, or the stored state when view is nil.
func edgeSlotTypesByHandle(g *lpg.Graph[string, float64], view *lpg.ReadView[string, float64], src, dst string, handle uint64) ([]string, bool) {
	if ps := pagedOf(view); ps != nil {
		// The handle is the record id (D6b; 0 is a valid id): its record holds
		// its one type.
		typ, ok := pagedRecordType(ps, handle)
		if !ok {
			return nil, false
		}
		return []string{typ}, true
	}
	if handle == 0 {
		return nil, false
	}
	mapper := g.AdjList().Mapper()
	srcID, ok := mapper.Lookup(src)
	if !ok {
		return nil, false
	}
	dstID, ok := mapper.Lookup(dst)
	if !ok {
		return nil, false
	}
	var out []string
	appendName := func(name string) { out = append(out, name) }
	if view != nil {
		cell, found := reltypeseam.SlotCellOfHandle(view, srcID, dstID, handle)
		if found {
			view.ForEachSlotRelTypeByID(srcID, dstID, cell, appendName)
		}
		return out, found
	}
	cell, found := reltypeseam.SlotCellOfHandle(g, srcID, dstID, handle)
	if found {
		g.ForEachSlotRelTypeByIDAsOf(srcID, dstID, cell, nil, appendName)
	}
	return out, found
}
