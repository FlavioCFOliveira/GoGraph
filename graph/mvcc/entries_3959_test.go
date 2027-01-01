package mvcc

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestCommitStatus_EntriesAndReady: the occupancy of the rings counts the transactions
// in flight and the ended ones that are not purged, and Ready the streams a new writer
// could take (rmp #3959).
func TestCommitStatus_EntriesAndReady(t *testing.T) {
	testfw.Begin(t)
	cs := newStatus(t, 2)
	want := func(step string, entries, ready, held int) {
		t.Helper()
		if s := cs.Stats(); s.Entries != entries || s.Ready != ready || s.StreamsHeld != held || cs.Entries() != entries {
			t.Errorf("%s: %+v, want %d entries, %d streams ready, %d held", step, s, entries, ready, held)
		}
	}
	want("new", 0, 2, 0)
	ended := make([]uint64, 0, CommitRingSlots)
	for i := range CommitRingSlots {
		id := begin(t, cs, 0)
		want("in flight", i+1, 1, 1)
		commit(t, cs, id, uint64(i+1))
		ended = append(ended, id)
	}
	want("one ring full", CommitRingSlots, 1, 0)
	other := begin(t, cs, 0)
	want("the other stream held", CommitRingSlots+1, 0, 1)
	if err := cs.Forget(ended[0]); err != nil {
		t.Fatal(err)
	}
	want("one entry purged", CommitRingSlots, 1, 1)
	if err := cs.Abort(other, uint64(CommitRingSlots)); err != nil {
		t.Fatal(err)
	}
	want("rolled back, not purged", CommitRingSlots, 2, 0)
}
