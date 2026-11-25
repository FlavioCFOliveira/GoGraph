package lpg

import (
	"fmt"
	"reflect"
	"testing"

	"pgregory.net/rapid"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
)

// restoreValue draws a value of every storage kind the columnar block keys on,
// including the date-shaped string folded into the int32 column.
func restoreValue(t *rapid.T, label string) PropertyValue {
	switch rapid.IntRange(0, 6).Draw(t, label+".kind") {
	case 0:
		return Int64Value(rapid.Int64Range(-3, 3).Draw(t, label+".i"))
	case 1:
		return Float64Value(float64(rapid.IntRange(-3, 3).Draw(t, label+".f")) / 2)
	case 2:
		return BoolValue(rapid.Bool().Draw(t, label+".b"))
	case 3:
		return StringValue(rapid.SampledFrom([]string{"a", "b", ""}).Draw(t, label+".s"))
	case 4:
		return StringValue(rapid.SampledFrom([]string{"\x012020-01-15", "\x011999-12-31"}).Draw(t, label+".d"))
	case 5:
		return BytesValue([]byte{byte(rapid.IntRange(0, 3).Draw(t, label+".y"))})
	default:
		return ListValue([]PropertyValue{Int64Value(rapid.Int64Range(0, 2).Draw(t, label+".l"))})
	}
}

// slotContents returns, per adjacency slot of src, the (key -> value) set the
// columnar block carries, by key name (the two graphs may intern keys in a different
// order: the per-call form interns a key even for an absent edge), so two graphs can be compared slot by slot rather
// than only through the coalesced per-pair view.
func slotContents(g *Graph[string, int64], src string) []map[string]PropertyValue {
	id, ok := g.adj.Mapper().Lookup(src)
	if !ok {
		return nil
	}
	nbs, _ := g.adj.LoadEntry(id)
	block := asEdgePropCols(g.adj.LoadEntryAux(id))
	out := make([]map[string]PropertyValue, len(nbs))
	for i := range nbs {
		m := map[string]PropertyValue{}
		block.forEachAt(i, func(k PropertyKeyID, v PropertyValue) {
			name, _ := g.pkeys.Resolve(k)
			m[name] = v
		})
		out[i] = m
	}
	return out
}

// TestRestoreEdgeProperties_MatchesSequentialSets pins the contract of
// [Graph.restoreEdgeProperties]: applying a run of assignments in one call
// leaves every slot of the source exactly as one SetEdgeProperty per
// assignment, in the same order, would. The run covers parallel edges,
// overwrites, a key changing kind on a slot, absent edges, every storage kind,
// and a source that already carries properties (including a fused-append
// shared block) before the run.
func TestRestoreEdgeProperties_MatchesSequentialSets(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		nDst := rapid.IntRange(1, 12).Draw(t, "nDst")
		keys := []string{"k0", "k1", "k2"}
		seq := New[string, int64](adjlist.Config{})
		bulk := New[string, int64](adjlist.Config{})
		both := func(f func(g *Graph[string, int64]) error) {
			for _, g := range []*Graph[string, int64]{seq, bulk} {
				if err := f(g); err != nil {
					t.Fatalf("setup: %v", err)
				}
			}
		}
		// Edges: every destination at least once, some twice (parallel slots),
		// some created through the fused property-carrying append.
		for d := range nDst {
			dst := fmt.Sprintf("d%d", d)
			copies := rapid.IntRange(1, 3).Draw(t, "copies")
			for range copies {
				if rapid.Bool().Draw(t, "fused") {
					v := restoreValue(t, "fusedv")
					both(func(g *Graph[string, int64]) error {
						return g.AddEdgeLabeledWithProperty("s", dst, 0, "R", keys[0], v)
					})
				} else {
					both(func(g *Graph[string, int64]) error { return g.AddEdge("s", dst, 0) })
				}
			}
		}
		// An unconnected destination, so some assignments target no edge.
		both(func(g *Graph[string, int64]) error { return g.AddNode("orphan") })

		srcID, _ := seq.adj.Mapper().Lookup("s")
		n := rapid.IntRange(0, 60).Draw(t, "n")
		props := make([]edgePropertyRestore, 0, n)
		for i := range n {
			dst := "orphan"
			if d := rapid.IntRange(0, nDst).Draw(t, "dst"); d < nDst {
				dst = fmt.Sprintf("d%d", d)
			}
			key := rapid.SampledFrom(keys).Draw(t, "key")
			v := restoreValue(t, fmt.Sprintf("v%d", i))
			if err := seq.SetEdgeProperty("s", dst, key, v); err != nil {
				t.Fatalf("SetEdgeProperty: %v", err)
			}
			dstID, _ := bulk.adj.Mapper().Lookup(dst)
			props = append(props, edgePropertyRestore{Dst: dstID, Key: key, Value: v})
		}
		if err := bulk.restoreEdgeProperties(srcID, props, lpgrestore.SlotTarget{}); err != nil {
			t.Fatalf("restoreEdgeProperties: %v", err)
		}

		if got, want := slotContents(bulk, "s"), slotContents(seq, "s"); !reflect.DeepEqual(got, want) {
			t.Fatalf("slot contents differ:\n bulk %v\n seq  %v", got, want)
		}
		for d := range nDst {
			dst := fmt.Sprintf("d%d", d)
			if got, want := bulk.EdgeProperties("s", dst), seq.EdgeProperties("s", dst); !reflect.DeepEqual(got, want) {
				t.Fatalf("EdgeProperties(s, %s) = %v, want %v", dst, got, want)
			}
		}
	})
}

