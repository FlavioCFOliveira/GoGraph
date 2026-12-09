package adjlist

// label_restore.go — the bulk label-slot write the snapshot load uses to restore
// a node's per-slot relationship types in one copy-on-write publication
// (rmp #3133). It is reached from graph/lpg through internal/lpgrestore and is
// not part of this package's public API.

import (
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
)

// labelSlotsWriter is satisfied by every instantiation of *AdjList and by
// nothing outside this package, because its method is unexported.
type labelSlotsWriter interface {
	setEdgeLabelSlotsIfFreeTx(src graph.NodeID, writes []lpgrestore.LabelSlot, tx mvcc.Tx) (int, error)
}

// init registers the bulk label-slot write with internal/lpgrestore, the
// module-private route by which graph/lpg reaches
// [AdjList.setEdgeLabelSlotsIfFreeTx] (rmp #3133).
func init() { lpgrestore.RegisterLabelSlots(setEdgeLabelSlotsIfFreeAny) }

// setEdgeLabelSlotsIfFreeAny is the registered form of
// [AdjList.setEdgeLabelSlotsIfFreeTx]. adj must be an *AdjList of any
// instantiation; anything else is a programming error and panics.
func setEdgeLabelSlotsIfFreeAny(adj any, src graph.NodeID, writes []lpgrestore.LabelSlot, tx mvcc.Tx) (int, error) {
	w, ok := adj.(labelSlotsWriter)
	if !ok {
		panic(fmt.Sprintf("adjlist: setEdgeLabelSlotsIfFree on %T, want *adjlist.AdjList", adj))
	}
	return w.setEdgeLabelSlotsIfFreeTx(src, writes, tx)
}

// setEdgeLabelSlotsIfFreeTx applies writes, in order, to src's label column in
// ONE copy-on-write publication, inside transaction tx, and returns the number
// of slots written. Each write targets slot Idx provided its neighbour is
// (still) Dst — the same re-check, for the same reason, as
// [AdjList.SetEdgeLabelSlotsAt] — and is evaluated against the column as the
// earlier writes of this call left it:
//
//   - the slot carries Value: nothing changes, Outcome is LabelSlotHeld;
//   - the slot carries no label (0): it takes Value, Outcome is LabelSlotWritten;
//   - the slot carries another label: it keeps it, Outcome is LabelSlotOccupied.
//
// A write whose slot does not resolve has Outcome LabelSlotSkipped. On an
// error nothing is published and the outcomes are meaningless.
//
// It is the bulk form of the free-slot rule lpg's per-slot relationship type
// write applies one call at a time; replaying a node of degree d one call per
// slot copies the column once per slot, O(d²) bytes, and this call copies it
// once, O(d) (rmp #3133). The column is allocated lazily, so a call that writes
// no slot neither allocates nor publishes.
//
// Concurrency: copy-on-write, identical to [AdjList.SetEdgeLabelSlotsAt]; safe
// for concurrent use.
func (a *AdjList[N, W]) setEdgeLabelSlotsIfFreeTx(src graph.NodeID, writes []lpgrestore.LabelSlot, tx mvcc.Tx) (int, error) {
	if len(writes) == 0 {
		return 0, nil
	}
	s := &a.shards[src&shardMask]
	intraIdx := uint64(src) >> shardBits

	s.mu.Lock()
	defer s.mu.Unlock()
	// FIRST, before any no-op early return (rmp #2947); see
	// [AdjList.setEdgeLabelSlotsAtTx].
	if err := a.directConflictLocked(tx, s, intraIdx); err != nil {
		return 0, err
	}

	current := loadEntry[W](s, intraIdx)
	col := []uint32(nil)
	var newL []uint32 // the private copy, allocated on the first write
	if current != nil {
		col = current.labels
	}
	written := 0
	for i := range writes {
		w := &writes[i]
		w.Outcome = lpgrestore.LabelSlotSkipped
		if current == nil || w.Idx < 0 || w.Idx >= len(current.neighbours) || current.neighbours[w.Idx] != w.Dst {
			continue
		}
		var cur uint32
		if w.Idx < len(col) {
			cur = col[w.Idx]
		}
		next, outcome := mergeSlotLabel(cur, w.Value)
		w.Outcome, w.Prev = outcome, 0
		if outcome != lpgrestore.LabelSlotWritten && outcome != lpgrestore.LabelSlotDemoted {
			continue
		}
		if outcome == lpgrestore.LabelSlotDemoted {
			w.Prev = cur
		}
		if newL == nil {
			newL = make([]uint32, len(current.neighbours))
			copy(newL, current.labels) // no-op when current.labels is nil
			col = newL
		}
		newL[w.Idx] = next
		written++
	}
	if newL == nil {
		return 0, nil
	}
	entry := &adjEntry[W]{
		neighbours: current.neighbours,
		weights:    current.weights,
		handles:    current.handles,
		labels:     newL,
		// The label-COW shares the immutable aux header unchanged: only the
		// label column is replaced here.
		aux: current.aux,
	}
	if err := a.storeEntry(s, intraIdx, entry, tx); err != nil {
		return 0, err
	}
	return written, nil
}

// mergeSlotLabel decides the free-slot write of v onto a slot whose cell is cur
// and returns the new cell and the outcome (rmp #3305). The rule is the one the
// restore always applied — a free slot takes the label, a slot holding it keeps
// it, a slot holding another keeps that — applied to each half of the cell:
//
//   - v an INSTANCE value ([LabelInstanceBit]): a cell with no instance type
//     takes it when its column is empty or carries the same label (the column
//     half is then kept, [LabelColumnBit]); a cell with the same instance type
//     holds it; anything else is occupied.
//   - v a COLUMN value: a cell whose column half is v holds it; an empty cell
//     takes it; a cell carrying only an instance type takes it as its column
//     half when the labels agree, and otherwise cannot hold both, so the column
//     label replaces it and the outcome is LabelSlotDemoted.
func mergeSlotLabel(cur, v uint32) (uint32, lpgrestore.LabelSlotOutcome) {
	if v&LabelInstanceBit != 0 {
		label := v & LabelValueMask
		switch {
		case cur&LabelInstanceBit != 0:
			if cur&LabelValueMask == label {
				return cur, lpgrestore.LabelSlotHeld
			}
			return cur, lpgrestore.LabelSlotOccupied
		case cur == 0:
			return LabelInstanceBit | label, lpgrestore.LabelSlotWritten
		case cur == label:
			return LabelInstanceBit | LabelColumnBit | label, lpgrestore.LabelSlotWritten
		default:
			return cur, lpgrestore.LabelSlotOccupied
		}
	}
	switch col := LabelColumnValue(cur); {
	case col == v:
		return cur, lpgrestore.LabelSlotHeld
	case cur == 0:
		return v, lpgrestore.LabelSlotWritten
	case col != 0:
		return cur, lpgrestore.LabelSlotOccupied
	case cur&LabelValueMask == v:
		return cur | LabelColumnBit, lpgrestore.LabelSlotWritten
	default:
		return v, lpgrestore.LabelSlotDemoted
	}
}
