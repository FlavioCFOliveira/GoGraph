package storecheck

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// TestUnpurgedRecords covers a stream whose head page purge has freed (rmp #3972):
// purge never visits the rest of that transaction again, so its no-flip records
// justify no stale entry.
func TestUnpurgedRecords(t *testing.T) {
	testfw.Begin(t)
	rest := []undoRec{{txid: 1, kind: undo.KindIndexInsert}, {txid: 1, kind: undo.KindIndexBit}}
	next := []undoRec{{txid: 2, kind: undo.KindTxHdr}, {txid: 2, kind: undo.KindIndexInsert}}
	all := append(append([]undoRec{}, rest...), next...)
	for _, tc := range []struct {
		name  string
		st    streamInfo
		first uint64 // transaction of the first record left, 0 for none
		n     int
	}{
		{"head in place", streamInfo{recs: all}, 1, 4},
		{"head freed", streamInfo{recs: all, purged: true}, 2, 2},
		{"head freed, nothing after", streamInfo{recs: rest, purged: true}, 0, 0},
	} {
		got := tc.st.unpurged()
		if len(got) != tc.n || tc.n > 0 && got[0].txid != tc.first {
			t.Errorf("%s: %d records left (%+v), want %d from transaction %d", tc.name, len(got), got, tc.n, tc.first)
		}
	}
}
