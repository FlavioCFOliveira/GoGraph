package lpg

// edge_handle_slot_test.go — rmp #3137: a relationship's properties are the
// cells of its adjacency slot. The tests pin the handle-to-slot index
// (condition C6 of docs/design-edge-property-dedup-2026-11.md), sibling
// isolation across slot compaction, snapshot isolation, the per-pair view over
// per-relationship cells, and concurrent writers on one hub (no lost update).
//
// Layer: short.

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
)

// hubGraph returns a graph whose source "h" has degree n towards distinct
// targets d0..d(n-1), and the handles in slot order.
func hubGraph(t testing.TB, n int) (*Graph[string, float64], []uint64) {
	t.Helper()
	g := New[string, float64](adjlist.Config{})
	hs := make([]uint64, n)
	for i := range hs {
		h, err := g.AddEdgeH("h", fmt.Sprintf("d%d", i), 1)
		if err != nil {
			t.Fatal(err)
		}
		hs[i] = h
	}
	return g, hs
}

func hubBlock(t testing.TB, g *Graph[string, float64]) (*edgePropCols, adjlist.EntryView[float64]) {
	t.Helper()
	id, ok := g.adj.Mapper().Lookup("h")
	if !ok {
		t.Fatal("hub missing")
	}
	v := g.adj.LoadEntryView(id)
	return asEdgePropCols(v.Aux), v
}

// TestHandleSlotIndex_FindVerifies pins that the index answers every handle of
// the column it was built from, misses one it does not hold, and never names a
// wrong slot when it describes another column.
func TestHandleSlotIndex_FindVerifies(t *testing.T) {
	t.Parallel()
	hs := []uint64{9, 3, 0, 12, 7}
	x := buildHandleSlotIndex(hs)
	for i, h := range hs {
		if h == 0 {
			continue
		}
		if s, ok := x.find(hs, h); !ok || s != i {
			t.Errorf("find(%d) = %d, %v, want %d", h, s, ok, i)
		}
	}
	if _, ok := x.find(hs, 5); ok {
		t.Error("find of an absent handle reported a slot")
	}
	// The same index read against a column whose slots moved: a hit must be
	// verified, a stale entry must miss.
	moved := []uint64{3, 0, 12, 7, 9}
	for _, h := range []uint64{3, 7, 9, 12} {
		if s, ok := x.find(moved, h); ok && moved[s] != h {
			t.Errorf("stale index named slot %d for handle %d (holds %d)", s, h, moved[s])
		}
		if got := slotOfHandle(nil, moved, h); moved[got] != h {
			t.Errorf("slotOfHandle(%d) = %d", h, got)
		}
	}
}

