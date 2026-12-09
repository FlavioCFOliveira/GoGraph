package lpg

// edge_handle_restore_test.go — the edge-handle restore (rmp #3135, slot model
// of rmp #3137) must leave the state of sequential SetEdgeLabelByHandleID /
// SetEdgePropertyByHandleID calls on a property-less relationship, replace a
// slot's set per the v1 restore rule, stay versioned, stay linear in the
// source's degree, and refuse a long token before changing anything.
//
// Layer: short.

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// handleRestoreCase is one record for the equivalence table.
type handleRestoreCase struct {
	name   string
	labels []string
	props  []edgeHandlePropertyRestore
	// preset is written with the per-call form before the record, so the
	// instance already has a bag (the had branch).
	preset []edgeHandlePropertyRestore
}

func hp(key string, v PropertyValue) edgeHandlePropertyRestore {
	return edgeHandlePropertyRestore{Key: key, Value: v}
}

func strProps(n int) []edgeHandlePropertyRestore {
	out := make([]edgeHandlePropertyRestore, n)
	for i := range out {
		out[i] = hp(fmt.Sprintf("k%d", i), StringValue(fmt.Sprintf("value-%d", i)))
	}
	return out
}

func handleRestoreCases() []handleRestoreCase {
	return []handleRestoreCase{
		{name: "labels only", labels: []string{"A", "B"}},
		{name: "one property", props: strProps(1)},
		{name: "mixed scalars", labels: []string{"T"}, props: []edgeHandlePropertyRestore{
			hp("s", StringValue("x")), hp("i", Int64Value(-5)), hp("f", Float64Value(1.5)), hp("b", BoolValue(true)),
			hp("e", StringValue("")),
		}},
		{name: "stream tier full", props: strProps(bagLinearMax)},
		{name: "map tier by count", props: strProps(bagLinearMax + 3)},
		{name: "map tier by kind", props: []edgeHandlePropertyRestore{
			hp("s", StringValue("x")), hp("t", TimeValue(time.Unix(42, 7).UTC())),
			hp("l", ListValue([]PropertyValue{Int64Value(1), StringValue("y")})), hp("by", BytesValue([]byte{1, 2})),
		}},
		{name: "duplicate key small", props: []edgeHandlePropertyRestore{
			hp("a", Int64Value(1)), hp("b", Int64Value(2)), hp("a", Int64Value(3)),
		}},
		{name: "duplicates fold to stream", props: append(strProps(bagLinearMax), strProps(2)...)},
		{name: "existing bag", preset: strProps(3), props: []edgeHandlePropertyRestore{
			hp("k1", StringValue("over")), hp("new", Int64Value(9)),
		}},
	}
}

// slotGraph returns a graph holding one relationship a->b created with
// [Graph.AddEdgeH], its endpoint ids and its handle: a relationship whose
// properties have a slot to live in (rmp #3137).
func slotGraph(t *testing.T) (*Graph[string, float64], graph.NodeID, graph.NodeID, uint64) {
	t.Helper()
	g := New[string, float64](adjlist.Config{})
	h, err := g.AddEdgeH("a", "b", 1)
	if err != nil {
		t.Fatalf("AddEdgeH: %v", err)
	}
	return g, mvccNodeID(t, g, "a"), mvccNodeID(t, g, "b"), h
}

