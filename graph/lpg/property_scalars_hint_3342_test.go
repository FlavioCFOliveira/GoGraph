package lpg

// property_scalars_hint_3342_test.go — the memoised multi-key read (rmp #3342):
// a wide bag's keys are found at their memoised index positions, re-verified,
// and the answers are exactly those of the single-key read.
//
// Layer: short.

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/scalarseam"
)

// hintKey names the i-th key of the 3342 tests.
func hintKey(i int) string { return fmt.Sprintf("k%02d", i) }

// TestNodePropertyScalarsHinted_MatchesSingleReads is the property-based
// equivalence test of rmp #3342: across nodes of several layouts — narrow,
// wide and map-tier bags, key sets shared or not — read in an interleaved order
// through hints that persist from read to read (one per key list, and one
// shared by both lists so that it is reset on every switch), with later writes
// between the reads and a key interned only after the first read, every answer
// equals [Graph.NodePropertyScalarByIDAsOf] for the same key, at a snapshot
// taken before the writes and at the current version.
func TestNodePropertyScalarsHinted_MatchesSingleReads(t *testing.T) {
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
			// A few keys moved out of the prefix, so templates of one width
			// still differ in their key sets.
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
		lists := [][]string{
			rapid.SliceOfN(rapid.SampledFrom(pool), 1, 8).Draw(rt, "listA"),
			rapid.SliceOfN(rapid.SampledFrom(pool), 1, 8).Draw(rt, "listB"),
		}
		maxN := 0
		for _, l := range lists {
			maxN = max(maxN, len(l))
		}
		out := make([]PropertyScalar, maxN)
		present := make([]bool, maxN)

		// The current version first, with its writes; the snapshot then reads
		// nodes whose undo records those writes left behind.
		for _, s := range []*Snapshot{nil, snap} {
			view := g.ReadAt(s)
			var perList [2]scalarseam.Hint
			var shared scalarseam.Hint
			for op := range rapid.IntRange(1, 40).Draw(rt, "ops") {
				name := fmt.Sprintf("op%d", op)
				ni := rapid.IntRange(0, nNodes-1).Draw(rt, name+"/node")
				if s == nil && rapid.IntRange(0, 4).Draw(rt, name+"/write") == 0 {
					// A later write to the current version, between reads made
					// through live hints: a set may add "late", interning it.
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
				keys := lists[li]
				h := &perList[li]
				if rapid.Bool().Draw(rt, name+"/shared") {
					h = &shared
				}
				scalarseam.NodeScalars(view, uint64(ids[ni]), keys, h, out, present)
				for i, k := range keys {
					want, wantOK := g.NodePropertyScalarByIDAsOf(ids[ni], k, s)
					if present[i] != wantOK || out[i] != want {
						rt.Fatalf("snapshot %v, node %d, key %q: hinted (%+v, %v), single (%+v, %v)",
							s != nil, ni, k, out[i], present[i], want, wantOK)
					}
				}
			}
		}
	})
}

// wideUniformGraph builds nodes nodes, each carrying the same 24 keys k00..k23
// with string values of varying length, so that their wide bags share one
// index order but not one set of record offsets. It also interns "absent" on
// a node outside that set.
func wideUniformGraph(tb testing.TB, nodes int) (*Graph[string, float64], []graph.NodeID) {
	tb.Helper()
	g := New[string, float64](adjlist.Config{})
	ids := make([]graph.NodeID, nodes)
	for ni := range nodes {
		name := fmt.Sprintf("n%d", ni)
		if err := g.AddNode(name); err != nil {
			tb.Fatal(err)
		}
		for i := range 24 {
			v := StringValue(strings.Repeat("v", (ni*7+i*3)%40))
			if i%4 == 1 {
				v = Int64Value(int64(ni*1000 + i))
			}
			if err := g.SetNodeProperty(name, hintKey(i), v); err != nil {
				tb.Fatal(err)
			}
		}
		ids[ni], _ = g.adj.Mapper().Lookup(name)
	}
	if err := g.AddNode("other"); err != nil {
		tb.Fatal(err)
	}
	if err := g.SetNodeProperty("other", "absent", Int64Value(1)); err != nil {
		tb.Fatal(err)
	}
	return g, ids
}