// TestHandleSlotIndex_Lifecycle pins where the index lives and when it resets:
// built by the first lookup on an entry of at least handleIndexMinDegree slots,
// carried by a property write (the slots do not move), reset by an append and
// by a slot removal, and correct after each.
func TestHandleSlotIndex_Lifecycle(t *testing.T) {
	t.Parallel()
	n := handleIndexMinDegree * 2
	g, hs := hubGraph(t, n)
	for i, h := range hs {
		if err := g.SetEdgePropertyByHandle("h", fmt.Sprintf("d%d", i), h, "v", Int64Value(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := hubBlock(t, g)
	idx := b.hidx.Load()
	if idx == nil {
		t.Fatal("no index after by-handle writes on a hub of degree", n)
	}
	if err := g.SetEdgePropertyByHandle("h", "d5", hs[5], "w", Int64Value(1)); err != nil {
		t.Fatal(err)
	}
	if b2, _ := hubBlock(t, g); b2 == b || b2.hidx.Load() != idx {
		t.Fatal("a property write did not carry the index into the rebuilt block")
	}
	h, err := g.AddEdgeH("h", "extra", 1)
	if err != nil {
		t.Fatal(err)
	}
	if b3, _ := hubBlock(t, g); b3 != nil && b3.hidx.Load() != nil {
		t.Fatal("an append kept the index; its slots changed")
	}
	if _, err := g.RemoveEdgeByHandle("h", "d0", hs[0]); err != nil {
		t.Fatal(err)
	}
	if b4, _ := hubBlock(t, g); b4.hidx.Load() != nil {
		t.Fatal("a slot removal kept the index")
	}
	for i := 1; i < n; i++ {
		got, ok := g.EdgePropertyByHandle("h", fmt.Sprintf("d%d", i), hs[i], "v")
		if v, _ := got.Int64(); !ok || v != int64(i) {
			t.Fatalf("relationship %d v = %v (ok=%v), want %d", i, got, ok, i)
		}
	}
	if p := g.EdgePropertiesByHandle("h", "extra", h); len(p) != 0 {
		t.Fatalf("the appended relationship carries %v, want nothing", p)
	}
	if b5, _ := hubBlock(t, g); b5.hidx.Load() == nil {
		t.Fatal("the reads did not rebuild the index lazily")
	}
}

// TestSlotProps_SiblingIsolationAcrossCompaction pins R1/R2: parallel
// relationships carry their own values, a write reaches one only, and removing
// one keeps every survivor's own cells.
func TestSlotProps_SiblingIsolationAcrossCompaction(t *testing.T) {
	t.Parallel()
	g := New[string, float64](adjlist.Config{})
	var hs []uint64
	for i := 0; i < 4; i++ {
		h, err := g.AddEdgeH("a", "b", 1)
		if err != nil {
			t.Fatal(err)
		}
		hs = append(hs, h)
		if err := g.SetEdgePropertyByHandle("a", "b", h, "seq", Int64Value(int64(i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := g.SetEdgePropertyByHandle("a", "b", hs[2], "only2", BoolValue(true)); err != nil {
		t.Fatal(err)
	}
	if _, err := g.RemoveEdgeByHandle("a", "b", hs[1]); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{0, 2, 3} {
		p := g.EdgePropertiesByHandle("a", "b", hs[i])
		if v, _ := p["seq"].Int64(); v != int64(i) {
			t.Errorf("relationship %d seq = %v", i, p["seq"])
		}
		if _, has := p["only2"]; has != (i == 2) {
			t.Errorf("relationship %d only2 present = %v", i, has)
		}
	}
	if p := g.EdgePropertiesByHandle("a", "b", hs[1]); p != nil {
		t.Errorf("the removed relationship still reads %v", p)
	}
	// The per-pair view: the highest slot carrying a key wins.
	if v, ok := g.GetEdgeProperty("a", "b", "seq"); !ok || v != Int64Value(3) {
		t.Errorf("per-pair seq = %v (ok=%v), want 3 (the highest slot)", v, ok)
	}
	if v, ok := g.GetEdgeProperty("a", "b", "only2"); !ok || v != BoolValue(true) {
		t.Errorf("per-pair only2 = %v (ok=%v)", v, ok)
	}
	// A per-pair write lands on every relationship of the pair.
	if err := g.SetEdgeProperty("a", "b", "all", Int64Value(7)); err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{0, 2, 3} {
		if v, ok := g.EdgePropertyByHandle("a", "b", hs[i], "all"); !ok || v != Int64Value(7) {
			t.Errorf("relationship %d all = %v (ok=%v), want 7", i, v, ok)
		}
	}
}

// TestSlotProps_SnapshotIsolation pins R4: a reader pinned before a by-handle
// write keeps the old cell, a reader after sees the new one, and the cells of a
// relationship removed after the pin stay readable through it.
func TestSlotProps_SnapshotIsolation(t *testing.T) {
	g, srcID, dstID, h := slotGraph(t)
	if err := g.SetEdgePropertyByHandleID(srcID, dstID, h, "v", Int64Value(1)); err != nil {
		t.Fatal(err)
	}
	s := g.BeginRead()
	defer g.EndRead(s)
	if err := g.SetEdgePropertyByHandleID(srcID, dstID, h, "v", Int64Value(2)); err != nil {
		t.Fatal(err)
	}
	if _, err := g.RemoveEdgeByHandle("a", "b", h); err != nil {
		t.Fatal(err)
	}
	if v, ok := g.EdgePropertyByHandleIDAsOf(srcID, dstID, h, "v", s); !ok || v != Int64Value(1) {
		t.Errorf("pinned reader sees v = %v (ok=%v), want 1", v, ok)
	}
	if _, ok := g.EdgePropertyByHandle("a", "b", h, "v"); ok {
		t.Error("a present reader still sees the removed relationship")
	}
}

// TestSlotProps_ConcurrentWritersOneHub_NoLostUpdate is the concurrency gate of
// the task: goroutines write properties of DISTINCT relationships out of one
// hub. Each write rebuilds the hub's whole block, so a writer that located its
// slot or copied the block outside the source's claim and shard lock (condition
// C5) would publish a block missing a concurrent writer's cell: a lost update.
// Every write is retried on the source claim's refusal; at the end every
// relationship must carry every value its writer wrote. Run under -race.
func TestSlotProps_ConcurrentWritersOneHub_NoLostUpdate(t *testing.T) {
	const (
		writers = 8
		perW    = 6
		rounds  = 25
	)
	g, hs := hubGraph(t, writers*perW)
	srcID, _ := g.adj.Mapper().Lookup("h")
	dst := make([]graph.NodeID, len(hs))
	for i := range hs {
		dst[i], _ = g.adj.Mapper().Lookup(fmt.Sprintf("d%d", i))
	}
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				for j := 0; j < perW; j++ {
					i := w*perW + j
					for {
						err := g.SetEdgePropertyByHandleID(srcID, dst[i], hs[i], fmt.Sprintf("r%d", r), Int64Value(int64(i*1000+r)))
						if err == nil {
							break
						}
						if !errors.Is(err, ErrDirectWriteConflict) {
							errs <- err
							return
						}
					}
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	for i := range hs {
		p := g.EdgePropertiesByHandleID(srcID, dst[i], hs[i])
		if len(p) != rounds {
			t.Fatalf("relationship %d carries %d properties, want %d: a concurrent write was lost", i, len(p), rounds)
		}
		for r := 0; r < rounds; r++ {
			if v := p[fmt.Sprintf("r%d", r)]; v != Int64Value(int64(i*1000+r)) {
				t.Fatalf("relationship %d r%d = %v, want %d", i, r, v, i*1000+r)
			}
		}
	}
}
