package lpg

// edge_slot_reltype_restore.go — the bulk form of [Graph.SetEdgeRelTypeAtSlotByID]
// the snapshot load uses (rmp #3133). It is reached from store/snapshot through
// internal/lpgrestore and is not part of this package's public API.

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
)

// edgeSlotRelTypeRestore is one per-slot relationship type assignment applied
// by [Graph.restoreEdgeRelTypeSlots]. It is the internal/lpgrestore record, so
// store/snapshot can build it without the type being exported from lpg.
type edgeSlotRelTypeRestore = lpgrestore.EdgeSlotRelType

// relTypeSlotsRestorer is satisfied by every instantiation of *Graph and by
// nothing outside this package, because its method is unexported.
type relTypeSlotsRestorer interface {
	restoreEdgeRelTypeSlots(src graph.NodeID, recs []edgeSlotRelTypeRestore) (int, error)
}

// init registers the bulk restore with internal/lpgrestore, the module-private
// route by which store/snapshot reaches [Graph.restoreEdgeRelTypeSlots]
// (rmp #3133).
func init() { lpgrestore.RegisterRelTypeSlots(restoreEdgeRelTypeSlotsAny) }

// restoreEdgeRelTypeSlotsAny is the registered form of
// [Graph.restoreEdgeRelTypeSlots]. g must be a *Graph of any instantiation;
// anything else is a programming error and panics.
func restoreEdgeRelTypeSlotsAny(g any, src graph.NodeID, recs []edgeSlotRelTypeRestore) (int, error) {
	r, ok := g.(relTypeSlotsRestorer)
	if !ok {
		panic(fmt.Sprintf("lpg: restoreEdgeRelTypeSlots on %T, want *lpg.Graph", g))
	}
	return r.restoreEdgeRelTypeSlots(src, recs)
}

// restoreEdgeRelTypeSlots applies recs, in order, to the slots of the edges out
// of the node src, with the result of calling [Graph.SetEdgeRelTypeAtSlotByID]
// once per element in the same order: each name goes into the label column of
// the slot at its canonical ordinal when that column entry is free, is a no-op
// when the entry already holds it, and spills to the pair's overflow list when
// the entry holds another type. It returns the number of elements whose ordinal
// named no slot — the elements the per-call form reports false for.
//
// It is the bulk form the snapshot load uses (store/snapshot
// ApplyLabelsToGraph, through internal/lpgrestore; it is not public API), and it
// differs from the per-call form in cost, in granularity, and in one effect
// on the type registry. The graph content is the same. It copies
// src's label column ONCE for the whole of recs; replaying a source of degree d
// one call per slot copies the column once per slot, O(d²) bytes (rmp #3133).
//
// The whole of recs is one write: one transaction on src's adjacency entry and
// on the touched pairs' overflow lists, so a concurrent reader observes either
// none of recs or all of it. It refuses with an error wrapping
// [ErrDirectWriteConflict], and changes nothing, while another transaction
// holds an uncommitted write on src's adjacency or on a touched pair's overflow.
// A name longer than [MaxTokenLen] refuses the whole of recs, before any state
// changes, with an error wrapping [ErrTokenTooLong].
//
// Unlike the per-call form, it registers a relationship-type name only for a
// record whose ordinal resolves to a slot. The per-call form interns the name
// before resolving the ordinal (edge_slot_reltype.go), so a record that names
// no slot still adds its name to the registry there; here it does not. No slot,
// overflow entry or edge index entry differs (rmp #3143 F6).
//
// Safe for concurrent use.
func (g *Graph[N, W]) restoreEdgeRelTypeSlots(src graph.NodeID, recs []edgeSlotRelTypeRestore) (int, error) {
	if len(recs) == 0 {
		return 0, nil
	}
	for i := range recs {
		if err := CheckToken("relationship type", recs[i].Name); err != nil {
			return 0, err
		}
	}
	var missing int
	err := g.direct(func(tx *writeCtx) error {
		var err error
		missing, err = g.restoreEdgeRelTypeSlotsInfo(src, recs, tx)
		return err
	})
	if err != nil {
		return 0, err
	}
	return missing, nil
}

// restoreEdgeRelTypeSlotsInfo is [Graph.restoreEdgeRelTypeSlots] inside write
// transaction tx; tx is nil only on a graph whose versioning substrate is
// disarmed. See [writeCtx]. It must be re-runnable, as [Graph.direct] requires:
// it derives everything from the entry it loads.
func (g *Graph[N, W]) restoreEdgeRelTypeSlotsInfo(src graph.NodeID, recs []edgeSlotRelTypeRestore, tx *writeCtx) (int, error) {
	// Claim src's adjacency before resolving any ordinal from the present
	// entry, exactly as [Graph.setEdgeRelTypeAtSlotByIDInfo] does.
	if err := g.adjVer.noteExclusive(src, tx); err != nil {
		return 0, err
	}
	neighbours, _, handles := g.adj.LoadEntryH(src)
	writes := make([]lpgrestore.LabelSlot, 0, len(recs))
	lids := make([]LabelID, 0, len(recs))
	var scratch [8]int
	missing := 0
	for i := range recs {
		r := &recs[i]
		slots := canonicalPairSlots(neighbours, handles, r.Dst, scratch[:0])
		if r.Ordinal < 0 || r.Ordinal >= len(slots) {
			missing++
			continue
		}
		lid := g.reg.intern(r.Name)
		writes = append(writes, lpgrestore.LabelSlot{Dst: r.Dst, Idx: slots[r.Ordinal], Value: encodeSlotLabel(lid)})
		lids = append(lids, lid)
	}
	if len(writes) == 0 {
		return missing, nil
	}
	n, err := lpgrestore.SetEdgeLabelSlotsIfFree(g.adj, src, writes, tx.adjTx())
	if err := adjErr(tx, err); err != nil {
		return 0, err
	}
	changed := n > 0
	for j := range writes {
		if writes[j].Outcome == lpgrestore.LabelSlotDemoted {
			// The cell held another instance type (rmp #3305), which moves to
			// the per-handle map beside the column label that replaced it.
			il, _ := slotInstance(writes[j].Prev)
			k := edgeKey{src: src, dst: writes[j].Dst}
			g.addHandleTypeToMap(k, slotHandleAt(handles, writes[j].Idx), il, tx)
			continue
		}
		if writes[j].Outcome != lpgrestore.LabelSlotOccupied {
			continue
		}
		k := edgeKey{src: src, dst: writes[j].Dst}
		sh := g.edgeLabelShardFor(k)
		sh.mu.Lock()
		if g.addPairOverflowLocked(k, lids[j], tx) {
			changed = true
		}
		sh.mu.Unlock()
	}
	if tx.doomed() {
		return 0, tx.err()
	}
	for _, lid := range lids {
		g.edgeIdx.Add(uint32(lid), src)
	}
	if changed {
		// Same ordering rule [Graph.setEdgeRelTypeAtSlotByIDInfo] follows: bump
		// the topology generation only after the index adds are done.
		g.topoGeneration.Add(1)
	}
	return missing, nil
}
