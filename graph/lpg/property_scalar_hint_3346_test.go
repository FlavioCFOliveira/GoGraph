package lpg

// property_scalar_hint_3346_test.go — the memoised single-key read (rmp #3346):
// a wide bag's key is found at its memoised index position, re-verified, and
// the answer is exactly that of the unmemoised single-key read.
//
// Layer: short.

import (
	"fmt"
	"testing"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/scalarseam"
)

// TestNodePropertyScalarHinted_MatchesSingleRead is the property-based
// equivalence test of rmp #3346: across nodes of several layouts — narrow, wide
// and map-tier bags, key sets shared or not — read in an interleaved order
// through hints that persist from read to read (one per key, and one shared by
// two keys so that it is reset on every switch), with later writes between the
// reads and a key interned only after the first read, every answer equals
// [Graph.NodePropertyScalarByIDAsOf] for the same key, at a snapshot taken
// before the writes and at the current version.
func TestNodePropertyScalarHinted_MatchesSingleRead(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		g := New[string, float64](adjlist.Config{})
		defer func() { _ = g.Close() }()

		const universe = 30
		nTemplates := rapid.IntRange(1, 3).Draw(rt, "templates")
		templates := make([][]bool, nTemplates)
		for ti := range templates {
			width := rapid.IntRange(0, universe).Draw(rt, fmt.Sprintf("t%d/width", ti))
			templates[ti] = make([]bool, universe)
			for i := range width {
				templates[ti][i] = true
			}
			for j := range rapid.IntRange(0, 3).Draw(rt, fmt.Sprintf("t%d/flips", ti)) {
				k := rapid.IntRange(0, universe-1).Draw(rt, fmt.Sprintf("t%d/flip%d", ti, j))
				templates[ti][k] = !templates[ti][k]
			}
		}
		nNodes := rapid.IntRange(1, 6).Draw(rt, "nodes")
		ids := make([]graph.NodeID, nNodes)
		for ni := range nNodes {
			name := fmt.Sprintf("n%d", ni)
			if err := g.AddNode(name); err != nil {
				rt.Fatal(err)
			}
			tpl := templates[rapid.IntRange(0, nTemplates-1).Draw(rt, name+"/tpl")]
			for i, on := range tpl {
				if on {
					if err := g.SetNodeProperty(name, hintKey(i), genPropertyValue(rt, name+"/"+hintKey(i))); err != nil {
						rt.Fatal(err)
					}
				}
			}
			ids[ni], _ = g.adj.Mapper().Lookup(name)
		}

		snap := g.BeginRead()
		defer g.EndRead(snap)

		pool := make([]string, 0, universe+2)
		for i := range universe {
			pool = append(pool, hintKey(i))
		}
		pool = append(pool, "never-interned", "late")
		// Two single-key lists; the identity of each slice binds a hint to it.
		lists := [2][]string{
			{rapid.SampledFrom(pool).Draw(rt, "keyA")},
			{rapid.SampledFrom(pool).Draw(rt, "keyB")},
		}

		for _, s := range []*Snapshot{nil, snap} {
			view := g.ReadAt(s)
			var perKey [2]scalarseam.Hint
			var shared scalarseam.Hint
			for op := range rapid.IntRange(1, 40).Draw(rt, "ops") {
				name := fmt.Sprintf("op%d", op)
				ni := rapid.IntRange(0, nNodes-1).Draw(rt, name+"/node")
				if s == nil && rapid.IntRange(0, 4).Draw(rt, name+"/write") == 0 {
					k := rapid.SampledFrom(append(pool[:universe:universe], "late")).Draw(rt, name+"/wkey")
					node := fmt.Sprintf("n%d", ni)
					var err error
					if rapid.Bool().Draw(rt, name+"/del") {
						err = g.DelNodeProperty(node, k)
					} else {
						err = g.SetNodeProperty(node, k, genPropertyValue(rt, name+"/wval"))
					}
					if err != nil {
						rt.Fatal(err)
					}
					continue
				}
				li := rapid.IntRange(0, 1).Draw(rt, name+"/list")
				h := &perKey[li]
				if rapid.Bool().Draw(rt, name+"/shared") {
					h = &shared
				}
				got, gotOK := scalarseam.NodeScalar[PropertyScalar](view, uint64(ids[ni]), lists[li], h)
				want, wantOK := g.NodePropertyScalarByIDAsOf(ids[ni], lists[li][0], s)
				if gotOK != wantOK || got != want {
					rt.Fatalf("snapshot %v, node %d, key %q: hinted (%+v, %v), single (%+v, %v)",
						s != nil, ni, lists[li][0], got, gotOK, want, wantOK)
				}
			}
		}
	})
}

