package lpg

// edge_slot_instance_test.go — a relationship's instance type in its slot's
// label cell (rmp #3305) and the private build of internal/lpgbuild
// (rmp #3306).

import (
	"errors"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgbuild"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgrestore"
)

// cellOf returns the label cell of the slot of handle on src -> dst.
func cellOf(t *testing.T, g *Graph[string, float64], src, dst string, handle uint64) uint32 {
	t.Helper()
	s, d := mvccNodeID(t, g, src), mvccNodeID(t, g, dst)
	v := g.adj.LoadEntryView(s)
	slot := viewSlotOfHandle(&v, d, handle)
	if slot < 0 {
		t.Fatalf("no slot carries handle %d", handle)
	}
	return slotLabelAt(v.Labels, slot)
}

// mapRecords counts the per-handle map records of g.
func mapRecords(g *Graph[string, float64]) int {
	st := g.edgeInst.Load()
	if st == nil {
		return 0
	}
	n := 0
	for i := range st.handles {
		sh := &st.handles[i]
		sh.mu.RLock()
		for _, im := range sh.m {
			n += im.len()
		}
		sh.mu.RUnlock()
	}
	return n
}

func sortedTypes(ss []string) []string {
	out := slices.Clone(ss)
	sort.Strings(out)
	return out
}

// typedView is one graph's answers to every reader of a relationship's types.
type typedView struct {
	byHandle  []string
	pair      []string
	inUse     []string
	hasRecord bool
	carries   []bool // slotCarriesType for each name of probe, in order
}

func viewTypes(t *testing.T, g *Graph[string, float64], src, dst string, handle uint64, probe []string) typedView {
	t.Helper()
	s, d := mvccNodeID(t, g, src), mvccNodeID(t, g, dst)
	v := typedView{
		byHandle:  sortedTypes(g.EdgeLabelsByHandle(src, dst, handle)),
		pair:      sortedTypes(g.EdgeLabels(src, dst)),
		inUse:     sortedTypes(g.RelationshipTypesInUse()),
		hasRecord: g.HasEdgeHandleLabelRecordByID(s, d, handle),
	}
	ev := g.adj.LoadEntryView(s)
	slot := viewSlotOfHandle(&ev, d, handle)
	for _, name := range probe {
		lid, ok := g.reg.Lookup(name)
		if !ok {
			v.carries = append(v.carries, false)
			continue
		}
		v.carries = append(v.carries, g.slotCarriesTypeAsOf(s, d, handle, slotLabelAt(ev.Labels, slot), encodeSlotLabel(lid), lid, nil))
	}
	return v
}

func equalViews(a, b *typedView) bool {
	return slices.Equal(a.byHandle, b.byHandle) && slices.Equal(a.pair, b.pair) &&
		slices.Equal(a.inUse, b.inUse) && a.hasRecord == b.hasRecord && slices.Equal(a.carries, b.carries)
}

