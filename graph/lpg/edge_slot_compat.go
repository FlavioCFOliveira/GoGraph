package lpg

// edge_slot_compat.go — the load-path primitives of the version-6 snapshot and
// of the migration of a store written before rmp #3138 (rmp #3138, option A of
// docs/design-edge-property-dedup-2026-11.md, storage section).
//
// None of these is public API. store/snapshot reaches the handle-less read
// through internal/edgepropseam, and store/recovery reaches the compatibility
// writes through internal/lpgrestore, as the restore entry points of
// edge_property.go and edge_handle_slot.go are reached.
//
//   - [Graph.forEachHandlelessEdgePropertyByIDAsOf]: the properties of the slots
//     of a pair that carry no stable handle, coalesced per key. A version-6
//     properties.bin holds edge records for those slots only, because every
//     handled slot's properties are stored once, in edgehandles.bin.
//   - [Graph.writeEdgePropertyCompat]: a per-pair property write or removal that
//     skips the slots whose relationship had a by-handle record when the legacy
//     history was written (the record bit of condition C1). On the build that
//     wrote that history, Cypher read such a relationship from its by-handle
//     bag, never from the per-pair store a per-pair frame wrote.
//   - [Graph.clearEdgeSlotProperties]: the clear of one relationship's cells when
//     its record bit is first set during that replay, because Cypher then
//     switched the relationship from the per-pair view to its (empty) bag.
//   - [Graph.replayEdgeLabelByHandle] and [Graph.replayRemoveEdgeInstanceByHandle]:
//     the WAL replay of a by-handle type write and instance removal, which do
//     not refuse a handle no slot carries (rmp #3137).

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/edgepropseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
)

// handlelessEdgePropReader is satisfied by every instantiation of *Graph and by
// nothing outside this package, because its method is unexported.
type handlelessEdgePropReader interface {
	forEachHandlelessEdgePropertyByIDAsOf(srcID, dstID graph.NodeID, snap *Snapshot, visit func(name string, v PropertyValue))
}

// edgeCompatWriter is satisfied by every instantiation of *Graph and by nothing
// outside this package, because its methods are unexported.
type edgeCompatWriter interface {
	writeEdgePropertyCompat(srcID, dstID graph.NodeID, key string, value PropertyValue, del bool, recorded func(handle uint64) bool) error
	clearEdgeSlotProperties(srcID, dstID graph.NodeID, handle uint64) (bool, error)
}

// init registers the handle-less read with internal/edgepropseam and the
// compatibility writes with internal/lpgrestore.
func init() {
	edgepropseam.RegisterHandleless(forEachHandlelessEdgePropertyAny)
	lpgrestore.RegisterCompat(writeEdgePropertyCompatAny, clearEdgeSlotPropertiesAny)
	lpgrestore.RegisterReplay(replayEdgeLabelByHandleAny, replayRemoveEdgeInstanceByHandleAny)
}

// edgeReplayWriter is satisfied by every instantiation of *Graph and by nothing
// outside this package, because its methods are unexported.
type edgeReplayWriter interface {
	replayEdgeLabelByHandle(srcID, dstID graph.NodeID, handle uint64, name string) error
	replayRemoveEdgeInstanceByHandle(srcID, dstID graph.NodeID, handle uint64) error
}

// replayEdgeLabelByHandleAny is the registered form of
// [Graph.replayEdgeLabelByHandle]. g must be a *Graph of any instantiation;
// anything else is a programming error and panics.
func replayEdgeLabelByHandleAny(g any, srcID, dstID graph.NodeID, handle uint64, name string) error {
	w, ok := g.(edgeReplayWriter)
	if !ok {
		panic(fmt.Sprintf("lpg: replayEdgeLabelByHandle on %T, want *lpg.Graph", g))
	}
	return w.replayEdgeLabelByHandle(srcID, dstID, handle, name)
}

// replayRemoveEdgeInstanceByHandleAny is the registered form of
// [Graph.replayRemoveEdgeInstanceByHandle]; name is unused. g must be a *Graph
// of any instantiation; anything else is a programming error and panics.
func replayRemoveEdgeInstanceByHandleAny(g any, srcID, dstID graph.NodeID, handle uint64, _ string) error {
	w, ok := g.(edgeReplayWriter)
	if !ok {
		panic(fmt.Sprintf("lpg: replayRemoveEdgeInstanceByHandle on %T, want *lpg.Graph", g))
	}
	return w.replayRemoveEdgeInstanceByHandle(srcID, dstID, handle)
}