// TestRestoreEdgeProperties_LeavesPriorBlockIntact pins the isolation half of
// the in-place build: the block a reader loaded before the call keeps every
// value it held, because the builder writes only into its own copies.
func TestRestoreEdgeProperties_LeavesPriorBlockIntact(t *testing.T) {
	g := New[string, int64](adjlist.Config{})
	const deg = 40
	for d := range deg {
		dst := fmt.Sprintf("d%d", d)
		if err := g.AddEdge("s", dst, 0); err != nil {
			t.Fatal(err)
		}
		if err := g.SetEdgeProperty("s", dst, "k", Int64Value(int64(d))); err != nil {
			t.Fatal(err)
		}
	}
	srcID, _ := g.adj.Mapper().Lookup("s")
	before := asEdgePropCols(g.adj.LoadEntryAux(srcID))
	want := make([]PropertyValue, deg)
	for i := range deg {
		want[i], _ = before.get(g.pkeys.intern("k"), i)
	}

	props := make([]edgePropertyRestore, 0, deg*2)
	for d := range deg {
		dstID, _ := g.adj.Mapper().Lookup(fmt.Sprintf("d%d", d))
		props = append(props,
			edgePropertyRestore{Dst: dstID, Key: "k", Value: Int64Value(int64(1000 + d))},
			edgePropertyRestore{Dst: dstID, Key: "k2", Value: StringValue("x")})
	}
	if err := g.restoreEdgeProperties(srcID, props, lpgrestore.SlotTarget{}); err != nil {
		t.Fatal(err)
	}

	keyID := g.pkeys.intern("k")
	for i := range deg {
		if got, _ := before.get(keyID, i); !reflect.DeepEqual(got, want[i]) {
			t.Fatalf("prior block slot %d = %v, want %v (mutated in place)", i, got, want[i])
		}
	}
	if _, ok := before.get(g.pkeys.intern("k2"), 0); ok {
		t.Fatal("prior block gained a column")
	}
	if v, _ := g.GetEdgeProperty("s", "d7", "k"); !reflect.DeepEqual(v, Int64Value(1007)) {
		t.Fatalf("restored value = %v, want 1007", v)
	}
}

