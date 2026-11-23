package lpg

// edge_handle_restore_test.go — the bulk per-handle restore (rmp #3135) must
// leave exactly the state of sequential SetEdgeLabelByHandleID /
// SetEdgePropertyByHandleID calls, stay versioned, and refuse a long token
// before changing anything.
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
		{name: "stream tier full", props: strProps(smallBagMax)},
		{name: "map tier by count", props: strProps(smallBagMax + 3)},
		{name: "map tier by kind", props: []edgeHandlePropertyRestore{
			hp("s", StringValue("x")), hp("t", TimeValue(time.Unix(42, 7).UTC())),
			hp("l", ListValue([]PropertyValue{Int64Value(1), StringValue("y")})), hp("by", BytesValue([]byte{1, 2})),
		}},
		{name: "duplicate key small", props: []edgeHandlePropertyRestore{
			hp("a", Int64Value(1)), hp("b", Int64Value(2)), hp("a", Int64Value(3)),
		}},
		{name: "duplicates fold to stream", props: append(strProps(smallBagMax), strProps(2)...)},
		{name: "existing bag", preset: strProps(3), props: []edgeHandlePropertyRestore{
			hp("k1", StringValue("over")), hp("new", Int64Value(9)),
		}},
	}
}

// TestRestoreEdgeHandle_EquivalentToSequential is the equivalence gate of rmp
// #3135: for every record shape — stream and map tiers, every kind, duplicated
// keys, an instance that already has a bag — the bulk restore leaves the same
// labels, the same properties, and the same bag representation as one
// SetEdgeLabelByHandleID per label and one SetEdgePropertyByHandleID per
// property in order.
func TestRestoreEdgeHandle_EquivalentToSequential(t *testing.T) {
	t.Parallel()
	for _, tc := range handleRestoreCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			seq, srcID, dstID := sideGraph(t)
			bulk, _, _ := sideGraph(t)
			const handle = uint64(11)
			for _, g := range []*Graph[string, float64]{seq, bulk} {
				for _, p := range tc.preset {
					if err := g.SetEdgePropertyByHandleID(srcID, dstID, handle, p.Key, p.Value); err != nil {
						t.Fatal(err)
					}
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
			if got, want := bulk.EdgePropertiesByHandleID(srcID, dstID, handle), seq.EdgePropertiesByHandleID(srcID, dstID, handle); !reflect.DeepEqual(got, want) {
				t.Errorf("properties = %v, want %v", got, want)
			}
			gb, wb := handleBag(bulk, srcID, dstID, handle), handleBag(seq, srcID, dstID, handle)
			if (gb.m != nil) != (wb.m != nil) {
				t.Errorf("bag tier: map=%v, sequential map=%v", gb.m != nil, wb.m != nil)
			}
			if gb.m == nil && len(gb.buf) != len(wb.buf) {
				t.Errorf("stream bag is %d bytes, sequential %d", len(gb.buf), len(wb.buf))
			}
			if gb.m == nil && cap(gb.buf) != len(gb.buf) {
				t.Errorf("stream bag has spare capacity %d > %d: breaks the immutability invariant", cap(gb.buf), len(gb.buf))
			}
		})
	}
}

// handleBag returns the stored bag of one edge instance.
func handleBag(g *Graph[string, float64], srcID, dstID graph.NodeID, handle uint64) propBag {
	k := edgeKey{src: srcID, dst: dstID}
	sh := g.edgeHandlePropShardFor(k)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	im := sh.m[k]
	b, _ := im.get(handle)
	return b
}

// TestRestoreEdgeHandle_NoPreImageCopy is the regression gate of rmp #3135.
// Restoring a fresh instance's properties one SetEdgePropertyByHandleID at a
// time copied the whole bag as the MVCC pre-image on every property after the
// first (clonePropBag) and rebuilt the bag one record larger each time: 4,670
// MiB of garbage on the audited store. The bulk restore builds the bag once and
// clones nothing. For one label and 8 properties of 48-byte strings it
// allocates 1,339-1,342 B per instance, where the per-call form allocates
// 4,935 B (both measured); the 2,048 B budget separates them, and the restored values are checked so a
// cheaper but wrong restore cannot pass.
func TestRestoreEdgeHandle_NoPreImageCopy(t *testing.T) {
	g, srcID, dstID := sideGraph(t)
	props := make([]edgeHandlePropertyRestore, smallBagMax)
	for i := range props {
		props[i] = hp(fmt.Sprintf("key%d", i), StringValue(strings.Repeat("v", 48)))
	}
	labels := []string{"REL"}
	// Intern every token first so the measured loop counts only the restore.
	if err := restoreEdgeHandleAny(g, srcID, dstID, 1, labels, props); err != nil {
		t.Fatal(err)
	}
	const n = 2000
	allocs := testingAllocBytes(func() {
		for h := uint64(2); h < n+2; h++ {
			if err := restoreEdgeHandleAny(g, srcID, dstID, h, labels, props); err != nil {
				t.Fatal(err)
			}
		}
	})
	perInstance := allocs / n
	t.Logf("bulk restore: %d B per instance", perInstance)
	if got := g.EdgePropertiesByHandleID(srcID, dstID, n+1); len(got) != smallBagMax {
		t.Fatalf("restored instance carries %d properties, want %d", len(got), smallBagMax)
	}
	if perInstance > 2048 {
		t.Fatalf("restoring one instance of %d properties allocated %d B, want <= 2048 B: "+
			"the MVCC pre-image copy per property is back", smallBagMax, perInstance)
	}
}

// TestRestoreEdgeHandle_StaysVersioned pins that the bulk restore is still an
// MVCC write: on an instance that already has a bag, a reader from before the
// restore keeps seeing the old bag, and a reader from after sees the new one.
func TestRestoreEdgeHandle_StaysVersioned(t *testing.T) {
	g, srcID, dstID := sideGraph(t)
	pinHorizon(t, g)
	const handle = uint64(5)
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
	g, srcID, dstID := sideGraph(t)
	long := strings.Repeat("k", MaxTokenLen+1)
	err := restoreEdgeHandleAny(g, srcID, dstID, 3, []string{"OK"}, []edgeHandlePropertyRestore{hp("fine", Int64Value(1)), hp(long, Int64Value(2))})
	if !errors.Is(err, ErrTokenTooLong) {
		t.Fatalf("error = %v, want ErrTokenTooLong", err)
	}
	if l := g.EdgeLabelsByHandleID(srcID, dstID, 3); len(l) != 0 {
		t.Errorf("labels after refusal = %v, want none", l)
	}
	if p := g.EdgePropertiesByHandleID(srcID, dstID, 3); len(p) != 0 {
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
