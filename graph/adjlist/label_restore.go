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
		switch {
		case cur == w.Value:
			w.Outcome = lpgrestore.LabelSlotHeld
		case cur != 0:
			w.Outcome = lpgrestore.LabelSlotOccupied
		default:
			if newL == nil {
				newL = make([]uint32, len(current.neighbours))
				copy(newL, current.labels) // no-op when current.labels is nil
				col = newL
			}
			newL[w.Idx] = w.Value
			w.Outcome = lpgrestore.LabelSlotWritten
			written++
		}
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
