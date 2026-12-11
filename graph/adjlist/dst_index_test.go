package adjlist

import (
	"fmt"
	"math/bits"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// dst_index_test.go — the destination-ordered slot read of rmp #3340.
//
// Layer: short.

// slotRec is an inedgeseam.SlotVisitor that records every slot it is handed
// and stops after stopAt of them (0: never).
type slotRec struct {
	got    [][2]uint64
	stopAt int
}

func (r *slotRec) VisitSlot(handle uint64, cell uint32) bool {
	r.got = append(r.got, [2]uint64{handle, uint64(cell)})
	return r.stopAt > 0 && len(r.got) == r.stopAt
}

// scanSlotsTo is the reference: the slots of v pointing at dst, in slot order,
// as a scan of the neighbour column finds them.
func scanSlotsTo[W any](v EntryView[W], dst graph.NodeID) [][2]uint64 {
	var out [][2]uint64
	for i, nb := range v.Neighbours {
		if nb == dst {
			out = append(out, [2]uint64{cellOf(v.Handles, i), uint64(cellOf(v.Labels, i))})
		}
	}
	return out
}

// TestSlotsTo_MatchesScan: on entries below and above dstIndexMinDegree, with
// parallel slots to one destination, slots compacted by removals, labelled and
// unlabelled slots, and an absent destination, slotsTo hands the visitor
// exactly the slots a scan finds, in slot order; stops where the visitor stops;
// and reads the whole column below the threshold, O(log d) plus the run above
// it. The index is built once per entry version.
func TestSlotsTo_MatchesScan(t *testing.T) {
	t.Parallel()
	for _, deg := range []int{5, dstIndexMinDegree - 1, dstIndexMinDegree, 200, 4096} {
		t.Run(fmt.Sprint(deg), func(t *testing.T) {
			t.Parallel()
			a := New[string, float64](Config{})
			const pool = 13
			for i := range deg {
				// A stride coprime to the pool interleaves the destinations, so
				// the slots of one destination are scattered across the entry.
				if err := a.AddEdgeH("s", fmt.Sprintf("d%d", (i*7)%pool), 1, uint64(i+1)); err != nil {
					t.Fatal(err)
				}
			}
			for _, k := range []string{"absent", "d0", "d1", "d2", "d3", "d4", "d5", "d6", "d7", "d8", "d9", "d10", "d11", "d12"} {
				if err := a.AddNode(k); err != nil {
					t.Fatal(err)
				}
			}
			// Removals shift the tail of the entry down (CompactSlot).
			for _, h := range []uint64{2, uint64(deg / 2)} {
				if _, err := a.RemoveEdgeByHandle("s", fmt.Sprintf("d%d", ((int(h)-1)*7)%pool), h); err != nil {
					t.Fatal(err)
				}
			}
			src, _ := a.Mapper().Lookup("s")
			v := a.LoadEntryView(src)
			for i := 0; i < len(v.Neighbours); i += 3 { // label every third slot
				if _, err := a.SetEdgeLabelSlotsAt(src, v.Neighbours[i], []int{i}, uint32(i+1)); err != nil {
					t.Fatal(err)
				}
			}
			v = a.LoadEntryView(src)
			n := len(v.Neighbours)
			dsts := make([]string, 0, 1+pool)
			dsts = append(dsts, "absent")
			for d := range pool {
				dsts = append(dsts, fmt.Sprintf("d%d", d))
			}
			for _, k := range dsts {
				dst, ok := a.Mapper().Lookup(k)
				if !ok {
					t.Fatalf("no id for %s", k)
				}
				want := scanSlotsTo(v, dst)
				rec := &slotRec{}
				stopped, reads := a.slotsTo(src, dst, nil, rec)
				if stopped || !slices.Equal(rec.got, want) {
					t.Fatalf("%s: slotsTo visited %v (stopped %v), the scan finds %v", k, rec.got, stopped, want)
				}
				limit := n
				if n >= dstIndexMinDegree {
					limit = bits.Len(uint(n)) + len(want) + 1
				}
				if reads > limit || reads < 1 {
					t.Fatalf("%s: %d neighbour reads on %d slots with %d into the destination, want 1..%d",
						k, reads, n, len(want), limit)
				}
				if len(want) > 1 {
					rec = &slotRec{stopAt: 2}
					if stopped, _ := a.slotsTo(src, dst, nil, rec); !stopped || !slices.Equal(rec.got, want[:2]) {
						t.Fatalf("%s: a visitor stopping at 2 got %v (stopped %v), want %v", k, rec.got, stopped, want[:2])
					}
				}
			}
			e := loadEntry[float64](&a.shards[src&shardMask], uint64(src)>>shardBits)
			ix := e.idx.Load()
			if n < dstIndexMinDegree {
				if ix != nil && ix.dsts.Load() != nil {
					t.Fatalf("an entry of %d slots built a destination index", n)
				}
				return
			}
			first := ix.dsts.Load()
			if first == nil {
				t.Fatalf("an entry of %d slots has no cached destination index", n)
			}
			if _, _ = a.slotsTo(src, src, nil, &slotRec{}); ix.dsts.Load() != first {
				t.Fatal("a second lookup rebuilt the cached index")
			}
		})
	}
}

// TestSlotsTo_EmptyAndUnknown: a node with no entry, and a node id never
// interned, read nothing and visit nothing.
func TestSlotsTo_EmptyAndUnknown(t *testing.T) {
	t.Parallel()
	a := New[string, float64](Config{})
	if err := a.AddEdge("x", "y", 1); err != nil {
		t.Fatal(err)
	}
	y, _ := a.Mapper().Lookup("y")
	x, _ := a.Mapper().Lookup("x")
	for _, src := range []graph.NodeID{y, 1 << 40} {
		rec := &slotRec{}
		if stopped, reads := a.slotsTo(src, x, nil, rec); stopped || reads != 0 || len(rec.got) != 0 {
			t.Fatalf("slotsTo(%d) = %v, %d reads, %v; want nothing", src, stopped, reads, rec.got)
		}
	}
}
