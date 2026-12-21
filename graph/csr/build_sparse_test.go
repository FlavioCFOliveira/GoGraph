package csr_test

// build_sparse_test.go — regression gate for rmp #3151: the CSR builders must
// produce exactly the same snapshot over a SPARSE node-id space (few live nodes,
// a highest id far above them, holes that were never born, dead nodes with
// ghost arcs) as an independent oracle that visits every id the way the
// pre-#3151 builders did. The #3151 builders skip ids without adjacency before
// the liveness predicate and fill the reverse offsets in place, so this file
// checks that neither shortcut changes a single offset, arc, weight or handle.

import (
	"fmt"
	"slices"
	"sort"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
)

// sparseKey names the i-th node of the sparse fixtures.
func sparseKey(i int) string { return fmt.Sprintf("n%03d", i) }

// raiseAllShards moves every mapper shard's high-water mark to at least next,
// so the next new key of every shard skips the indices in between: they become
// holes, exactly as a crash restart leaves the blocks a reservation never used
// (store/txn/idreserve.go, rmp #3137 comment 1670).
func raiseAllShards(m *graph.Mapper[string], next uint64) {
	for s := 0; s < graph.MapperShards; s++ {
		m.RestoreNext(s, next)
	}
}

// buildSparseGraph returns an adjacency list shaped like the crash-restart
// graphs of the former deterministic simulator (removed in rmp #3723): live nodes spread over three id bands separated by
// hole gaps, so MaxNodeID is 131*256 = 33,536 while few ids are populated,
// and a liveness filter that reports dead the nodes a tombstone-only removal
// would have left with their arcs (every ninth from 2). Edges are
// deterministic and include parallel arcs and self-loops, and some touch the
// dead nodes, so the builders must filter them. It is stated on the adjacency
// list directly: the in-memory engine whose tombstones produced this shape is
// gone (task 3532).
func buildSparseGraph(tb testing.TB, live int) (*adjlist.AdjList[string, float64], func(graph.NodeID) bool) {
	tb.Helper()
	a := adjlist.New[string, float64](adjlist.Config{})
	m := a.Mapper()
	addBand := func(from, to int) {
		for i := from; i < to; i++ {
			if err := a.AddNode(sparseKey(i)); err != nil {
				tb.Fatalf("AddNode %s: %v", sparseKey(i), err)
			}
		}
	}
	addBand(0, live/2)
	raiseAllShards(m, 60)
	addBand(live/2, live-live/8)
	raiseAllShards(m, 130)
	addBand(live-live/8, live)

	for i := 0; i < live; i++ {
		for _, d := range []int{1, 7, 31} {
			j := (i*13 + d) % live
			if err := a.AddEdge(sparseKey(i), sparseKey(j), float64(i*100+j)); err != nil {
				tb.Fatalf("AddEdge %d->%d: %v", i, j, err)
			}
		}
	}
	// A parallel arc and a self-loop, so runs with equal destinations exist.
	for _, e := range [][2]int{{3, 4}, {3, 4}, {5, 5}} {
		if err := a.AddEdge(sparseKey(e[0]), sparseKey(e[1]), 0.5); err != nil {
			tb.Fatalf("AddEdge %v: %v", e, err)
		}
	}
	dead := map[graph.NodeID]bool{}
	for i := 2; i < live; i += 9 {
		id, ok := m.Lookup(sparseKey(i))
		if !ok {
			tb.Fatalf("%s is not interned", sparseKey(i))
		}
		dead[id] = true
	}
	return a, func(id graph.NodeID) bool { return !dead[id] }
}

// entryFunc resolves one node's adjacency entry at the instant under test.
type entryFunc func(id graph.NodeID) (nb []graph.NodeID, ws []float64, h []uint64)

