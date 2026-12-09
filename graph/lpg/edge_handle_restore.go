package lpg

// edge_handle_restore.go — the bulk form of [Graph.SetEdgeLabelByHandleID] and
// [Graph.SetEdgePropertyByHandleID] the snapshot load uses (rmp #3135). It is
// reached from store/snapshot through internal/lpgrestore and is not part of
// this package's public API.

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
)

// edgeHandlePropertyRestore is one per-handle property assignment applied by
// [Graph.restoreEdgeHandle]. It is the internal/lpgrestore record, so
// store/snapshot can build it without the type being exported from lpg.
type edgeHandlePropertyRestore = lpgrestore.EdgeHandleProperty[PropertyValue]

// edgeHandleRestorer is satisfied by every instantiation of *Graph and by
// nothing outside this package, because its method is unexported.
type edgeHandleRestorer interface {
	restoreEdgeHandle(srcID, dstID graph.NodeID, handle uint64, labels []string, props []edgeHandlePropertyRestore) error
}

// init registers the bulk restore with internal/lpgrestore, the module-private
// route by which store/snapshot reaches [Graph.restoreEdgeHandle] (rmp #3135).
func init() { lpgrestore.RegisterEdgeHandle(restoreEdgeHandleAny) }

// restoreEdgeHandleAny is the registered form of [Graph.restoreEdgeHandle]. g
// must be a *Graph of any instantiation; anything else is a programming error
// and panics.
func restoreEdgeHandleAny(g any, srcID, dstID graph.NodeID, handle uint64, labels []string, props []edgeHandlePropertyRestore) error {
	r, ok := g.(edgeHandleRestorer)
	if !ok {
		panic(fmt.Sprintf("lpg: restoreEdgeHandle on %T, want *lpg.Graph", g))
	}
	return r.restoreEdgeHandle(srcID, dstID, handle, labels, props)
}

// restoreEdgeHandle applies labels, in order, to the edge instance handle of
// the directed NodeID pair (srcID, dstID), with the result of calling
// [Graph.SetEdgeLabelByHandleID] once per label except that a handle no slot
// carries is not refused (the record loads, as before rmp #3137), and then
// REPLACES the property
// set of the instance's slot with props, as [Graph.restoreEdgeHandleSlots] does
// for a one-record run.
//
// It is the per-record form of the snapshot load's edge-handle restore (it is
// not public API). The load itself applies labels here and the property sets
// per source through [Graph.restoreEdgeHandleSlots], which rebuilds a source's
// columnar block once instead of once per record (rmp #3137). Here, as there,
// the property sets live in the slot columns: no per-handle bag exists.
//
// The labels are one write, versioned as online writes are, so a concurrent
// reader observes either none of them or all of them.
//
// It refuses with an error wrapping [ErrTokenTooLong], before any state
// changes, when a relationship type or property key is longer than
// [MaxTokenLen] bytes, and with an error wrapping [ErrDirectWriteConflict],
// changing nothing, while another transaction holds an uncommitted write on the
// instance's types or on srcID's adjacency. No-op when handle is 0.
//
// Safe for concurrent use.
func (g *Graph[N, W]) restoreEdgeHandle(srcID, dstID graph.NodeID, handle uint64, labels []string, props []edgeHandlePropertyRestore) error {
	for _, name := range labels {
		if err := CheckToken("relationship type", name); err != nil {
			return err
		}
	}
	for i := range props {
		if err := CheckToken("property key", props[i].Key); err != nil {
			return err
		}
	}
	if handle == 0 || (len(labels) == 0 && len(props) == 0) {
		return nil
	}
	if len(labels) > 0 {
		if err := g.direct(func(tx *writeCtx) error {
			for _, name := range labels {
				if err := g.setEdgeLabelByHandleMode(srcID, dstID, handle, name, true, tx); err != nil {
					return err
				}
			}
			return tx.err()
		}); err != nil {
			return err
		}
	}
	if len(props) == 0 {
		return nil
	}
	_, _, err := g.restoreEdgeHandleSlots(srcID, []edgeHandleSlotRestore{{Dst: dstID, Handle: handle, Props: props}}, false)
	return err
}