// TestSlotInstance_EquivalentToMapRecord pins the state mapping of rmp #3305:
// every shape that puts a type in a cell reads, through every reader, exactly as
// the same writes do when the type is held in the per-handle map. The map form
// is produced by direct writes (an implicit transaction that does not hold the
// source's claim types a relationship post-creation, so it uses the map).
func TestSlotInstance_EquivalentToMapRecord(t *testing.T) {
	t.Parallel()
	probe := []string{"T", "U", "V"}
	cases := []struct {
		name string
		// cell builds the shape so the type lands in the cell; mapped builds it
		// so the type lands in the map. Both return the relationship's handle.
		cell, mapped func(t *testing.T, g *Graph[string, float64]) uint64
		wantCell     uint32 // the cell value, with T interned first
	}{
		{
			name: "bulk: instance type only",
			cell: func(t *testing.T, g *Graph[string, float64]) uint64 {
				h, err := g.addEdgeTyped("a", "b", 1, "T", nil)
				noErr(t, err)
				return h
			},
			mapped: func(t *testing.T, g *Graph[string, float64]) uint64 {
				h, err := g.AddEdgeH("a", "b", 1)
				noErr(t, err)
				noErr(t, g.SetEdgeLabelByHandle("a", "b", h, "T"))
				return h
			},
			wantCell: slotInstBit | 1,
		},
		{
			name: "cypher: column and instance type",
			cell: func(t *testing.T, g *Graph[string, float64]) uint64 {
				var h uint64
				noErr(t, g.ApplyAtomicallyTx(func(tx WriteTx) error {
					w := g.Writer(tx)
					var err error
					if h, err = w.AddEdgeH("a", "b", 1); err != nil {
						return err
					}
					if err := w.SetEdgeLabel("a", "b", "T"); err != nil {
						return err
					}
					return w.SetEdgeLabelByHandle("a", "b", h, "T")
				}))
				return h
			},
			mapped: func(t *testing.T, g *Graph[string, float64]) uint64 {
				h, err := g.AddEdgeH("a", "b", 1)
				noErr(t, err)
				noErr(t, g.SetEdgeLabel("a", "b", "T"))
				noErr(t, g.SetEdgeLabelByHandle("a", "b", h, "T"))
				return h
			},
			wantCell: slotInstBit | slotColBit | 1,
		},
		{
			name: "pair overflow does not reach an instance-typed slot",
			cell: func(t *testing.T, g *Graph[string, float64]) uint64 {
				h, err := g.addEdgeTyped("a", "b", 1, "T", nil)
				noErr(t, err)
				noErr(t, g.SetEdgeLabel("a", "b", "U")) // no free column-typed slot: overflow
				return h
			},
			mapped: func(t *testing.T, g *Graph[string, float64]) uint64 {
				h, err := g.AddEdgeH("a", "b", 1)
				noErr(t, err)
				noErr(t, g.SetEdgeLabelByHandle("a", "b", h, "T"))
				noErr(t, g.SetEdgeLabel("a", "b", "U"))
				return h
			},
			wantCell: slotInstBit | 1,
		},
		{
			name: "second type goes to the map",
			cell: func(t *testing.T, g *Graph[string, float64]) uint64 {
				h, err := g.addEdgeTyped("a", "b", 1, "T", nil)
				noErr(t, err)
				noErr(t, g.SetEdgeLabelByHandle("a", "b", h, "V"))
				return h
			},
			mapped: func(t *testing.T, g *Graph[string, float64]) uint64 {
				h, err := g.AddEdgeH("a", "b", 1)
				noErr(t, err)
				noErr(t, g.SetEdgeLabelByHandle("a", "b", h, "T"))
				noErr(t, g.SetEdgeLabelByHandle("a", "b", h, "V"))
				return h
			},
			wantCell: slotInstBit | 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gc := New[string, float64](adjlist.Config{})
			gm := New[string, float64](adjlist.Config{})
			hc, hm := tc.cell(t, gc), tc.mapped(t, gm)
			if got := cellOf(t, gc, "a", "b", hc); got != tc.wantCell {
				t.Fatalf("cell = %#x, want %#x", got, tc.wantCell)
			}
			if got := cellOf(t, gm, "a", "b", hm); got&slotInstBit != 0 {
				t.Fatalf("post-creation direct write reached the cell: %#x", got)
			}
			vc, vm := viewTypes(t, gc, "a", "b", hc, probe), viewTypes(t, gm, "a", "b", hm, probe)
			if !equalViews(&vc, &vm) {
				t.Fatalf("cell form reads %+v, map form reads %+v", vc, vm)
			}
		})
	}
}

