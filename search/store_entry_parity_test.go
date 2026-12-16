package search_test

// store_entry_parity_test.go — parity of the store-backed whole-graph (class
// B and C) entry points with their *csr.CSR algorithms (sprint 382 task 3485;
// implementation tasks 3460 storecsr and 3467 storeproj).
//
// The reference CSR is built from the fixture's model, never from the store:
// storecsr.Build must reproduce it array for array, and every <Algo>Store
// entry point must return exactly what its algorithm returns over the
// reference projected the way the entry point documents (outgoing, incoming
// or undirected). Components and strongly connected components are also
// compared, as partitions, with an order-independent truth (union-find over
// the model; Tarjan over the kernel-order CSR), and store APSP distances with
// DijkstraSource over a CursorSource.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
)

// checkProjection proves that storecsr.Build reproduces the model's CSR
// exactly — offsets, destinations, weights, relationship-id handles, node
// count and id range — and charges nothing after Release.
func checkProjection(t parityTB, f *parityFixture, weighted bool, types []uint32) {
	t.Helper()
	acct := parityAccount(t, 0)
	got, err := storecsr.Build(context.Background(), f.storeSource(weighted), storecsr.Filter{Types: types}, acct)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	want := f.canonicalCSR(t, weighted, types)
	defer want.Release()
	assertSameCSR(t, got, want)
	got.Release()
	if u := acct.Used(); u != 0 {
		t.Fatalf("Used after Release = %d", u)
	}
}

func assertSameCSR(t parityTB, got, want *csr.CSR[int64]) {
	t.Helper()
	switch {
	case !slices.Equal(got.VerticesSlice(), want.VerticesSlice()):
		t.Fatalf("offsets\n got %v\nwant %v", got.VerticesSlice(), want.VerticesSlice())
	case !slices.Equal(got.EdgesSlice(), want.EdgesSlice()):
		t.Fatalf("destinations\n got %v\nwant %v", got.EdgesSlice(), want.EdgesSlice())
	case !slices.Equal(got.WeightsSlice(), want.WeightsSlice()) || (got.WeightsSlice() == nil) != (want.WeightsSlice() == nil):
		t.Fatalf("weights\n got %v\nwant %v", got.WeightsSlice(), want.WeightsSlice())
	case !slices.Equal(got.HandlesSlice(), want.HandlesSlice()):
		t.Fatalf("handles\n got %v\nwant %v", got.HandlesSlice(), want.HandlesSlice())
	case got.Order() != want.Order() || got.MaxNodeID() != want.MaxNodeID():
		t.Fatalf("Order/MaxNodeID = %d/%d, want %d/%d", got.Order(), got.MaxNodeID(), want.Order(), want.MaxNodeID())
	}
}

// storeEntry is one store-backed entry point and the CSR computation it must
// equal.
type storeEntry struct {
	name  string
	store func(ctx context.Context, src storecsr.Source[int64], filter storecsr.Filter, a *memtrack.Account) (any, error)
	ref   func(ctx context.Context, out, in, und *csr.CSR[int64]) (any, error)
}

