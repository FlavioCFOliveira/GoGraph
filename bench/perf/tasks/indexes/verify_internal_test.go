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
		if _, err := s.build(k); err != nil {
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

// TestBuildScansTheGraph: IndexBuild reads the graph, not the generator's
// arrays or tables computed in Setup. After a node and a relationship are
// added to the graph behind the fixture's back, every kind's build counts
// them, and the hash index holds a value written to the graph after open
// (rmp #3278, F8).
func TestBuildScansTheGraph(t *testing.T) {
	ctx := context.Background()
	s, err := open(ctx, 256, 2, 7)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	k0, _ := s.g.AdjList().Mapper().Resolve(s.ids[0]) // node 0 is an Item
	if err := apply(ctx, s.g, func(wv lpg.WriteView[string, float64]) error {
		h, err := wv.AddEdgeH("n1", "n2", 1)
		if err != nil {
			return err
		}
		return errors.Join(
			wv.AddNode("extra"), wv.SetNodeLabel("extra", labelItem), wv.SetNodeProperty("extra", propV, lpg.Int64Value(5)),
			wv.SetNodeProperty(k0, propV, lpg.Int64Value(s.card+9)),
			wv.SetEdgeLabelByHandle("n1", "n2", h, relLink), wv.SetEdgePropertyByHandle("n1", "n2", h, propW, lpg.Int64Value(3)),
		)
	}); err != nil {
		t.Fatal(err)
	}
	extra, ok := s.g.AdjList().Mapper().Lookup("extra")
	if !ok {
		t.Fatal("extra not interned")
	}
	items := int64(0)
	for _, it := range s.item {
		if it {
			items++
		}
	}
	nodes, edges := int64(len(s.ids)), int64(len(s.edges))
	for kind, want := range map[string]int64{
		kindLabel: nodes + 1, kindHash: items + 1, kindBTree: items + 1, kindBSI: items + 1,
		kindStats: items + 1, kindCount: edges + 1, kindRelProp: edges + 1,
	} {
		got, err := s.build(kind)
		if err != nil {
			t.Fatalf("build %s: %v", kind, err)
		}
		if got != want {
			t.Errorf("build %s counted %d entries, want %d (the graph's)", kind, got, want)
		}
	}
	if !s.hsh.Contains(5, extra) || !s.hsh.Contains(s.card+9, s.ids[0]) {
		t.Error("the hash index lacks values written to the graph after open")
	}
}
