package record

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestDenseSeenGivesBackALargeMap_4037: a pooled transaction keeps a small map only.
func TestDenseSeenGivesBackALargeMap_4037(t *testing.T) {
	for _, tc := range []struct {
		entries int
		kept    bool
	}{{1, true}, {keptDenseSeen, true}, {keptDenseSeen + 1, false}, {maxDenseSeen + 10, false}} {
		var d DenseSeen
		for i := range tc.entries {
			d.put(uint64(i)+1, 7, versionID{ptr: undo.MakePtr(uint64(i)+1, 64)})
		}
		if len(d.at) > maxDenseSeen {
			t.Errorf("%d entries put: %d kept, the bound is %d", tc.entries, len(d.at), maxDenseSeen)
		}
		d.Reset()
		if len(d.at) != 0 || (d.at != nil) != tc.kept {
			t.Errorf("%d entries put: after Reset %d entries, map kept %t, want none and %t", tc.entries, len(d.at), d.at != nil, tc.kept)
		}
	}
}

// TestVersionID_4037: the pointer names a committed version whatever its stamp became; one in
// flight is named by its writer too, because its undo page can be used again.
func TestVersionID_4037(t *testing.T) {
	p, q := undo.MakePtr(5, 64), undo.MakePtr(6, 64)
	writer, other := mvcc.TxIDBase+1, mvcc.TxIDBase+2
	committed, flying := versionID{ptr: p}, versionID{ptr: p, stamp: writer}
	for _, tc := range []struct {
		name string
		v    versionID
		h    Header
		want bool
	}{
		{"committed", committed, Header{UndoPtr: p, Stamp: writer}, true},
		{"committed, stamp rewritten", committed, Header{UndoPtr: p, Stamp: 9}, true},
		{"committed, another version", committed, Header{UndoPtr: q, Stamp: 9}, false},
		{"in flight", flying, Header{UndoPtr: p, Stamp: writer}, true},
		{"in flight, the page used again", flying, Header{UndoPtr: p, Stamp: other}, false},
		{"in flight, stamp rewritten", flying, Header{UndoPtr: p, Stamp: 9}, false},
		{"none", versionID{}, Header{Stamp: 9}, false},
	} {
		if got := tc.v.is(tc.h); got != tc.want {
			t.Errorf("%s: %t, want %t", tc.name, got, tc.want)
		}
	}
}
