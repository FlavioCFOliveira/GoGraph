package record

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestRelCoalesceRefusesNewChain: without a weight, the reference of a chained
// property block fits the slot. The version must still not be changed in place:
// rollback would free the chain while the version names it (rmp #3972).
func TestRelCoalesceRefusesNewChain(t *testing.T) {
	cur := &RelRecord{Slot: RelSlot{Header: Header{Flags: FlagInUse, CID: 1, UndoPtr: undo.MakePtr(5, 64)}}}
	first, ok := MakePagePtr(9, 0)
	if !ok {
		t.Fatal("page pointer")
	}
	for _, tc := range []struct {
		name  string
		chain ChainRef
		want  bool
	}{
		{"no chain", ChainRef{}, true},
		{"new chain", ChainRef{Ptr: first, Total: PropBlockMaxBytes + 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &RelWrite{Tx: &undo.Tx{}, CID: 1, next: RelUpdate{PropsChain: tc.chain}}
			if err := encodeRel(pagefile.WeightEncoding{Kind: pagefile.WeightNone}, 1, nil, nil, tc.chain, nil, &w.enc); err != nil {
				t.Fatal(err)
			}
			if w.enc.inRun {
				t.Fatal("the version does not fit the slot, so the test proves nothing")
			}
			if got, err := relCoalescible(w, cur); err != nil || got != tc.want {
				t.Fatalf("relCoalescible = %v, %v, want %v", got, err, tc.want)
			}
		})
	}
}
