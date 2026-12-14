package paged_test

// readview_topology_test.go — lpg.ReadView's topology reads on a paged graph
// read the store (task 3488). They used to read the in-memory skeleton, empty on
// a backed graph, so every one answered "nothing" silently: InNeighbours nil,
// HasEdge false, every node tombstoned.

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

func TestReadViewTopologyReadsTheStore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	pg, err := paged.OpenInMemory(ctx, paged.Config[int, int64]{Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec()},
		&paged.Options{PageCacheBytes: 4 << 20, Streams: 4})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := pg.Close(cctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()
	g := pg.LPG()
	ids := map[int]graph.NodeID{}
	var first uint64
	if err := pg.WriteImplicit(ctx, func(bw lpg.BackendWriter[int, int64]) error {
		for _, k := range []int{1, 2, 3, 4} {
			id, err := bw.MergeNode(ctx, k)
			if err != nil {
				return err
			}
			ids[k] = id
		}
		var err error
		if first, err = bw.CreateRel(ctx, ids[1], ids[2], 1, "R", nil); err != nil {
			return err
		}
		for _, e := range [][2]int{{1, 2}, {3, 2}, {2, 2}} {
			if _, err := bw.CreateRel(ctx, ids[e[0]], ids[e[1]], 1, "R", nil); err != nil {
				return err
			}
		}
		return bw.DeleteNode(ctx, ids[4])
	}); err != nil {
		t.Fatal(err)
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)
	// A relationship committed after the snapshot is invisible to it.
	if err := pg.WriteImplicit(ctx, func(bw lpg.BackendWriter[int, int64]) error {
		_, err := bw.CreateRel(ctx, ids[2], ids[1], 1, "R", nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	tx := g.BeginVersionedTx()
	defer g.EndVersionedTx(tx)
	for name, v := range map[string]*lpg.ReadView[int, int64]{"snapshot": g.ReadAt(snap), "transaction": g.WriterViewOf(tx)} {
		t.Run(name, func(t *testing.T) {
			in := v.InNeighbours(2)
			slices.Sort(in)
			if !slices.Equal(in, []int{1, 3}) {
				t.Errorf("InNeighbours(2) = %v, want [1 3]", in)
			}
			if !v.HasInNeighbour(2) {
				t.Error("HasInNeighbour(2) = false")
			}
			if v.HasInNeighbour(3) {
				t.Error("HasInNeighbour(3) = true")
			}
			if d := v.OutDegree(1); d != 2 {
				t.Errorf("OutDegree(1) = %d, want 2", d)
			}
			if !v.HasEdge(1, 2) || !v.HasEdgeByID(ids[3], ids[2]) {
				t.Error("an existing edge reads as absent")
			}
			if h, ok := v.FirstEdgeHandle(1, 2); !ok || h != first {
				t.Errorf("FirstEdgeHandle(1, 2) = %d, %v, want %d, true", h, ok, first)
			}
			if n, ok := v.OutDegreeBoundedByID(ids[1], 1); n != 1 || !ok {
				t.Errorf("OutDegreeBoundedByID(1, limit 1) = %d, %v, want 1, true", n, ok)
			}
			if !v.Exists(ids[1]) || v.IsTombstoned(ids[1]) || !v.LiveNodeFilter()(ids[3]) {
				t.Error("a live node reads as tombstoned")
			}
			if v.Exists(ids[4]) || !v.IsTombstoned(ids[4]) || v.LiveNodeFilter()(ids[4]) {
				t.Error("a deleted node reads as live")
			}
			if _, exact := v.LiveNodeCountExact(); exact {
				t.Error("LiveNodeCountExact claims an exact count it cannot read")
			}
			if name == "snapshot" && v.HasEdge(2, 1) {
				t.Error("the snapshot sees a relationship committed after it")
			}
		})
	}
}