// storeEntries lists the entry points under test, root being the Prim root.
func storeEntries(root graph.NodeID) []storeEntry {
	pr := centrality.PageRankOptions{Damping: 0.85, MaxIterations: 50, Tolerance: 1e-12}
	return []storeEntry{
		{
			name: "WCCStore",
			store: func(ctx context.Context, src storecsr.Source[int64], f storecsr.Filter, a *memtrack.Account) (any, error) {
				c, k, err := search.WCCStore(ctx, src, f, a)
				return []any{c, k}, err
			},
			ref: func(ctx context.Context, out, _, _ *csr.CSR[int64]) (any, error) {
				c, k, err := search.WCCCtx(ctx, out)
				return []any{c, k}, err
			},
		},
		{
			name: "TarjanSCCStore",
			store: func(ctx context.Context, src storecsr.Source[int64], f storecsr.Filter, a *memtrack.Account) (any, error) {
				return search.TarjanSCCStore(ctx, src, f, a)
			},
			ref: func(ctx context.Context, out, _, _ *csr.CSR[int64]) (any, error) {
				return search.TarjanSCCCtx(ctx, out)
			},
		},
		{
			name: "KCoreStore",
			store: func(ctx context.Context, src storecsr.Source[int64], f storecsr.Filter, a *memtrack.Account) (any, error) {
				return search.KCoreStore(ctx, src, f, a)
			},
			ref: func(ctx context.Context, _, _, und *csr.CSR[int64]) (any, error) { return search.KCoreCtx(ctx, und) },
		},
		{
			name: "CountTrianglesStore",
			store: func(ctx context.Context, src storecsr.Source[int64], f storecsr.Filter, a *memtrack.Account) (any, error) {
				n, per, err := search.CountTrianglesStore(ctx, src, f, a)
				return []any{n, per}, err
			},
			ref: func(ctx context.Context, _, _, und *csr.CSR[int64]) (any, error) {
				n, per, err := search.CountTrianglesCtx(ctx, und)
				return []any{n, per}, err
			},
		},
		{
			name: "TopologicalSortStore",
			store: func(ctx context.Context, src storecsr.Source[int64], f storecsr.Filter, a *memtrack.Account) (any, error) {
				return search.TopologicalSortStore(ctx, src, f, a)
			},
			ref: func(ctx context.Context, out, _, _ *csr.CSR[int64]) (any, error) {
				return search.TopologicalSortCtx(ctx, out)
			},
		},
		{
			name: "DijkstraAPSPStore",
			store: func(ctx context.Context, src storecsr.Source[int64], f storecsr.Filter, a *memtrack.Account) (any, error) {
				return apspMatrix(search.DijkstraAPSPStore(ctx, src, f, a))
			},
			ref: func(ctx context.Context, out, _, _ *csr.CSR[int64]) (any, error) {
				return apspMatrix(search.DijkstraAPSPCtx(ctx, out))
			},
		},
		{
			name: "JohnsonAPSPStore",
			store: func(ctx context.Context, src storecsr.Source[int64], f storecsr.Filter, a *memtrack.Account) (any, error) {
				return apspMatrix(search.JohnsonAPSPStore(ctx, src, f, a))
			},
			ref: func(ctx context.Context, out, _, _ *csr.CSR[int64]) (any, error) {
				return apspMatrix(search.JohnsonAPSPCtx(ctx, out))
			},
		},
		{
			name: "PrimMSTStore",
			store: func(ctx context.Context, src storecsr.Source[int64], f storecsr.Filter, a *memtrack.Account) (any, error) {
				p, found, w, err := search.PrimMSTStore(ctx, src, f, a, root)
				return []any{p, found, w}, err
			},
			ref: func(ctx context.Context, _, _, und *csr.CSR[int64]) (any, error) {
				p, found, w, err := search.PrimMSTCtx(ctx, und, root)
				return []any{p, found, w}, err
			},
		},
		{
			name: "DiameterStore",
			store: func(ctx context.Context, src storecsr.Source[int64], f storecsr.Filter, a *memtrack.Account) (any, error) {
				lo, hi, exact, err := search.DiameterStore(ctx, src, f, a)
				return []any{lo, hi, exact}, err
			},
			ref: func(ctx context.Context, _, _, und *csr.CSR[int64]) (any, error) {
				lo, hi, exact, err := search.DiameterCtx(ctx, und)
				return []any{lo, hi, exact}, err
			},
		},
		{
			name: "centrality.ClosenessStore(incoming)",
			store: func(ctx context.Context, src storecsr.Source[int64], f storecsr.Filter, a *memtrack.Account) (any, error) {
				return floatBits(centrality.ClosenessStore(ctx, src, f, search.ProjectIncoming, a))
			},
			ref: func(ctx context.Context, _, in, _ *csr.CSR[int64]) (any, error) {
				return floatBits(centrality.ClosenessCtx(ctx, in))
			},
		},
		{
			name: "centrality.BetweennessStore(undirected)",
			store: func(ctx context.Context, src storecsr.Source[int64], f storecsr.Filter, a *memtrack.Account) (any, error) {
				return floatBits(centrality.BetweennessStore(ctx, src, f, search.ProjectUndirected, a))
			},
			ref: func(ctx context.Context, _, _, und *csr.CSR[int64]) (any, error) {
				return floatBits(centrality.BetweennessCtx(ctx, und))
			},
		},
		{
			name: "centrality.PageRankStore",
			store: func(ctx context.Context, src storecsr.Source[int64], f storecsr.Filter, a *memtrack.Account) (any, error) {
				r, it, err := centrality.PageRankStore(ctx, src, f, a, pr)
				bits, _ := floatBits(r, nil)
				return []any{bits, it}, err
			},
			ref: func(ctx context.Context, out, _, _ *csr.CSR[int64]) (any, error) {
				r, it, err := centrality.PageRankCtx(ctx, out, pr)
				bits, _ := floatBits(r, nil)
				return []any{bits, it}, err
			},
		},
	}
}

