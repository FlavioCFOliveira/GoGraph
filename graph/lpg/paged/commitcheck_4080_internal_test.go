package paged

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestIDListKeepsEveryIDInLittleRoom_4080: a list has each id that was added, and grows with the
// different ids and not with the writes.
func TestIDListKeepsEveryIDInLittleRoom_4080(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, different := range []int{1, 2, 700, 1500, 5000} {
		var l idList
		want := map[uint64]bool{}
		for range 100_000 {
			id := uint64(r.IntN(different))
			l.add(id)
			want[id] = true
		}
		room := cap(l.ids)
		l.sort()
		if len(l.ids) != len(want) || !slices.IsSorted(l.ids) {
			t.Errorf("%d different ids: the list has %d of %d", different, len(l.ids), len(want))
		}
		if room > max(2048, 5*different) {
			t.Errorf("%d different ids take room for %d", different, room)
		}
	}
}

// TestWrittenSetIsReleased_4080: the end of a transaction empties the lists and keeps little room.
func TestWrittenSetIsReleased_4080(t *testing.T) {
	testfw.Begin(t)
	for _, n := range []int{10, 200_000} {
		var w writtenSet
		w.reset(7)
		for id := range uint64(n) {
			w.nodes.add(id)
			w.rels.add(id)
		}
		w.release()
		if room := (cap(w.nodes.ids) + cap(w.rels.ids)) * 8; len(w.nodes.ids)+len(w.rels.ids) != 0 || w.gen != 0 || room > maxRetainedScratch {
			t.Errorf("%d ids: %d and %d are left, in %d bytes", n, len(w.nodes.ids), len(w.rels.ids), room)
		}
	}
}