// TestNodePropertyScalarsHinted_NoSearchAfterFirstRowOfALayout is the counter
// test of rmp #3342: reading three present keys, one interned-but-absent key
// and one never-interned key from wide bags of one key set runs one binary
// search per interned key on the first row and none on any later row of that
// key set. A bag of another key set costs searches again, and the next row of
// the first key set costs them once more and then none.
func TestNodePropertyScalarsHinted_NoSearchAfterFirstRowOfALayout(t *testing.T) {
	g, ids := wideUniformGraph(t, 40)
	defer func() { _ = g.Close() }()
	view := g.ReadAt(nil)
	keys := []string{"k03", "k11", "k20", "absent", "never-interned"}
	out := make([]PropertyScalar, len(keys))
	present := make([]bool, len(keys))
	var h scalarseam.Hint

	read := func(id graph.NodeID) {
		t.Helper()
		scalarseam.NodeScalars(view, uint64(id), keys, &h, out, present)
		for i, k := range keys {
			want, wantOK := g.NodePropertyScalarByIDAsOf(id, k, nil)
			if present[i] != wantOK || out[i] != want {
				t.Fatalf("node %d key %q: hinted (%+v, %v), single (%+v, %v)", id, k, out[i], present[i], want, wantOK)
			}
		}
	}

	read(ids[0])
	if h.Searches != 4 {
		t.Fatalf("first row: %d searches, want 4 (one per interned key)", h.Searches)
	}
	for _, id := range ids[1:] {
		read(id)
	}
	if h.Searches != 4 {
		t.Fatalf("after %d rows of one key set: %d searches, want 4 (none after the first row)", len(ids), h.Searches)
	}

	// A bag of another key set: k00 removed shifts every position down by one.
	if err := g.DelNodeProperty("n0", "k00"); err != nil {
		t.Fatal(err)
	}
	read(ids[0])
	afterOther := h.Searches
	if afterOther <= 4 {
		t.Fatalf("row of another key set: %d searches, want more than 4", afterOther)
	}
	read(ids[1])
	read(ids[2])
	if h.Searches != afterOther+4 {
		t.Fatalf("back to the first key set: %d searches, want %d (one row of searches, then none)", h.Searches, afterOther+4)
	}
}

// TestNodePropertyScalarsHinted_ZeroAlloc pins that a memoised read allocates
// nothing once its hint has grown to the key list.
func TestNodePropertyScalarsHinted_ZeroAlloc(t *testing.T) {
	g, ids := wideUniformGraph(t, 2)
	defer func() { _ = g.Close() }()
	view := g.ReadAt(nil)
	keys := []string{"k01", "k07", "k13", "k19", "absent"}
	out := make([]PropertyScalar, len(keys))
	present := make([]bool, len(keys))
	var h scalarseam.Hint
	scalarseam.NodeScalars(view, uint64(ids[0]), keys, &h, out, present)
	if n := testing.AllocsPerRun(50, func() {
		scalarseam.NodeScalars(view, uint64(ids[1]), keys, &h, out, present)
	}); n != 0 {
		t.Fatalf("memoised read allocates %v per call", n)
	}
	if v, _ := out[0].Int64(); !present[0] || v != 1001 || present[4] {
		t.Fatalf("out = %+v, present = %v", out, present)
	}
}

// TestBagKeyOnlyAtAgreesWithKeyAt pins bagKeyOnlyAt to bagKeyAt's key on every
// record of a wide bag whose key ids span every id width.
func TestBagKeyOnlyAtAgreesWithKeyAt(t *testing.T) {
	var b propBag
	ks := []PropertyKeyID{0, 1, 255, 256, 65535, 65536, math.MaxUint32, 7, 300, 70000}
	for i, k := range ks {
		b.set(k, StringValue(strings.Repeat("s", i*30)))
	}
	if b.hdr>>bagTierShift != bagTierWide {
		t.Fatalf("bag tier %d, want wide", b.hdr>>bagTierShift)
	}
	recs := bagRecords(b.bytes())
	seen := 0
	for off := 0; off < len(recs); {
		k, next := bagKeyAt(recs, off)
		if got := bagKeyOnlyAt(recs, off); got != k {
			t.Fatalf("offset %d: bagKeyOnlyAt %d, bagKeyAt %d", off, got, k)
		}
		seen++
		off = next
	}
	if seen != len(ks) {
		t.Fatalf("walked %d records, want %d", seen, len(ks))
	}
}