// TestRestoreEdgeHandle_EquivalentToSequential is the equivalence gate of rmp
// #3135, restated for the slot model of rmp #3137: for every record shape —
// every kind, duplicated keys, a relationship that already carries properties —
// the restore leaves the labels of one SetEdgeLabelByHandleID per label and the
// properties one SetEdgePropertyByHandleID per property in order leaves on a
// relationship that carried NONE. A record replaces its slot's property set (the
// v1 restore rule, condition C4), so a preset is dropped.
func TestRestoreEdgeHandle_EquivalentToSequential(t *testing.T) {
	t.Parallel()
	for _, tc := range handleRestoreCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			seq, srcID, dstID, handle := slotGraph(t)
			bulk, _, _, bh := slotGraph(t)
			if bh != handle {
				t.Fatalf("handles differ: %d vs %d", bh, handle)
			}
			for _, p := range tc.preset {
				if err := bulk.SetEdgePropertyByHandleID(srcID, dstID, handle, p.Key, p.Value); err != nil {
					t.Fatal(err)
				}
			}
			for _, l := range tc.labels {
				if err := seq.SetEdgeLabelByHandleID(srcID, dstID, handle, l); err != nil {
					t.Fatal(err)
				}
			}
			for _, p := range tc.props {
				if err := seq.SetEdgePropertyByHandleID(srcID, dstID, handle, p.Key, p.Value); err != nil {
					t.Fatal(err)
				}
			}
			if err := restoreEdgeHandleAny(bulk, srcID, dstID, handle, tc.labels, tc.props); err != nil {
				t.Fatalf("restoreEdgeHandle: %v", err)
			}
			if got, want := bulk.EdgeLabelsByHandleID(srcID, dstID, handle), seq.EdgeLabelsByHandleID(srcID, dstID, handle); !reflect.DeepEqual(got, want) {
				t.Errorf("labels = %v, want %v", got, want)
			}
			got, want := bulk.EdgePropertiesByHandleID(srcID, dstID, handle), seq.EdgePropertiesByHandleID(srcID, dstID, handle)
			if len(tc.props) == 0 && len(tc.preset) > 0 {
				// A label-only record leaves the preset: restoreEdgeHandle replaces
				// only when the record carries properties; the per-source restore
				// applies the replace rule to label-only records.
				return
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("properties = %v, want %v", got, want)
			}
		})
	}
}

// TestRestoreEdgeHandleSlots_LinearInDegree is the regression gate of rmp #3130
// and #3135 for the slot model: restoring every relationship of one source of
// degree n in one run copies the source's columns once, so the bytes allocated
// per record stay bounded as n grows. One restore per record would copy the
// whole block per record, O(n) bytes each. The values are checked, so a
// cheaper but wrong restore cannot pass.
func TestRestoreEdgeHandleSlots_LinearInDegree(t *testing.T) {
	g := New[string, float64](adjlist.Config{})
	const n = 2000
	handles := make([]uint64, n)
	for i := range handles {
		h, err := g.AddEdgeH("hub", fmt.Sprintf("d%d", i), 1)
		if err != nil {
			t.Fatal(err)
		}
		handles[i] = h
	}
	src := mvccNodeID(t, g, "hub")
	props := make([]edgeHandlePropertyRestore, 8)
	for i := range props {
		props[i] = hp(fmt.Sprintf("key%d", i), StringValue(strings.Repeat("v", 48)))
	}
	recs := make([]edgeHandleSlotRestore, n)
	for i := range recs {
		recs[i] = edgeHandleSlotRestore{Dst: mvccNodeID(t, g, fmt.Sprintf("d%d", i)), Handle: handles[i], Props: props}
	}
	for i := range props { // intern the keys outside the measurement
		_ = g.pkeys.intern(props[i].Key)
	}
	var missing int
	allocs := testingAllocBytes(func() {
		var err error
		if missing, _, err = restoreEdgeHandleSlotsAny(g, src, recs, false); err != nil {
			t.Fatal(err)
		}
	})
	if missing != 0 {
		t.Fatalf("missing = %d, want 0", missing)
	}
	perRecord := allocs / n
	t.Logf("slot restore: %d B per record at degree %d", perRecord, n)
	for i := 0; i < n; i += 397 {
		if got := g.EdgePropertiesByHandle("hub", fmt.Sprintf("d%d", i), handles[i]); len(got) != len(props) {
			t.Fatalf("relationship %d carries %d properties, want %d", i, len(got), len(props))
		}
	}
	if perRecord > 1024 {
		t.Fatalf("restoring %d records of one source allocated %d B per record, want <= 1024 B: "+
			"the block is being copied per record", n, perRecord)
	}
}