// TestRestoreEdgeProperties_SkipsRefusedKeys pins that an element the per-call
// form would refuse (here an over-long key) is skipped while the rest of the
// run is applied, and that an element whose edge is absent interns no key.
func TestRestoreEdgeProperties_SkipsRefusedKeys(t *testing.T) {
	g := New[string, int64](adjlist.Config{})
	if err := g.AddEdge("s", "d", 0); err != nil {
		t.Fatal(err)
	}
	if err := g.AddNode("orphan"); err != nil {
		t.Fatal(err)
	}
	srcID, _ := g.adj.Mapper().Lookup("s")
	dID, _ := g.adj.Mapper().Lookup("d")
	oID, _ := g.adj.Mapper().Lookup("orphan")
	long := string(make([]byte, MaxTokenLen+1))
	props := []edgePropertyRestore{
		{Dst: dID, Key: long, Value: Int64Value(1)},
		{Dst: dID, Key: "ok", Value: Int64Value(2)},
		{Dst: oID, Key: "never", Value: Int64Value(3)},
	}
	if err := g.restoreEdgeProperties(srcID, props, lpgrestore.SlotTarget{}); err != nil {
		t.Fatal(err)
	}
	if got := g.EdgeProperties("s", "d"); !reflect.DeepEqual(got, map[string]PropertyValue{"ok": Int64Value(2)}) {
		t.Fatalf("EdgeProperties = %v", got)
	}
	if _, ok := g.pkeys.Lookup("never"); ok {
		t.Fatal("key of an absent edge was interned")
	}
}

// TestRestoreEdgeProperties_HandlelessTarget pins the slot selection of a
// version-6 properties.bin restore (rmp #3138): with
// lpgrestore.SlotTarget.HandlelessOnly an element writes only the slots of its
// pair that carried no stable handle when the snapshot was written, which are
// the slots with handle 0 and the slots whose handle the CSR apply minted above
// every handle of the image (MintedAbove). A slot restored with its own handle
// is left as it was. The zero target writes every slot (the v1 rule).
func TestRestoreEdgeProperties_HandlelessTarget(t *testing.T) {
	t.Parallel()
	build := func(t *testing.T) (*Graph[string, int64], uint64) {
		g := New[string, int64](adjlist.Config{})
		if err := g.AdjList().AddEdgeH("s", "d", 0, 0); err != nil { // handle 0
			t.Fatal(err)
		}
		h, err := g.AddEdgeH("s", "d", 0) // restored with its own handle
		if err != nil {
			t.Fatal(err)
		}
		if err := g.AdjList().AddEdgeH("s", "d", 0, h+100); err != nil { // minted above the image
			t.Fatal(err)
		}
		return g, h
	}
	t.Run("handleless", func(t *testing.T) {
		g, h := build(t)
		srcID, _ := g.adj.Mapper().Lookup("s")
		dstID, _ := g.adj.Mapper().Lookup("d")
		props := []edgePropertyRestore{{Dst: dstID, Key: "k", Value: Int64Value(5)}}
		if err := g.restoreEdgeProperties(srcID, props, lpgrestore.SlotTarget{HandlelessOnly: true, MintedAbove: h + 50}); err != nil {
			t.Fatal(err)
		}
		want := []map[string]PropertyValue{{"k": Int64Value(5)}, {}, {"k": Int64Value(5)}}
		if got := slotContents(g, "s"); !reflect.DeepEqual(got, want) {
			t.Fatalf("slots = %v, want %v (the handled slot must be left alone)", got, want)
		}
	})
	t.Run("v1", func(t *testing.T) {
		g, _ := build(t)
		srcID, _ := g.adj.Mapper().Lookup("s")
		dstID, _ := g.adj.Mapper().Lookup("d")
		props := []edgePropertyRestore{{Dst: dstID, Key: "k", Value: Int64Value(5)}}
		if err := g.restoreEdgeProperties(srcID, props, lpgrestore.SlotTarget{}); err != nil {
			t.Fatal(err)
		}
		k5 := map[string]PropertyValue{"k": Int64Value(5)}
		if got := slotContents(g, "s"); !reflect.DeepEqual(got, []map[string]PropertyValue{k5, k5, k5}) {
			t.Fatalf("slots = %v, want k=5 on every slot", got)
		}
	})
}