// TestNodePropertyScalarHinted_NoSearchAfterFirstRowOfALayout is the counter
// test of rmp #3346: a present key and an interned-but-absent key each cost one
// binary search on the first wide bag of a key set and none on any later bag of
// that key set; a never-interned key costs none. A bag of another key set costs
// a search again, and the next bag of the first key set one more, then none.
func TestNodePropertyScalarHinted_NoSearchAfterFirstRowOfALayout(t *testing.T) {
	g, ids := wideUniformGraph(t, 40)
	defer func() { _ = g.Close() }()
	view := g.ReadAt(nil)

	for _, tc := range []struct {
		key        string
		firstRow   int
		otherShape bool // whether removing k00 moves the key's index position
	}{
		{"k11", 1, true},
		{"absent", 1, true},
		{"never-interned", 0, false},
	} {
		t.Run(tc.key, func(t *testing.T) {
			keys := []string{tc.key}
			var h scalarseam.Hint
			read := func(id graph.NodeID) {
				t.Helper()
				got, gotOK := scalarseam.NodeScalar[PropertyScalar](view, uint64(id), keys, &h)
				want, wantOK := g.NodePropertyScalarByIDAsOf(id, tc.key, nil)
				if gotOK != wantOK || got != want {
					t.Fatalf("node %d: hinted (%+v, %v), single (%+v, %v)", id, got, gotOK, want, wantOK)
				}
			}
			read(ids[0])
			if h.Searches != tc.firstRow {
				t.Fatalf("first row: %d searches, want %d", h.Searches, tc.firstRow)
			}
			for _, id := range ids[2:] {
				read(id)
			}
			if h.Searches != tc.firstRow {
				t.Fatalf("after %d rows of one key set: %d searches, want %d (none after the first row)", len(ids)-1, h.Searches, tc.firstRow)
			}
		})
	}

	// A bag of another key set: k00 removed from n1 shifts every position down
	// by one, so the memo misses there and on the next bag of the first set.
	if err := g.DelNodeProperty("n1", "k00"); err != nil {
		t.Fatal(err)
	}
	keys := []string{"k11"}
	var h scalarseam.Hint
	for _, id := range []graph.NodeID{ids[0], ids[1], ids[2], ids[3], ids[4]} {
		got, gotOK := scalarseam.NodeScalar[PropertyScalar](view, uint64(id), keys, &h)
		want, wantOK := g.NodePropertyScalarByIDAsOf(id, "k11", nil)
		if gotOK != wantOK || got != want {
			t.Fatalf("node %d: hinted (%+v, %v), single (%+v, %v)", id, got, gotOK, want, wantOK)
		}
	}
	if h.Searches != 3 {
		t.Fatalf("rows of set A, B, A, A, A: %d searches, want 3", h.Searches)
	}
}

// TestNodePropertyScalarHinted_ZeroAlloc pins that a memoised single-key read
// allocates nothing once its hint has grown to the key.
func TestNodePropertyScalarHinted_ZeroAlloc(t *testing.T) {
	g, ids := wideUniformGraph(t, 2)
	defer func() { _ = g.Close() }()
	view := g.ReadAt(nil)
	keys := []string{"k01"}
	var h scalarseam.Hint
	scalarseam.NodeScalar[PropertyScalar](view, uint64(ids[0]), keys, &h)
	var (
		got PropertyScalar
		ok  bool
	)
	if n := testing.AllocsPerRun(50, func() {
		got, ok = scalarseam.NodeScalar[PropertyScalar](view, uint64(ids[1]), keys, &h)
	}); n != 0 {
		t.Fatalf("memoised single-key read allocates %v per call", n)
	}
	if v, _ := got.Int64(); !ok || v != 1001 {
		t.Fatalf("read = (%+v, %v), want (1001, true)", got, ok)
	}
}
