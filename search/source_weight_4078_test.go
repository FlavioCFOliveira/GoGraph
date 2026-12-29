package search

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestCursorSourceWeightAfterRevocation_4078: a weight that cannot be read because the snapshot is
// revoked ends the arcs with ErrSnapshotTooOld, so the caller knows that it may try again. Without
// a revocation the error of the read stays.
func TestCursorSourceWeightAfterRevocation_4078(t *testing.T) {
	testfw.Begin(t)
	st, ids := arcsStoreSource(t, 2, [][2]int{{0, 1}})
	unreadable := errors.New("no weight")
	for _, revoke := range []bool{false, true} {
		revoked := false
		s, err := NewCursorSource(CursorConfig[int64]{Kernel: st.Kernel, Snapshot: st.Snapshot,
			Decode:  func([]byte) (int64, error) { revoked = revoke; return 0, unreadable },
			Revoked: func() bool { return revoked }})
		if err != nil {
			t.Fatal(err)
		}
		for a := range s.Out(t.Context(), graph.NodeID(ids[0])) {
			t.Errorf("arc %v without a weight", a)
		}
		want := unreadable
		if revoke {
			want = mvcc.ErrSnapshotTooOld
		}
		if !errors.Is(s.Err(), want) {
			t.Errorf("revoked %v: %v, want %v", revoke, s.Err(), want)
		}
		s.Close()
	}
}
