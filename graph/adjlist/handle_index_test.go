package adjlist

import (
	"fmt"
	"testing"
)

// TestSlotOfHandle_IndexAndScan: the by-handle lookups answer the same through
// the scan (small entry) and the cached index (large entry), after a removal
// compacted the entry, for absent handles and for another destination
// (rmp #3305).
func TestSlotOfHandle_IndexAndScan(t *testing.T) {
	t.Parallel()
	for _, deg := range []int{3, handleIndexMinDegree + 5} {
		a := New[string, float64](Config{})
		for i := range deg {
			// Descending handles: an entry need not be in handle order.
			if err := a.AddEdgeH("s", fmt.Sprintf("d%d", i), 1, uint64(1000-i)); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := a.RemoveEdgeByHandle("s", "d1", 999); err != nil {
			t.Fatal(err)
		}
		src, _ := a.Mapper().Lookup("s")
		// Give every slot a label naming its index, so the label read back
		// identifies the slot the lookup found.
		v := a.LoadEntryView(src)
		for i := range v.Neighbours {
			if _, err := a.SetEdgeLabelSlotsAt(src, v.Neighbours[i], []int{i}, uint32(i+1)); err != nil {
				t.Fatal(err)
			}
		}
		v = a.LoadEntryView(src)
		for i, h := range v.Handles {
			if got := v.SlotOfHandle(h); got != i {
				t.Fatalf("deg %d: SlotOfHandle(%d) = %d, want %d", deg, h, got, i)
			}
			for range 2 { // the second lookup reads the cached index
				if lbl, ok := a.SlotLabelOfHandle(src, v.Neighbours[i], h); !ok || lbl != uint32(i+1) {
					t.Fatalf("deg %d: SlotLabelOfHandle(%d) = %d, %v, want %d", deg, h, lbl, ok, i+1)
				}
			}
		}
		for _, h := range []uint64{0, 999, 5000} {
			if got := v.SlotOfHandle(h); got != -1 {
				t.Fatalf("deg %d: SlotOfHandle(%d) = %d, want -1", deg, h, got)
			}
			if _, ok := a.SlotLabelOfHandle(src, v.Neighbours[0], h); ok {
				t.Fatalf("deg %d: SlotLabelOfHandle(%d) found a slot", deg, h)
			}
		}
		if _, ok := a.SlotLabelOfHandle(src, v.Neighbours[1], v.Handles[0]); ok {
			t.Fatalf("deg %d: SlotLabelOfHandle matched a slot of another destination", deg)
		}
	}
}

// TestClearEdgeLabelSlotsValue_KeepsInstance: clearing a column label leaves
// the slot's instance type (rmp #3305).
func TestClearEdgeLabelSlotsValue_KeepsInstance(t *testing.T) {
	t.Parallel()
	a := New[string, float64](Config{})
	const T = uint32(3)
	if err := a.AddEdgeLabeledH("s", "d", 1, 1, T|LabelInstanceBit|LabelColumnBit); err != nil {
		t.Fatal(err)
	}
	if err := a.AddEdgeLabeledH("s", "d", 1, 2, T|LabelInstanceBit); err != nil {
		t.Fatal(err)
	}
	if err := a.AddEdgeLabeledH("s", "d", 1, 3, T); err != nil {
		t.Fatal(err)
	}
	src, _ := a.Mapper().Lookup("s")
	dst, _ := a.Mapper().Lookup("d")
	n, err := a.ClearEdgeLabelSlotsValue(src, dst, T)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("cleared %d slots, want 2", n)
	}
	want := []uint32{T | LabelInstanceBit, T | LabelInstanceBit, 0}
	got := a.LoadEntryView(src).Labels
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("labels %#x, want %#x", got, want)
		}
	}
}