// oracleCSR is an independent re-statement of the builder contract: it visits
// EVERY id below MaxNodeID, calls live for each of them as the pre-#3151
// builders did, keeps an arc only when both endpoints are live, and orders each
// run with csr.OrderRuns. It returns the four arrays the builder must equal.
func oracleCSR(adj *adjlist.AdjList[string, float64], entry entryFunc, live func(graph.NodeID) bool) (
	verts []uint64, edges []graph.NodeID, weights []float64, handles []uint64,
) {
	maxID := uint64(adj.MaxNodeID())
	verts = make([]uint64, maxID+1)
	type arc struct {
		dst graph.NodeID
		w   float64
		h   uint64
	}
	var all []arc
	anyHandles := false
	for id := uint64(0); id < maxID; id++ {
		verts[id] = uint64(len(all))
		nb, ws, h := entry(graph.NodeID(id))
		// The filtered builders allocate the handle column only when a LIVE
		// source carries handles; the raw builder has no filter.
		if live != nil && !live(graph.NodeID(id)) {
			continue
		}
		if h != nil {
			anyHandles = true
		}
		for j, dst := range nb {
			if live != nil && !live(dst) {
				continue
			}
			a := arc{dst: dst}
			if ws != nil {
				a.w = ws[j]
			}
			if h != nil {
				a.h = h[j]
			}
			all = append(all, a)
		}
	}
	verts[maxID] = uint64(len(all))
	edges = make([]graph.NodeID, len(all))
	if !adj.Weightless() {
		weights = make([]float64, len(all))
	}
	if anyHandles {
		handles = make([]uint64, len(all))
	}
	for i, a := range all {
		edges[i] = a.dst
		if weights != nil {
			weights[i] = a.w
		}
		if handles != nil {
			handles[i] = a.h
		}
	}
	csr.OrderRuns(verts, edges, weights, handles)
	return verts, edges, weights, handles
}

// oracleReverse transposes a CSR's arrays independently of BuildReverse: arcs
// are listed in forward order and stably sorted by destination, which is the
// reverse layout (runs keyed by destination, ordered by source, then by forward
// position).
func oracleReverse(fwd *csr.CSR[float64]) (verts []uint64, edges []graph.NodeID, weights []float64, handles []uint64) {
	fv, fe, fw, fh := fwd.VerticesSlice(), fwd.EdgesSlice(), fwd.WeightsSlice(), fwd.HandlesSlice()
	type rarc struct {
		dst, src graph.NodeID
		k        uint64
	}
	var all []rarc
	for u := 0; u+1 < len(fv); u++ {
		for k := fv[u]; k < fv[u+1]; k++ {
			all = append(all, rarc{dst: fe[k], src: graph.NodeID(u), k: k})
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].dst < all[j].dst })
	maxID := len(fv) - 1
	verts = make([]uint64, maxID+1)
	edges = make([]graph.NodeID, len(all))
	if fw != nil {
		weights = make([]float64, len(all))
	}
	if fh != nil {
		handles = make([]uint64, len(all))
	}
	for i, a := range all {
		verts[a.dst+1]++
		edges[i] = a.src
		if weights != nil {
			weights[i] = fw[a.k]
		}
		if handles != nil {
			handles[i] = fh[a.k]
		}
	}
	for i := 1; i <= maxID; i++ {
		verts[i] += verts[i-1]
	}
	return verts, edges, weights, handles
}

// assertArrays fails tb unless c's four arrays equal the expected ones exactly
// (nil and empty are distinguished for the optional columns).
func assertArrays(tb testing.TB, what string, c *csr.CSR[float64],
	verts []uint64, edges []graph.NodeID, weights []float64, handles []uint64,
) {
	tb.Helper()
	if !slices.Equal(c.VerticesSlice(), verts) {
		tb.Errorf("%s: vertices differ from the oracle (len %d vs %d)", what, len(c.VerticesSlice()), len(verts))
	}
	if !slices.Equal(c.EdgesSlice(), edges) {
		tb.Errorf("%s: edges differ from the oracle: got %v want %v", what, c.EdgesSlice(), edges)
	}
	if (c.WeightsSlice() == nil) != (weights == nil) || !slices.Equal(c.WeightsSlice(), weights) {
		tb.Errorf("%s: weights differ from the oracle", what)
	}
	if (c.HandlesSlice() == nil) != (handles == nil) || !slices.Equal(c.HandlesSlice(), handles) {
		tb.Errorf("%s: handles differ from the oracle", what)
	}
	if c.Size() != uint64(len(edges)) {
		tb.Errorf("%s: Size = %d, want %d", what, c.Size(), len(edges))
	}
}

