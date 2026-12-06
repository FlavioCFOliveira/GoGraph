package adjlist

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
)

// TestAdjList_SetEdgeLabelSlotsIfFree_Outcomes pins the per-write rule of the
// bulk restore write (rmp #3133): each write is judged against the column as the
// earlier writes of the same call left it, a stale or out-of-range index is
// skipped, the column is published once, and the column a reader loaded before
// the call is never mutated.
func TestAdjList_SetEdgeLabelSlotsIfFree_Outcomes(t *testing.T) {
	t.Parallel()
	a, srcID, bID, cID := threeParallel(t) // slots 0..2: a→b, slot 3: a→c
	if got := must(t).N(a.SetEdgeLabelSlotsAt(srcID, bID, []int{1}, 9)); got != 1 {
		t.Fatalf("setup wrote %d slots", got)
	}
	before := labelsOf(t, a, "a")
	prior := slices.Clone(before)

	writes := []lpgrestore.LabelSlot{
		{Dst: bID, Idx: 0, Value: 5},  // free → written
		{Dst: bID, Idx: 0, Value: 5},  // now holds 5 → held
		{Dst: bID, Idx: 0, Value: 6},  // now holds 5 → occupied
		{Dst: bID, Idx: 1, Value: 9},  // holds 9 before the call → held
		{Dst: bID, Idx: 1, Value: 7},  // holds 9 → occupied
		{Dst: bID, Idx: 3, Value: 5},  // slot 3 is a→c → skipped
		{Dst: cID, Idx: 3, Value: 8},  // free → written
		{Dst: bID, Idx: -1, Value: 5}, // out of range → skipped
		{Dst: bID, Idx: 99, Value: 5}, // out of range → skipped
	}
	want := []lpgrestore.LabelSlotOutcome{
		lpgrestore.LabelSlotWritten, lpgrestore.LabelSlotHeld, lpgrestore.LabelSlotOccupied,
		lpgrestore.LabelSlotHeld, lpgrestore.LabelSlotOccupied, lpgrestore.LabelSlotSkipped,
		lpgrestore.LabelSlotWritten, lpgrestore.LabelSlotSkipped, lpgrestore.LabelSlotSkipped,
	}
	n, err := lpgrestore.SetEdgeLabelSlotsIfFree(a, srcID, writes, mvcc.Tx{})
	if err != nil || n != 2 {
		t.Fatalf("wrote %d slots, err %v; want 2, nil", n, err)
	}
	for i := range writes {
		if writes[i].Outcome != want[i] {
			t.Fatalf("write %d outcome %d, want %d", i, writes[i].Outcome, want[i])
		}
	}
	if got := labelsOf(t, a, "a"); !slices.Equal(got, []uint32{5, 9, 0, 8}) {
		t.Fatalf("label column = %v, want [5 9 0 8]", got)
	}
	if !slices.Equal(before, prior) {
		t.Fatalf("prior column mutated in place: %v, was %v", before, prior)
	}
}

// TestAdjList_SetEdgeLabelSlotsIfFree_NoWriteNoPublish pins the lazy column: a
// call that writes no slot publishes nothing, so the entry's column is the very
// slice it was before.
func TestAdjList_SetEdgeLabelSlotsIfFree_NoWriteNoPublish(t *testing.T) {
	t.Parallel()
	a, srcID, bID, _ := threeParallel(t)
	if got := must(t).N(a.SetEdgeLabelSlotsAt(srcID, bID, []int{0}, 4)); got != 1 {
		t.Fatalf("setup wrote %d slots", got)
	}
	before := a.LoadEntryLabels(srcID)
	writes := []lpgrestore.LabelSlot{{Dst: bID, Idx: 0, Value: 4}, {Dst: bID, Idx: 0, Value: 3}}
	if n, err := lpgrestore.SetEdgeLabelSlotsIfFree(a, srcID, writes, mvcc.Tx{}); err != nil || n != 0 {
		t.Fatalf("wrote %d slots, err %v; want 0, nil", n, err)
	}
	if after := a.LoadEntryLabels(srcID); &after[0] != &before[0] {
		t.Fatal("a call that wrote nothing published a new column")
	}
}