// TestRestoreEdgeHandleSlots_ReplacesTheSlot pins the v1 restore rule
// (condition C4 of docs/design-edge-property-dedup-2026-11.md): per-pair
// properties restored onto every slot of a pair are REPLACED on each slot an
// edgehandles.bin record names, a record without properties included, and kept
// on a slot no record names. A record naming no slot of the source is counted,
// and so is the pair, which mixes named and unnamed slots (rmp #3138); a pair
// whose every slot is named is not mixed.
func TestRestoreEdgeHandleSlots_ReplacesTheSlot(t *testing.T) {
	t.Parallel()
	g := New[string, float64](adjlist.Config{})
	var hs [3]uint64
	for i := range hs {
		h, err := g.AddEdgeH("a", "b", 1)
		if err != nil {
			t.Fatal(err)
		}
		hs[i] = h
	}
	hc, err := g.AddEdgeH("a", "c", 1) // a pair whose only slot is named
	if err != nil {
		t.Fatal(err)
	}
	if err := g.SetEdgeProperty("a", "b", "pair", Int64Value(7)); err != nil {
		t.Fatal(err)
	}
	src, dst, dstC := mvccNodeID(t, g, "a"), mvccNodeID(t, g, "b"), mvccNodeID(t, g, "c")
	missing, mixed, err := restoreEdgeHandleSlotsAny(g, src, []edgeHandleSlotRestore{
		{Dst: dst, Handle: hs[0], Props: []edgeHandlePropertyRestore{hp("own", Int64Value(1))}},
		{Dst: dst, Handle: hs[1]},
		{Dst: dst, Handle: hs[2] + 100, Props: []edgeHandlePropertyRestore{hp("ghost", Int64Value(9))}},
		{Dst: dstC, Handle: hc},
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	if missing != 1 {
		t.Errorf("missing = %d, want 1", missing)
	}
	if mixed != 1 {
		t.Errorf("mixed = %d, want 1 (a -> b mixes named and unnamed slots; a -> c does not)", mixed)
	}
	if got := g.EdgePropertiesByHandle("a", "b", hs[0]); len(got) != 1 || got["own"] != Int64Value(1) {
		t.Errorf("slot 0 = %v, want {own:1}", got)
	}
	if got := g.EdgePropertiesByHandle("a", "b", hs[1]); len(got) != 0 {
		t.Errorf("slot 1 = %v, want {} (a property-less record replaces the pair value)", got)
	}
	if got := g.EdgePropertiesByHandle("a", "b", hs[2]); len(got) != 1 || got["pair"] != Int64Value(7) {
		t.Errorf("slot 2 = %v, want {pair:7} (no record names it)", got)
	}
}

// TestRestoreEdgeHandle_StaysVersioned pins that the restore is still an MVCC
// write: a reader from before the restore keeps seeing the old properties, and
// a reader from after sees the new set, which replaced the old one.
func TestRestoreEdgeHandle_StaysVersioned(t *testing.T) {
	g, srcID, dstID, handle := slotGraph(t)
	pinHorizon(t, g)
	if err := g.SetEdgePropertyByHandleID(srcID, dstID, handle, "a", Int64Value(1)); err != nil {
		t.Fatal(err)
	}
	before := g.readTS()
	if err := restoreEdgeHandleAny(g, srcID, dstID, handle, nil, []edgeHandlePropertyRestore{hp("a", Int64Value(2)), hp("b", Int64Value(3))}); err != nil {
		t.Fatal(err)
	}
	after := g.readTS()
	old := g.EdgePropertiesByHandleIDAsOf(srcID, dstID, handle, snapAt(before))
	if v, _ := old["a"].Int64(); len(old) != 1 || v != 1 {
		t.Errorf("reader from before sees %v, want {a:1}", old)
	}
	cur := g.EdgePropertiesByHandleIDAsOf(srcID, dstID, handle, snapAt(after))
	if v, _ := cur["a"].Int64(); len(cur) != 2 || v != 2 {
		t.Errorf("reader from after sees %v, want {a:2 b:3}", cur)
	}
}

// TestRestoreEdgeHandle_LongTokenChangesNothing pins the refusal: a record with
// one over-long key is refused whole, with ErrTokenTooLong, and leaves no label
// and no property behind.
func TestRestoreEdgeHandle_LongTokenChangesNothing(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("k", MaxTokenLen+1)
	g, srcID, dstID, h := slotGraph(t)
	err := restoreEdgeHandleAny(g, srcID, dstID, h, []string{"OK"}, []edgeHandlePropertyRestore{hp("fine", Int64Value(1)), hp(long, Int64Value(2))})
	if !errors.Is(err, ErrTokenTooLong) {
		t.Fatalf("error = %v, want ErrTokenTooLong", err)
	}
	if l := g.EdgeLabelsByHandleID(srcID, dstID, h); len(l) != 0 {
		t.Errorf("labels after refusal = %v, want none", l)
	}
	if p := g.EdgePropertiesByHandleID(srcID, dstID, h); len(p) != 0 {
		t.Errorf("properties after refusal = %v, want none", p)
	}
}

// testingAllocBytes returns the bytes fn allocates, measured by TotalAlloc
// with a collection before, so concurrent tests in the package add noise only
// when they run in parallel with it (the callers do not call t.Parallel).
func testingAllocBytes(fn func()) uint64 {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	fn()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}