// replayEdgeLabelByHandle is the WAL replay of an OpSetEdgeLabelByHandle frame:
// [Graph.SetEdgeLabelByHandleID] without the [ErrEdgeHandleNotFound] refusal. A
// build that predates that refusal recorded a type for a handle no slot
// carried, so its log may hold such a frame; the replay records it as that
// build did (rmp #3137).
//
// Safe for concurrent use.
func (g *Graph[N, W]) replayEdgeLabelByHandle(srcID, dstID graph.NodeID, handle uint64, name string) error {
	if err := CheckToken("relationship type", name); err != nil {
		return err
	}
	return g.direct(func(tx *writeCtx) error {
		return g.setEdgeLabelByHandleMode(srcID, dstID, handle, name, true, tx)
	})
}

// replayRemoveEdgeInstanceByHandle is the WAL replay of an
// OpRemoveEdgeInstanceByHandle frame: [Graph.RemoveEdgeInstanceByHandle]
// without the [ErrEdgeHandleNotFound] refusal, for the reason given on
// [Graph.replayEdgeLabelByHandle].
//
// Safe for concurrent use.
func (g *Graph[N, W]) replayRemoveEdgeInstanceByHandle(srcID, dstID graph.NodeID, handle uint64) error {
	return g.direct(func(tx *writeCtx) error {
		g.removeEdgeInstanceByHandleRaw(srcID, dstID, handle, false, tx)
		return nil
	})
}

// forEachHandlelessEdgePropertyAny is the registered form of
// [Graph.forEachHandlelessEdgePropertyByIDAsOf]. g must be a *Graph of any
// instantiation and snap a *Snapshot or nil; anything else is a programming
// error and panics.
func forEachHandlelessEdgePropertyAny(g any, srcID, dstID graph.NodeID, snap any, visit func(string, PropertyValue)) {
	r, ok := g.(handlelessEdgePropReader)
	if !ok {
		panic(fmt.Sprintf("lpg: forEachHandlelessEdgeProperty on %T, want *lpg.Graph", g))
	}
	var s *Snapshot
	if snap != nil {
		if s, ok = snap.(*Snapshot); !ok {
			panic(fmt.Sprintf("lpg: forEachHandlelessEdgeProperty snapshot %T, want *lpg.Snapshot", snap))
		}
	}
	r.forEachHandlelessEdgePropertyByIDAsOf(srcID, dstID, s, visit)
}

// forEachHandlelessEdgePropertyByIDAsOf visits the properties of the slots of
// srcID towards dstID that carry no stable handle, as the entry stood at snap (a
// nil snap reads the stored entry), in slot order: a caller that keeps the last
// value per key gets the per-pair coalesce over those slots, the rule
// [Graph.ForEachEdgePropertyByIDAsOf] applies over every slot. A source whose
// entry has no handle column has no handled slot.
//
// Safe for concurrent use.
func (g *Graph[N, W]) forEachHandlelessEdgePropertyByIDAsOf(srcID, dstID graph.NodeID, snap *Snapshot, visit func(name string, v PropertyValue)) {
	v := g.EntryViewAsOf(srcID, snap)
	block := asEdgePropCols(v.Aux)
	if block == nil {
		return
	}
	nbs, hs := v.Neighbours, v.Handles
	n := minInt(len(nbs), block.lenOrZero())
	for i := 0; i < n; i++ {
		if nbs[i] != dstID || (i < len(hs) && hs[i] != 0) {
			continue
		}
		block.forEachAt(i, func(kk PropertyKeyID, pv PropertyValue) {
			if name, ok := g.pkeys.Resolve(kk); ok {
				visit(name, pv)
			}
		})
	}
}

// writeEdgePropertyCompatAny is the registered form of
// [Graph.writeEdgePropertyCompat]. g must be a *Graph of any instantiation;
// anything else is a programming error and panics.
func writeEdgePropertyCompatAny(g any, srcID, dstID graph.NodeID, key string, value PropertyValue, del bool, recorded func(uint64) bool) error {
	w, ok := g.(edgeCompatWriter)
	if !ok {
		panic(fmt.Sprintf("lpg: writeEdgePropertyCompat on %T, want *lpg.Graph", g))
	}
	return w.writeEdgePropertyCompat(srcID, dstID, key, value, del, recorded)
}

