package search

import (
	"cmp"
	"context"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// arcsCSR builds a directed CSR over the nodes [0, n) holding exactly the
// given arcs, with every run ordered by destination, and fails t when the
// result is not well-formed.
func arcsCSR(t *testing.T, n int, arcs [][2]int) *csr.CSR[struct{}] {
	t.Helper()
	sorted := slices.Clone(arcs)
	slices.SortFunc(sorted, func(a, b [2]int) int {
		if c := cmp.Compare(a[0], b[0]); c != 0 {
			return c
		}
		return cmp.Compare(a[1], b[1])
	})
	vertices := make([]uint64, n+1)
	edges := make([]graph.NodeID, len(sorted))
	for i, a := range sorted {
		vertices[a[0]+1]++
		edges[i] = graph.NodeID(a[1])
	}
	for u := 0; u < n; u++ {
		vertices[u+1] += vertices[u]
	}
	c := csr.FromArrays[struct{}](vertices, edges, nil, uint64(n), uint64(len(sorted)))
	if err := c.Validate(); err != nil {
		t.Fatalf("arcsCSR(%d, %v): %v", n, arcs, err)
	}
	return c
}

// arcsStoreSource opens an in-memory paged store holding n nodes and one
// relationship per arc (arc endpoints are node indices in [0, n)), pins a
// snapshot and returns its source and the store id of each node index;
// the store and the snapshot are released with t. Store ids are assigned
// by the engine (from 1 in a fresh store), so callers map through ids.
func arcsStoreSource(t *testing.T, n int, arcs [][2]int) (storecsr.Source[int64], []uint64) {
	t.Helper()
	ctx := context.Background()
	g, err := paged.OpenInMemory(ctx, paged.Config[int, int64]{Codec: txn.NewIntCodec(), WeightCodec: txn.NewInt64WeightCodec()},
		&paged.Options{PageCacheBytes: 4 << 20})
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	ids := make([]uint64, n)
	err = g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		for k := range n {
			id, _, err := tx.CreateKeyedNode(ctx, k, nil, nil)
			if err != nil {
				return err
			}
			ids[k] = id
		}
		for i, a := range arcs {
			if _, err := tx.CreateRel(ctx, ids[a[0]], ids[a[1]], "R", int64(i+1), nil); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	s := g.BeginRead()
	t.Cleanup(func() { g.EndRead(s) })
	v := g.PagedView(s).(*paged.ReadView[int, int64])
	dec := txn.NewInt64WeightCodec()
	return storecsr.Source[int64]{
		Kernel:   g.Kernel(),
		Snapshot: v.PagedSnapshot(),
		Decode:   func(b []byte) (int64, error) { w, _, err := dec.Decode(b); return w, err },
	}, ids
}
