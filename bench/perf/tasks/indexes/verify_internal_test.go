package indexes

import (
	"context"
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestVerificationCatchesCorruption: the checks that make a run fail do fire.
// A stray hash entry makes both the hash build check and an equality seek on
// that value disagree with the naive scan, and an unmaintained write makes
// the btree check fail.
func TestVerificationCatchesCorruption(t *testing.T) {
	s, err := open(context.Background(), 256, 2, 7)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tab := s.curTables()
	for _, k := range []string{kindLabel, kindHash, kindBTree, kindBSI, kindCount, kindRelProp, kindStats} {
		if _, err := s.build(k, tab); err != nil {
			t.Fatalf("build %s: %v", k, err)
		}
		if err := s.verify(k, tab); err != nil {
			t.Fatalf("verify %s on a clean build: %v", k, err)
		}
	}

	q := 0
	stray := s.ids[3] // node 3 is an Other node: never indexed
	s.hsh.Insert(s.eqVals[q], stray)
	if err := s.verify(kindHash, tab); !errors.Is(err, ErrVerify) {
		t.Fatalf("hash verify with a stray entry: %v, want ErrVerify", err)
	}
	// The seek's own comparison, as SeekEq(kind: "hash") makes it.
	if err := check("SeekEq(hash)", q, bitmapDigest(s.hsh.Lookup(s.eqVals[q])), tab.expEq[q]); !errors.Is(err, ErrVerify) {
		t.Fatalf("seek over a stray entry: %v, want ErrVerify", err)
	}

	key, _ := s.g.AdjList().Mapper().Resolve(s.ids[0])
	if err := apply(context.Background(), s.g, func(wv lpg.WriteView[string, float64]) error {
		return wv.SetNodeProperty(key, propV, lpg.Int64Value(tab.v[0]+1))
	}); err != nil {
		t.Fatal(err)
	}
	s.stale.Store(true)
	if err := s.verify(kindBTree, s.curTables()); !errors.Is(err, ErrVerify) {
		t.Fatalf("btree verify after an unmaintained write: %v, want ErrVerify", err)
	}
}