// TestBuild_SparseIDSpace_MatchesOracle_3151 checks the live and raw builders
// over a sparse id space against the oracle. The snapshot (AsOf) case read the
// versioned adjacency entries the deleted in-memory engine kept; it retired
// with that engine (task 3532).
func TestBuild_SparseIDSpace_MatchesOracle_3151(t *testing.T) {
	t.Parallel()
	const live = 80
	adj, liveFn := buildSparseGraph(t, live)
	if got, want := uint64(adj.MaxNodeID()), uint64(131*256); got != want {
		t.Fatalf("MaxNodeID = %d, want %d: the fixture is not sparse as intended", got, want)
	}
	presentEntry := func(id graph.NodeID) ([]graph.NodeID, []float64, []uint64) { return adj.LoadEntryH(id) }

	t.Run("Live", func(t *testing.T) {
		got := csr.BuildFromAdjListLive(adj, liveFn)
		v, e, w, h := oracleCSR(adj, presentEntry, liveFn)
		assertArrays(t, "Live", got, v, e, w, h)
		rv, re, rw, rh := oracleReverse(got)
		assertArrays(t, "Live reverse", got.BuildReverse(), rv, re, rw, rh)
	})

	t.Run("Raw", func(t *testing.T) {
		got := csr.BuildFromAdjList(adj)
		v, e, w, h := oracleCSR(adj, presentEntry, nil)
		assertArrays(t, "Raw", got, v, e, w, h)
		rv, re, rw, rh := oracleReverse(got)
		assertArrays(t, "Raw reverse", got.BuildReverse(), rv, re, rw, rh)
	})
}

// BenchmarkBuild_SparseIDSpace_3151 measures the live, raw and reverse builds
// on the former simulator's crash-restart shape: 80 interned nodes, MaxNodeID
// 33,536. Run it with GOGRAPH_FSYNC_LATENCY=off; it performs no I/O.
func BenchmarkBuild_SparseIDSpace_3151(b *testing.B) {
	adj, liveFn := buildSparseGraph(b, 80)

	b.Run("Live", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = csr.BuildFromAdjListLive(adj, liveFn)
		}
	})
	b.Run("Raw", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = csr.BuildFromAdjList(adj)
		}
	})
	fwd := csr.BuildFromAdjList(adj)
	b.Run("Reverse", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = fwd.BuildReverse()
		}
	})
}

// TestBuildReverse_DestinationEqualToMaxIDPanics_3151 keeps BuildReverse
// fail-stop on a malformed hand-assembled CSR: a destination equal to MaxNodeID
// must panic rather than produce a silently wrong reverse snapshot (the
// in-place offsets of rmp #3151 would otherwise absorb its count).
func TestBuildReverse_DestinationEqualToMaxIDPanics_3151(t *testing.T) {
	t.Parallel()
	// Two source ids (MaxNodeID 2); node 0 has one arc to id 2 == MaxNodeID.
	c := csr.FromArrays([]uint64{0, 1, 1}, []graph.NodeID{2}, []float64{1}, 2, 1)
	if err := c.Validate(); err == nil {
		t.Fatal("Validate accepted the malformed fixture: it does not exercise the out-of-range path")
	}
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("BuildReverse did not panic on a destination equal to MaxNodeID")
		}
		if msg, _ := r.(string); msg != "csr: BuildReverse: edge destination out of range" {
			t.Fatalf("BuildReverse panicked with %v, want the out-of-range message", r)
		}
	}()
	_ = c.BuildReverse()
}