// checkStoreEntries proves that every store-backed entry point listed in
// storeEntries returns exactly its CSR algorithm's result over the model
// reference projected as the entry point documents, error included, and
// leaves its account at zero; then checkComponents.
func checkStoreEntries(t *testing.T, pc parityCase) {
	t.Helper()
	ctx := context.Background()
	out := pc.f.canonicalCSR(t, true, pc.types)
	defer out.Release()
	in, und := out.BuildReverse(), out.BuildSymmetric()
	src, filter := pc.f.storeSource(true), storecsr.Filter{Types: pc.types}
	for _, e := range storeEntries(pc.f.probeNodes()[0]) {
		if pc.f.spec.dense > 0 {
			// O(V²) or O(V·E) work over the 400-node stars: covered by the
			// other fixtures; the stars keep the near-linear entries.
			switch e.name {
			case "DijkstraAPSPStore", "JohnsonAPSPStore", "centrality.BetweennessStore(undirected)", "centrality.ClosenessStore(incoming)":
				continue
			}
		}
		acct := parityAccount(t, 0)
		got, gotErr := e.store(ctx, src, filter, acct)
		want, wantErr := e.ref(ctx, out, in, und)
		if !sameErr(gotErr, wantErr) {
			t.Fatalf("%s: error %v, CSR algorithm %v", e.name, gotErr, wantErr)
		}
		if gotErr == nil && !reflect.DeepEqual(got, want) {
			t.Fatalf("%s:\n got %v\nwant %v", e.name, got, want)
		}
		if u := acct.Used(); u != 0 {
			t.Fatalf("%s: Used after return = %d", e.name, u)
		}
	}
	checkComponents(t, pc, src, filter)
}

// checkComponents compares the store's weakly connected components with
// union-find over the model, its SCCs with Tarjan over the kernel-order CSR
// (both as partitions of the live nodes), and its APSP distances with
// DijkstraSource over a CursorSource.
func checkComponents(t *testing.T, pc parityCase, src storecsr.Source[int64], filter storecsr.Filter) {
	t.Helper()
	ctx := context.Background()
	f := pc.f
	arcs := f.selected(pc.types)

	parent := make(map[graph.NodeID]graph.NodeID, len(f.nodes))
	var find func(graph.NodeID) graph.NodeID
	find = func(x graph.NodeID) graph.NodeID {
		if parent[x] != x {
			parent[x] = find(parent[x])
		}
		return parent[x]
	}
	for _, n := range f.nodes {
		parent[n] = n
	}
	for _, a := range arcs {
		parent[find(a.from)] = find(a.to)
	}
	// WCC labels a node with no incident arc -1 (a ghost slot); the
	// partition is compared over the nodes with one.
	incident := make(map[graph.NodeID]bool, len(f.nodes))
	for _, a := range arcs {
		incident[a.from], incident[a.to] = true, true
	}
	var truth []int
	for _, n := range f.nodes {
		if incident[n] {
			truth = append(truth, int(find(n)))
		}
	}

	comp, _, err := search.WCCStore(ctx, src, filter, parityAccount(t, 0))
	if err != nil {
		t.Fatalf("WCCStore: %v", err)
	}
	par, _, err := search.WCCParallelStore(ctx, src, filter, parityAccount(t, 0), 4)
	if err != nil {
		t.Fatalf("WCCParallelStore: %v", err)
	}
	labels := func(c []int) []int {
		var out []int
		for _, n := range f.nodes {
			switch {
			case incident[n]:
				out = append(out, c[n])
			case c[n] != -1:
				t.Fatalf("WCC labels node %d, which has no incident arc, %d; want -1", n, c[n])
			}
		}
		return out
	}
	if !samePartition(labels(comp), truth) || !samePartition(labels(par), truth) {
		t.Fatalf("WCC partition differs from union-find over the model")
	}

	sccs, err := search.TarjanSCCStore(ctx, src, filter, parityAccount(t, 0))
	if err != nil {
		t.Fatalf("TarjanSCCStore: %v", err)
	}
	kc, _ := f.kernelCSR(false, pc.types)
	kSCCs, err := search.TarjanSCCCtx(ctx, kc)
	if err != nil {
		t.Fatalf("TarjanSCCCtx: %v", err)
	}
	if !slices.Equal(canonicalSets(sccs, f.nodes), canonicalSets(kSCCs, f.nodes)) {
		t.Fatalf("SCC partition differs from Tarjan over the kernel-order CSR")
	}

	if f.spec.minW < 0 || len(f.nodes) > 100 {
		return
	}
	apsp, err := search.DijkstraAPSPStore(ctx, src, filter, parityAccount(t, 0))
	if err != nil {
		t.Fatalf("DijkstraAPSPStore: %v", err)
	}
	cur := f.cursorSource(t, true, pc.types)
	for _, from := range f.probeNodes() {
		d, err := search.DijkstraSource(ctx, cur, from, parityAccount(t, 0))
		if err != nil {
			t.Fatalf("DijkstraSource(%d): %v", from, err)
		}
		for _, to := range f.nodes {
			dg, okg := d.Distance(to)
			da, oka := apsp.At(from, to)
			if dg != da || okg != oka {
				t.Fatalf("distance %d→%d: cursor (%d,%t), store APSP (%d,%t)", from, to, dg, okg, da, oka)
			}
		}
		d.Release()
	}
}