// clearEdgeSlotPropertiesAny is the registered form of
// [Graph.clearEdgeSlotProperties]. g must be a *Graph of any instantiation;
// anything else is a programming error and panics.
func clearEdgeSlotPropertiesAny(g any, srcID, dstID graph.NodeID, handle uint64) (bool, error) {
	w, ok := g.(edgeCompatWriter)
	if !ok {
		panic(fmt.Sprintf("lpg: clearEdgeSlotProperties on %T, want *lpg.Graph", g))
	}
	return w.clearEdgeSlotProperties(srcID, dstID, handle)
}

// writeEdgePropertyCompat is the per-pair [Graph.SetEdgeProperty] (del false)
// or [Graph.DelEdgeProperty] (del true) of srcID towards dstID restricted to the
// slots whose handle recorded reports false: a slot with handle 0 is always
// written, and recorded is never called for it. It is a direct single-operation
// write, published once. A key [CheckToken] refuses is refused before any state
// changes; a removal of a key never interned, or of a source with no slot
// towards dstID, changes nothing.
//
// It exists for the replay of a history written before rmp #3138 (condition C1
// of the design) and is not safe for use outside a single-threaded recovery:
// it takes the source claim as every entry rebuild does, so a concurrent writer
// of srcID is refused, but it assumes nothing else is pending on the graph.
func (g *Graph[N, W]) writeEdgePropertyCompat(srcID, dstID graph.NodeID, key string, value PropertyValue, del bool, recorded func(handle uint64) bool) error {
	if err := CheckToken("property key", key); err != nil {
		return err
	}
	var keyID PropertyKeyID
	if del {
		id, ok := g.pkeys.Lookup(key)
		if !ok {
			return nil
		}
		keyID = id
	}
	return g.direct(func(tx *writeCtx) error {
		if err := g.adjVer.noteExclusive(srcID, tx); err != nil {
			return err
		}
		if !del {
			g.anyHandleProp.Store(true) // before the write is visible; see [Graph.anyHandleProp]
		}
		_, err := g.adj.Writer(tx.adjTx()).UpdateEntryAux(srcID, func(cur adjlist.AuxColumn, neighbours []graph.NodeID) (adjlist.AuxColumn, bool) {
			hs := g.adj.LoadEntryView(srcID).Handles
			block := asEdgePropCols(cur)
			changed, interned := false, del
			for i, nb := range neighbours {
				if nb != dstID {
					continue
				}
				if len(hs) == len(neighbours) && hs[i] != 0 && recorded(hs[i]) {
					continue
				}
				if del {
					if block == nil {
						continue
					}
					next, did := block.del(keyID, i)
					if did {
						block, changed = next, true
					}
					continue
				}
				if !interned {
					keyID, interned = g.pkeys.intern(key), true
				}
				block = block.set(keyID, i, len(neighbours), value)
				changed = true
			}
			if !changed {
				return cur, false
			}
			return block, true
		})
		return adjErr(tx, err)
	})
}

// clearEdgeSlotProperties removes every property of the relationship handle on
// (srcID, dstID), leaving its slot and every sibling slot unchanged, and reports
// whether a slot of srcID towards dstID carries handle. It is a direct
// single-operation write; see [Graph.writeEdgePropertyCompat] for its scope.
func (g *Graph[N, W]) clearEdgeSlotProperties(srcID, dstID graph.NodeID, handle uint64) (bool, error) {
	if handle == 0 {
		return false, nil
	}
	found := false
	err := g.direct(func(tx *writeCtx) error {
		if err := g.adjVer.noteExclusive(srcID, tx); err != nil {
			return err
		}
		_, err := g.adj.Writer(tx.adjTx()).UpdateEntryAux(srcID, func(cur adjlist.AuxColumn, neighbours []graph.NodeID) (adjlist.AuxColumn, bool) {
			block := asEdgePropCols(cur)
			slot := g.edgeSlotEntry(srcID, dstID, handle, block, neighbours)
			found = slot >= 0
			if slot < 0 || block == nil {
				return cur, false
			}
			b := newEdgePropColsBuilder(block, len(neighbours))
			b.clearSlot(slot)
			if !b.changed() {
				return cur, false
			}
			return b.block(), true
		})
		return adjErr(tx, err)
	})
	return found, err
}