// TestSlotInstance_NoMapEntryForOneType pins the memory claim: one type per
// relationship written by its creator leaves the per-handle map empty.
func TestSlotInstance_NoMapEntryForOneType(t *testing.T) {
	t.Parallel()
	g := New[string, float64](adjlist.Config{})
	for i := range 40 { // past the entry handle index threshold
		if _, err := g.addEdgeTyped("hub", string(rune('A'+i)), 1, "T", nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := mapRecords(g); n != 0 {
		t.Fatalf("map holds %d records, want 0", n)
	}
	hs := g.AppendEdgeHandles("hub", "B", nil)
	if got := g.EdgeLabelsByHandle("hub", "B", hs[0]); !slices.Equal(got, []string{"T"}) {
		t.Fatalf("EdgeLabelsByHandle = %v", got)
	}
}

// TestSlotInstance_ColumnMismatchUsesMap: a slot whose column carries another
// type cannot hold the instance type, which goes to the map.
func TestSlotInstance_ColumnMismatchUsesMap(t *testing.T) {
	t.Parallel()
	g := New[string, float64](adjlist.Config{})
	var h uint64
	noErr(t, g.ApplyAtomicallyTx(func(tx WriteTx) error {
		w := g.Writer(tx)
		var err error
		if h, err = w.AddEdgeH("a", "b", 1); err != nil {
			return err
		}
		if err := w.SetEdgeLabel("a", "b", "U"); err != nil {
			return err
		}
		return w.SetEdgeLabelByHandle("a", "b", h, "T")
	}))
	if got := cellOf(t, g, "a", "b", h); got != encodeSlotLabel(0) {
		t.Fatalf("cell = %#x, want the plain column U", got)
	}
	if n := mapRecords(g); n != 1 {
		t.Fatalf("map holds %d records, want 1", n)
	}
	if got := g.EdgeLabelsByHandle("a", "b", h); !slices.Equal(got, []string{"T"}) {
		t.Fatalf("EdgeLabelsByHandle = %v", got)
	}
}

// TestSlotInstance_RemoveInstanceKeepsColumn: removing a relationship's
// instance types leaves its column half, as dropping the map record did.
func TestSlotInstance_RemoveInstanceKeepsColumn(t *testing.T) {
	t.Parallel()
	for _, column := range []bool{false, true} {
		g := New[string, float64](adjlist.Config{})
		var h uint64
		noErr(t, g.ApplyAtomicallyTx(func(tx WriteTx) error {
			w := g.Writer(tx)
			var err error
			if h, err = w.AddEdgeH("a", "b", 1); err != nil {
				return err
			}
			if column {
				if err := w.SetEdgeLabel("a", "b", "T"); err != nil {
					return err
				}
			}
			return w.SetEdgeLabelByHandle("a", "b", h, "T")
		}))
		noErr(t, g.RemoveEdgeInstanceByHandle("a", "b", h))
		want := uint32(0)
		if column {
			want = encodeSlotLabel(0)
		}
		if got := cellOf(t, g, "a", "b", h); got != want {
			t.Fatalf("column=%v: cell = %#x, want %#x", column, got, want)
		}
		if got := g.EdgeLabelsByHandle("a", "b", h); got != nil {
			t.Fatalf("column=%v: EdgeLabelsByHandle = %v, want nil", column, got)
		}
	}
}

// TestSlotInstance_SnapshotAndAbort: a cell type written by a transaction is
// invisible to a snapshot taken before it and is withdrawn by its abort.
func TestSlotInstance_SnapshotAndAbort(t *testing.T) {
	t.Parallel()
	g := New[string, float64](adjlist.Config{})
	h0, err := g.addEdgeTyped("a", "b", 1, "T", nil)
	noErr(t, err)
	snap := g.BeginRead()
	defer g.EndRead(snap)
	var h uint64
	noErr(t, g.ApplyAtomicallyTx(func(tx WriteTx) error {
		var err error
		h, err = g.Writer(tx).AddEdgeH("a", "b", 1)
		if err != nil {
			return err
		}
		return g.Writer(tx).SetEdgeLabelByHandle("a", "b", h, "U")
	}))
	s, d := mvccNodeID(t, g, "a"), mvccNodeID(t, g, "b")
	if got := g.EdgeLabelsByHandleIDAsOf(s, d, h, snap); got != nil {
		t.Fatalf("snapshot before the write sees %v", got)
	}
	if got := g.EdgeLabelsByHandleIDAsOf(s, d, h0, snap); !slices.Equal(got, []string{"T"}) {
		t.Fatalf("snapshot reads %v for the earlier relationship", got)
	}
	tx := g.BeginVersionedTx()
	h2, err := g.Writer(tx).AddEdgeH("a", "c", 1)
	noErr(t, err)
	noErr(t, g.Writer(tx).SetEdgeLabelByHandle("a", "c", h2, "V"))
	if got := cellOf(t, g, "a", "c", h2); got&slotInstBit == 0 {
		t.Fatalf("the creating transaction's type is not in the cell: %#x", got)
	}
	doomForTest(tx)
	g.EndVersionedTx(tx)
	if got := g.EdgeLabelsByHandle("a", "c", h2); got != nil {
		t.Fatalf("aborted type visible: %v", got)
	}
	if n, _ := g.OutDegree("a"); n != 2 {
		t.Fatalf("out-degree after abort %d, want 2", n)
	}
}

// TestAddEdgeTyped_EquivalentToSequential: the fused append reads exactly as
// AddEdgeH, SetEdgeLabelByHandle and one SetEdgePropertyByHandle per property,
// for one and several properties and a source mixing both (rmp #3306).
func TestAddEdgeTyped_EquivalentToSequential(t *testing.T) {
	t.Parallel()
	type rel struct {
		dst   string
		typ   string
		props []lpgbuild.Prop[PropertyValue]
	}
	p := func(k string, v PropertyValue) lpgbuild.Prop[PropertyValue] {
		return lpgbuild.Prop[PropertyValue]{Key: k, Value: v}
	}
	rels := make([]rel, 0, 70)
	for i := range 70 {
		r := rel{dst: string(rune('A' + i%7)), typ: []string{"T", "U", ""}[i%3]}
		switch i % 4 {
		case 1:
			r.props = []lpgbuild.Prop[PropertyValue]{p("a", Int64Value(int64(i)))}
		case 2:
			r.props = []lpgbuild.Prop[PropertyValue]{p("a", Int64Value(int64(i))), p("b", StringValue("x")), p("d", DateValue(time.Date(2012, 1, 1+i, 0, 0, 0, 0, time.UTC)))}
		case 3:
			r.props = []lpgbuild.Prop[PropertyValue]{p("b", StringValue("y")), p("c", BoolValue(i%2 == 0)), p("e", Float64Value(float64(i)))}
		}
		rels = append(rels, r)
	}
	fused := New[string, float64](adjlist.Config{})
	seq := New[string, float64](adjlist.Config{})
	hf := make([]uint64, 0, len(rels))
	hs := make([]uint64, 0, len(rels))
	for _, r := range rels {
		h, err := fused.addEdgeTyped("src", r.dst, 1, r.typ, r.props)
		noErr(t, err)
		hf = append(hf, h)
		h2, err := seq.AddEdgeH("src", r.dst, 1)
		noErr(t, err)
		if r.typ != "" {
			noErr(t, seq.SetEdgeLabelByHandle("src", r.dst, h2, r.typ))
		}
		for _, pr := range r.props {
			noErr(t, seq.SetEdgePropertyByHandle("src", r.dst, h2, pr.Key, pr.Value))
		}
		hs = append(hs, h2)
	}
	for i, r := range rels {
		if a, b := fused.EdgeLabelsByHandle("src", r.dst, hf[i]), seq.EdgeLabelsByHandle("src", r.dst, hs[i]); !slices.Equal(a, b) {
			t.Fatalf("rel %d types: fused %v, sequential %v", i, a, b)
		}
		a, b := fused.EdgePropertiesByHandle("src", r.dst, hf[i]), seq.EdgePropertiesByHandle("src", r.dst, hs[i])
		if len(a) != len(b) {
			t.Fatalf("rel %d props: fused %v, sequential %v", i, a, b)
		}
		for k, v := range b {
			if !valuesEqual(a[k], v) {
				t.Fatalf("rel %d prop %q: fused %v, sequential %v", i, k, a[k], v)
			}
		}
	}
	if !slices.Equal(sortedTypes(fused.RelationshipTypesInUse()), sortedTypes(seq.RelationshipTypesInUse())) {
		t.Fatal("RelationshipTypesInUse differs")
	}
}

// TestLpgbuild_PrivateBuild pins the bounds of the MVCC exception of rmp #3306:
// only a fresh graph is accepted, the build records no version, Arm turns
// versioning on for good, and the armed graph isolates snapshots.
func TestLpgbuild_PrivateBuild(t *testing.T) {
	t.Parallel()
	used := New[string, float64](adjlist.Config{})
	noErr(t, used.AddNode("x"))
	if _, err := lpgbuild.Begin[string, float64, PropertyValue](used); !errors.Is(err, lpgbuild.ErrNotFresh) {
		t.Fatalf("Begin on a written graph: err = %v, want ErrNotFresh", err)
	}
	if !used.mvccArmed {
		t.Fatal("a refused Begin disarmed the graph")
	}

	g := New[string, float64](adjlist.Config{})
	b, err := lpgbuild.Begin[string, float64, PropertyValue](g)
	noErr(t, err)
	if g.mvccArmed {
		t.Fatal("Begin left versioning armed")
	}
	h, err := b.AddEdge("a", "b", 1, "T", []lpgbuild.Prop[PropertyValue]{{Key: "k", Value: Int64Value(1)}})
	noErr(t, err)
	noErr(t, g.SetNodeLabel("a", "L"))
	if n := g.adj.VersionCount(); n != 0 {
		t.Fatalf("private build recorded %d adjacency versions", n)
	}
	b.Arm()
	if !g.mvccArmed {
		t.Fatal("Arm left versioning off")
	}
	if _, err := b.AddEdge("a", "c", 1, "T", nil); !errors.Is(err, lpgbuild.ErrArmed) {
		t.Fatalf("AddEdge after Arm: err = %v, want ErrArmed", err)
	}
	if got := g.EdgeLabelsByHandle("a", "b", h); !slices.Equal(got, []string{"T"}) {
		t.Fatalf("built type = %v", got)
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)
	noErr(t, g.SetEdgePropertyByHandle("a", "b", h, "k", Int64Value(2)))
	s, d := mvccNodeID(t, g, "a"), mvccNodeID(t, g, "b")
	if v, _ := g.EdgePropertyByHandleIDAsOf(s, d, h, "k", snap); !valuesEqual(v, Int64Value(1)) {
		t.Fatalf("snapshot taken before the write reads %v, want 1", v)
	}
	if !g.HasNodeLabelAsOf("a", "L", snap) {
		t.Fatal("a label written during the build is invisible to a later snapshot")
	}
}

// TestTypedAppender_FusedEqualsSeparate: the replay/txn fused append leaves the
// state the two frames applied one after the other leave, including when the
// edge already exists (a snapshot loaded it).
func TestTypedAppender_FusedEqualsSeparate(t *testing.T) {
	t.Parallel()
	fused := New[string, float64](adjlist.Config{})
	sep := New[string, float64](adjlist.Config{})
	ta := lpgrestore.TypedAppenderOf[string, float64](fused)
	for i, h := range []uint64{5, 9, 5} { // the third repeats: not inserted
		ins, err := ta.AddEdgeHTyped("a", "b", 1, h, "T")
		noErr(t, err)
		if want := i < 2; ins != want {
			t.Fatalf("step %d inserted = %v", i, ins)
		}
		if _, err := sep.AddEdgeHIfAbsent("a", "b", 1, h); err != nil {
			t.Fatal(err)
		}
		noErr(t, sep.replayEdgeLabelByHandle(mvccNodeID(t, sep, "a"), mvccNodeID(t, sep, "b"), h, "T"))
	}
	for _, h := range []uint64{5, 9} {
		if a, b := fused.EdgeLabelsByHandle("a", "b", h), sep.EdgeLabelsByHandle("a", "b", h); !slices.Equal(a, b) {
			t.Fatalf("handle %d: fused %v, separate %v", h, a, b)
		}
		if got := cellOf(t, fused, "a", "b", h); got != slotInstBit|1 {
			t.Fatalf("handle %d: cell %#x", h, got)
		}
	}
	if n, _ := fused.OutDegree("a"); n != 2 {
		t.Fatalf("out-degree %d, want 2", n)
	}
}

// TestRestoreEdgeHandleSlots_TypesInCells: the per-source restore puts each
// record's first type in its slot's cell and the rest in the map, and a
// labels.bin column restored onto such a slot merges or demotes (rmp #3305).
func TestRestoreEdgeHandleSlots_TypesInCells(t *testing.T) {
	t.Parallel()
	g := New[string, float64](adjlist.Config{})
	hs := make([]uint64, 0, 3)
	for _, d := range []string{"b", "c", "d"} {
		h, err := g.AddEdgeH("a", d, 1)
		noErr(t, err)
		hs = append(hs, h)
	}
	src := mvccNodeID(t, g, "a")
	// Column labels first, as recovery applies labels.bin before edgehandles.bin.
	noErr(t, g.SetEdgeLabel("a", "b", "T"))
	recs := []edgeHandleSlotRestore{
		{Dst: mvccNodeID(t, g, "b"), Handle: hs[0], Labels: []string{"T"}},
		{Dst: mvccNodeID(t, g, "c"), Handle: hs[1], Labels: []string{"U", "V"}},
		{Dst: mvccNodeID(t, g, "d"), Handle: hs[2], Labels: []string{"T"}},
		{Dst: mvccNodeID(t, g, "d"), Handle: 999, Labels: []string{"W"}}, // no slot
	}
	if _, _, err := g.restoreEdgeHandleSlots(src, recs, false); err != nil {
		t.Fatal(err)
	}
	tl, _ := g.reg.Lookup("T")
	ul, _ := g.reg.Lookup("U")
	if got, want := cellOf(t, g, "a", "b", hs[0]), encodeSlotLabel(tl)|slotInstBit|slotColBit; got != want {
		t.Fatalf("b cell %#x, want %#x", got, want)
	}
	if got, want := cellOf(t, g, "a", "c", hs[1]), encodeSlotLabel(ul)|slotInstBit; got != want {
		t.Fatalf("c cell %#x, want %#x", got, want)
	}
	if got := sortedTypes(g.EdgeLabelsByHandle("a", "c", hs[1])); !slices.Equal(got, []string{"U", "V"}) {
		t.Fatalf("c types %v", got)
	}
	if got := g.EdgeLabelsByHandleID(src, mvccNodeID(t, g, "d"), 999); !slices.Equal(got, []string{"W"}) {
		t.Fatalf("slotless record types %v, want [W] as the per-record restore kept them", got)
	}
	// A labels.bin column of another type restored onto d's instance-typed
	// slot demotes its instance type to the map; reads are unchanged.
	dst := mvccNodeID(t, g, "d")
	ok, err := g.SetEdgeRelTypeAtSlotByID(src, dst, 0, "U")
	noErr(t, err)
	if !ok {
		t.Fatal("ordinal 0 of a->d did not resolve")
	}
	if got := cellOf(t, g, "a", "d", hs[2]); got != encodeSlotLabel(ul) {
		t.Fatalf("d cell %#x, want plain U", got)
	}
	if got := g.EdgeLabelsByHandle("a", "d", hs[2]); !slices.Equal(got, []string{"T"}) {
		t.Fatalf("d instance types after demotion %v", got)
	}
}

// noErr fails t on a non-nil err.
func noErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