// samePartition reports whether two labellings of the same elements induce
// the same partition.
func samePartition(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	ab, ba := make(map[int]int), make(map[int]int)
	for i := range a {
		if x, ok := ab[a[i]]; ok && x != b[i] {
			return false
		}
		if y, ok := ba[b[i]]; ok && y != a[i] {
			return false
		}
		ab[a[i]], ba[b[i]] = b[i], a[i]
	}
	return true
}

// canonicalSets returns the sets restricted to live (sorted members, sets
// sorted by first member), as strings for comparison.
func canonicalSets(sets [][]graph.NodeID, live []graph.NodeID) []string {
	var out []string
	for _, s := range sets {
		var m []graph.NodeID
		for _, n := range s {
			if _, ok := slices.BinarySearch(live, n); ok {
				m = append(m, n)
			}
		}
		if len(m) == 0 {
			continue
		}
		slices.Sort(m)
		out = append(out, fmt.Sprint(m))
	}
	slices.Sort(out)
	return out
}

// apspMatrix flattens an APSP result into comparable rows.
func apspMatrix(a *search.APSP[int64], err error) (any, error) {
	if err != nil {
		return nil, err
	}
	n := graph.NodeID(a.N())
	rows := make([][]int64, n)
	for i := range n {
		rows[i] = make([]int64, n)
		for j := range n {
			d, ok := a.At(i, j)
			if !ok {
				d = math.MinInt64 // unreachable
			}
			rows[i][j] = d
		}
	}
	return rows, nil
}

// floatBits maps scores to their bit patterns, so that NaN compares equal to
// itself and -0 differs from +0.
func floatBits(v []float64, err error) ([]uint64, error) {
	if err != nil {
		return nil, err
	}
	out := make([]uint64, len(v))
	for i, x := range v {
		out[i] = math.Float64bits(x)
	}
	return out, nil
}

// TestStoreEntryParityNilAndRefused proves the shared run's budget contract
// over a fixture store for one entry point of each projection: nil account →
// ErrNoBudget; an account below the projection → ErrPoolExhausted with
// nothing left charged.
func TestStoreEntryParityNilAndRefused(t *testing.T) {
	ctx := context.Background()
	f := newParityFixture(t, &paritySpecs()[0], weightModes[1])
	src := f.storeSource(true)
	for _, e := range storeEntries(f.probeNodes()[0]) {
		t.Run(e.name, func(t *testing.T) {
			if _, err := e.store(ctx, src, storecsr.Filter{}, nil); !errors.Is(err, search.ErrNoBudget) {
				t.Fatalf("nil account: %v", err)
			}
			a := parityAccount(t, 256)
			if _, err := e.store(ctx, src, storecsr.Filter{}, a); !errors.Is(err, memtrack.ErrPoolExhausted) || a.Used() != 0 {
				t.Fatalf("256-byte account: %v, Used %d", err, a.Used())
			}
		})
	}
}
