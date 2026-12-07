package lpgmvcc

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// TestWriteClassifiesConflicts: a write that collides with another open
// transaction returns a conflict matching mvcc.ErrSerializationConflict under
// hot keys (an expected outcome) and one that matches nothing expected under
// disjoint keys (a run failure); both are accounted as one abort, and the
// engine's abort counter agrees.
func TestWriteClassifiesConflicts(t *testing.T) {
	s, err := open(context.Background(), 8, 2, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	peer := s.g.BeginVersionedTx()
	if err := s.g.Writer(peer).SetNodeProperty(s.keys[0], propV, lpg.Int64Value(-7)); err != nil {
		t.Fatal(err)
	}
	set := func(wv lpg.WriteView[string, float64]) error {
		return wv.SetNodeProperty(s.keys[0], propV, lpg.Int64Value(-8))
	}
	hot := s.write(context.Background(), s.g.NewSession(), keysHot, false, set)
	if !errors.Is(hot, mvcc.ErrSerializationConflict) {
		t.Fatalf("hot keys: %v, want a serialization conflict", hot)
	}
	dis := s.write(context.Background(), s.g.NewSession(), keysDisjoint, false, set)
	if dis == nil || errors.Is(dis, mvcc.ErrSerializationConflict) || errors.Is(dis, lpg.ErrDirectWriteConflict) {
		t.Fatalf("disjoint keys: %v, want an error matching no expected conflict", dis)
	}
	s.g.EndVersionedTx(peer)
	if got := s.aborts.Load(); got != 2 {
		t.Fatalf("accounted %d aborts, want 2", got)
	}
	if got := s.g.MVCCStats().Write.Aborts - s.base.Aborts; got != 2 {
		t.Fatalf("engine aborted %d, want 2", got)
	}
}
