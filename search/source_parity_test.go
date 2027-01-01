package search_test

// source_parity_test.go — cursor-versus-CSR parity of the class-A (frontier-
// local) algorithms (sprint 382 task 3485; implementation task 3461, its
// FINDING 4799 and DECISION 4765).
//
// Two comparisons per algorithm, fixture, weight mode and type filter:
//
//   - exact: the *Source entry point over a CursorSource (and over a
//     CSRSource of the same CSR) returns exactly what the *csr.CSR entry point
//     returns over the kernel-order reference CSR — visit order, depths,
//     paths, tie-breaks, k-shortest lists and push-PageRank values bit for
//     bit. The reference is built from the fixture's model, never from the
//     store, so this also proves the kernel traversal's arcs and their order.
//   - order-independent: against the CSR-order reference (the order
//     storecsr.Build produces) the outputs FINDING 4799 says must agree
//     whatever the arc order — reached sets, BFS depths, distances, path
//     costs, k-shortest cost lists — do, and push PageRank agrees within its
//     residual bound.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
)

// visit is one BFS/DFS callback invocation.
type visit struct {
	node  graph.NodeID
	depth int
}

// parityCase is one combination a parity test runs.
type parityCase struct {
	name     string
	f        *parityFixture
	weighted bool
	types    []uint32
}

// parityCases loads every fixture of specs in every weight mode and returns
// the cases: unweighted and weighted, every type and (for fixtures with
// several types) the first type only.
func parityCases(t *testing.T, specs []paritySpec, weightedOnly bool) []parityCase {
	t.Helper()
	var out []parityCase
	for i := range specs {
		spec := &specs[i]
		for _, wm := range weightModes {
			f := newParityFixture(t, spec, wm)
			sels := [][]int{nil}
			if spec.types > 1 {
				sels = append(sels, []int{0})
			}
			for _, weighted := range []bool{false, true} {
				if weightedOnly && !weighted {
					continue
				}
				for _, sel := range sels {
					out = append(out, parityCase{
						name:     fmt.Sprintf("%s/%s/weighted=%t/types=%v", spec.name, wm.name, weighted, sel),
						f:        f,
						weighted: weighted,
						types:    f.types(sel),
					})
				}
			}
		}
	}
	return out
}

// checkArcs compares a CursorSource over f with the model: every node's
// out-arcs and in-arcs in kernel order, existence through Has.
func checkArcs(t parityTB, f *parityFixture, weighted bool, types []uint32) {
	t.Helper()
	ctx := context.Background()
	s := f.cursorSource(t, weighted, types)
	arcs := f.selected(types)
	want := map[bool][]parityArc{false: kernelOut(arcs), true: kernelIn(arcs)}
	for _, in := range []bool{false, true} {
		byNode := make(map[graph.NodeID][]search.Arc[int64])
		for _, a := range want[in] {
			w := a.w
			if !weighted {
				w = 0
			}
			byNode[a.from] = append(byNode[a.from], search.Arc[int64]{To: a.to, Weight: w, Rel: a.rel})
		}
		for _, n := range append(slices.Clone(f.nodes), f.maxID, f.maxID+7) {
			seq := s.Out(ctx, n)
			if in {
				seq = s.In(ctx, n)
			}
			got := slices.Collect(seq)
			if err := s.Err(); err != nil {
				t.Fatalf("node %d in=%t: Err %v", n, in, err)
			}
			if !slices.Equal(got, byNode[n]) {
				t.Fatalf("node %d in=%t:\n got %v\nwant %v", n, in, got, byNode[n])
			}
		}
	}
	for _, n := range f.nodes {
		if ok, err := s.Has(ctx, n); err != nil || !ok {
			t.Fatalf("Has(%d) = %t, %v", n, ok, err)
		}
	}
	for _, n := range []graph.NodeID{f.maxID, f.maxID + 7} {
		if ok, err := s.Has(ctx, n); err != nil || ok {
			t.Fatalf("Has(%d) = %t, %v; want false", n, ok, err)
		}
	}
}

// TestCSRSourceArcs proves that a CSRSource yields the runs of its CSRs in
// CSR order, and that In without a reverse ends with ErrNoReverse.
func TestCSRSourceArcs(t *testing.T) {
	ctx := context.Background()
	f := newParityFixture(t, &paritySpecs()[0], weightModes[0])
	fwd, rev := f.kernelCSR(true, nil)
	s := search.NewCSRSource(fwd, rev)
	for _, n := range f.nodes {
		var want []search.Arc[int64]
		for nb, w := range fwd.NeighboursByID(n) {
			want = append(want, search.Arc[int64]{To: nb, Weight: w})
		}
		if got := slices.Collect(s.Out(ctx, n)); !slices.Equal(got, want) || s.Err() != nil {
			t.Fatalf("Out(%d) = %v, %v; want %v", n, got, s.Err(), want)
		}
		want = want[:0]
		for nb, w := range rev.NeighboursByID(n) {
			want = append(want, search.Arc[int64]{To: nb, Weight: w})
		}
		if got := slices.Collect(s.In(ctx, n)); !slices.Equal(got, want) || s.Err() != nil {
			t.Fatalf("In(%d) = %v, %v; want %v", n, got, s.Err(), want)
		}
	}
	noRev := search.NewCSRSource(fwd, nil)
	if got := slices.Collect(noRev.In(ctx, f.nodes[0])); len(got) != 0 || !errors.Is(noRev.Err(), search.ErrNoReverse) {
		t.Fatalf("In without reverse = %v, %v; want ErrNoReverse", got, noRev.Err())
	}
}

// TestSourceParity loads every fixture once per weight mode and, for every
// weighting and type filter, proves:
//
//   - arcs: a CursorSource yields, for every node and both directions,
//     exactly the model's live relationships in the kernel's documented order,
//     with their weights and ids — self-loops once per direction, parallel
//     relationships each, deleted ones never, dense adjacencies like sparse
//     ones — and Has answers existence;
//   - projection: storecsr.Build reproduces the model's CSR array for array;
//   - classA (non-negative fixtures): every class-A *Source entry point
//     (BFS, DFS, BiBFS, Dijkstra, BellmanFord, BidirectionalDijkstra, AStar,
//     Yen, KShortestPathsLoopless, push PPR) over a CursorSource and over a
//     CSRSource equals its *csr.CSR entry point over the kernel-order CSR
//     exactly, and BFSDirectionOpt, SSSP and Eppstein over the CSR-order CSR
//     order-independently;
//   - storeEntries (weighted): the class-B/C <Algo>Store entry points equal
//     their CSR algorithms, and components, SCCs and distances agree with
//     order-independent truths.
func TestSourceParity(t *testing.T) {
	symmetricRuns := 0
	for _, pc := range parityCases(t, append(paritySpecs(), signedSpecs()...), false) {
		t.Run(pc.name, func(t *testing.T) {
			t.Run("arcs", func(t *testing.T) { checkArcs(t, pc.f, pc.weighted, pc.types) })
			t.Run("projection", func(t *testing.T) { checkProjection(t, pc.f, pc.weighted, pc.types) })
			if pc.f.spec.minW >= 0 {
				t.Run("classA", func(t *testing.T) {
					kc, krev := pc.f.kernelCSR(pc.weighted, pc.types)
					canon := pc.f.canonicalCSR(t, pc.weighted, pc.types)
					defer canon.Release()
					symmetricRuns += checkClassA(t, pc.f.cursorSource(t, pc.weighted, pc.types), kc, krev, canon, pc.f.probeNodes(), pc.f.nodes)
					symmetricRuns += checkClassA(t, search.NewCSRSource(kc, krev), kc, krev, canon, pc.f.probeNodes(), pc.f.nodes)
				})
			}
			if pc.weighted {
				t.Run("storeEntries", func(t *testing.T) { checkStoreEntries(t, pc) })
			}
		})
	}
	if symmetricRuns == 0 && !t.Failed() {
		t.Error("no symmetric fixture: BFSDirectionOpt was never compared")
	}
}

// checkClassA runs every class-A comparison for source s against the
// kernel-order CSR (kc, krev: exact) and the CSR-order CSR (canon:
// order-independent), from and between probes; nodes are every node id.
//
// It returns the number of BFSDirectionOpt comparisons made (symmetric
// fixtures only).
func checkClassA(t parityTB, s search.AdjacencySource[int64], kc, krev, canon *csr.CSR[int64], probes, nodes []graph.NodeID) (symmetricRuns int) {
	t.Helper()
	ctx := context.Background()
	acct := parityAccount(t, 0)
	defer func() {
		if u := acct.Used(); u != 0 {
			t.Errorf("account Used after the run = %d, want 0", u)
		}
	}()
	collect := func(run func(func(graph.NodeID, int) bool) error) []visit {
		var out []visit
		if err := run(func(n graph.NodeID, d int) bool { out = append(out, visit{n, d}); return true }); err != nil {
			t.Fatalf("traversal: %v", err)
		}
		return out
	}
	for _, src := range probes {
		// BFS: exact sequence; depths equal BFS and BFSDirectionOpt over canon.
		gotBFS := collect(func(v func(graph.NodeID, int) bool) error { return search.BFSSource(ctx, s, src, acct, v) })
		wantBFS := collect(func(v func(graph.NodeID, int) bool) error { return search.BFSCtx(ctx, kc, src, v) })
		if !slices.Equal(gotBFS, wantBFS) {
			t.Fatalf("BFS from %d:\n got %v\nwant %v", src, gotBFS, wantBFS)
		}
		depths := depthMap(gotBFS)
		if m := depthMap(collect(func(v func(graph.NodeID, int) bool) error { return search.BFSCtx(ctx, canon, src, v) })); !maps.Equal(depths, m) {
			t.Fatalf("BFS depths from %d differ from CSR order: %v vs %v", src, depths, m)
		}
		// BFSDirectionOpt expects a symmetric CSR (its bottom-up step reads
		// out-arcs as in-arcs) and has no source entry point (DECISION 4765:
		// BFSSource serves it); over a symmetric store the two agree.
		if canon.IsSymmetric() {
			if m := depthMap(collect(func(v func(graph.NodeID, int) bool) error { return search.BFSDirectionOptCtx(ctx, canon, src, v) })); !maps.Equal(depths, m) {
				t.Fatalf("BFS depths from %d differ from BFSDirectionOpt: %v vs %v", src, depths, m)
			}
			symmetricRuns++
		}

		// DFS: exact sequence; reached set equal over canon.
		gotDFS := collect(func(v func(graph.NodeID, int) bool) error { return search.DFSSource(ctx, s, src, acct, v) })
		wantDFS := collect(func(v func(graph.NodeID, int) bool) error { return search.DFSCtx(ctx, kc, src, v) })
		if !slices.Equal(gotDFS, wantDFS) {
			t.Fatalf("DFS from %d:\n got %v\nwant %v", src, gotDFS, wantDFS)
		}
		canonDFS := collect(func(v func(graph.NodeID, int) bool) error { return search.DFSCtx(ctx, canon, src, v) })
		if !slices.Equal(sortedNodes(gotDFS), sortedNodes(canonDFS)) {
			t.Fatalf("DFS reach from %d differs from CSR order", src)
		}
		if !slices.Equal(sortedNodes(gotDFS), sortedNodes(gotBFS)) {
			t.Fatalf("DFS and BFS reach from %d differ", src)
		}

		// Dijkstra and SSSP: distances and paths exact; distances over canon.
		gotD, err := search.DijkstraSource(ctx, s, src, acct)
		if err != nil {
			t.Fatalf("DijkstraSource(%d): %v", src, err)
		}
		wantD, err := search.DijkstraCtx(ctx, kc, src)
		if err != nil {
			t.Fatalf("DijkstraCtx(%d): %v", src, err)
		}
		canonD, err := search.DijkstraCtx(ctx, canon, src)
		if err != nil {
			t.Fatalf("DijkstraCtx canon(%d): %v", src, err)
		}
		sssp, err := search.NewSSSP(canon)
		if err != nil {
			t.Fatalf("NewSSSP: %v", err)
		}
		ssspD, err := sssp.FromCtx(ctx, src)
		if err != nil {
			t.Fatalf("SSSP.From(%d): %v", src, err)
		}
		reached := 0
		for _, n := range nodes {
			dg, okg := gotD.Distance(n)
			dw, okw := wantD.Distance(n)
			dc, okc := canonD.Distance(n)
			ds, oks := ssspD.Distance(n)
			if dg != dw || okg != okw || dg != dc || okg != okc || dg != ds || okg != oks {
				t.Fatalf("Dijkstra %d→%d: source (%d,%t) kernel CSR (%d,%t) CSR order (%d,%t) SSSP (%d,%t)",
					src, n, dg, okg, dw, okw, dc, okc, ds, oks)
			}
			if okg {
				reached++
			}
			if p, q := gotD.Path(n), wantD.Path(n); !slices.Equal(p, q) {
				t.Fatalf("Dijkstra path %d→%d = %v, want %v", src, n, p, q)
			}
			if _, inBFS := depths[n]; inBFS != okg {
				t.Fatalf("Dijkstra reach of %d from %d = %t, BFS reach %t", n, src, okg, inBFS)
			}
		}
		if gotD.Len() != reached || gotD.Source() != src {
			t.Fatalf("Dijkstra from %d: Len %d Source %d, want %d %d", src, gotD.Len(), gotD.Source(), reached, src)
		}
		gotD.Release()

		// Bellman-Ford over non-negative weights equals Dijkstra.
		gotBF, err := search.BellmanFordSource(ctx, s, src, acct)
		if err != nil {
			t.Fatalf("BellmanFordSource(%d): %v", src, err)
		}
		wantBF, err := search.BellmanFordCtx(ctx, kc, src)
		if err != nil {
			t.Fatalf("BellmanFordCtx(%d): %v", src, err)
		}
		for _, n := range nodes {
			dg, okg := gotBF.Distance(n)
			dw, okw := wantBF.Distance(n)
			dd, okd := canonD.Distance(n)
			if dg != dw || okg != okw || dg != dd || okg != okd {
				t.Fatalf("BellmanFord %d→%d: source (%d,%t) kernel CSR (%d,%t) Dijkstra (%d,%t)", src, n, dg, okg, dw, okw, dd, okd)
			}
			if p, q := gotBF.Path(n), wantBF.Path(n); !slices.Equal(p, q) {
				t.Fatalf("BellmanFord path %d→%d = %v, want %v", src, n, p, q)
			}
		}
		gotBF.Release()

		checkPPR(t, s, kc, canon, src, acct)

		for _, dst := range probes {
			checkPointToPoint(t, s, kc, krev, canon, src, dst, acct)
		}
	}
	// An id the source does not hold reaches nothing.
	absent := kc.MaxNodeID() + 3
	if v := collect(func(v func(graph.NodeID, int) bool) error { return search.BFSSource(ctx, s, absent, acct, v) }); len(v) != 0 {
		t.Fatalf("BFS from absent node visited %v", v)
	}
	if d, err := search.DijkstraSource(ctx, s, absent, acct); err != nil || d.Len() != 0 {
		t.Fatalf("Dijkstra from absent node: %v", err)
	} else {
		d.Release()
	}
	if _, err := search.BiBFSSource(ctx, s, probes[0], absent, acct); !errors.Is(err, search.ErrNoPath) {
		t.Fatalf("BiBFS to absent node: %v, want ErrNoPath", err)
	}
	return symmetricRuns
}

// checkPointToPoint compares BiBFS, bidirectional Dijkstra, A*, Yen and the
// loopless k-shortest paths from src to dst.
func checkPointToPoint(t parityTB, s search.AdjacencySource[int64], kc, krev, canon *csr.CSR[int64], src, dst graph.NodeID, acct *memtrack.Account) {
	t.Helper()
	ctx := context.Background()

	// BiBFS: exact path over (kc, krev); length over canon.
	gotP, gotErr := search.BiBFSSource(ctx, s, src, dst, acct)
	wantP, wantErr := search.BiBFSOnCtx(ctx, kc, krev, src, dst)
	if !sameErr(gotErr, wantErr) || !slices.Equal(gotP, wantP) {
		t.Fatalf("BiBFS %d→%d = %v, %v; want %v, %v", src, dst, gotP, gotErr, wantP, wantErr)
	}
	canonP, canonErr := search.BiBFSCtx(ctx, canon, src, dst)
	if !sameErr(gotErr, canonErr) || len(gotP) != len(canonP) {
		t.Fatalf("BiBFS %d→%d length %d (%v), CSR order %d (%v)", src, dst, len(gotP), gotErr, len(canonP), canonErr)
	}

	// Bidirectional Dijkstra and A*: exact path and cost over kc; cost over canon.
	zeroH := func(graph.NodeID) int64 { return 0 }
	type p2p struct {
		name   string
		got    func() ([]graph.NodeID, int64, error)
		exact  func() ([]graph.NodeID, int64, error)
		canonC func() ([]graph.NodeID, int64, error)
	}
	for _, alg := range []p2p{
		{
			name: "BidirectionalDijkstra",
			got: func() ([]graph.NodeID, int64, error) {
				return search.BidirectionalDijkstraSource(ctx, s, src, dst, acct)
			},
			exact: func() ([]graph.NodeID, int64, error) {
				return search.BidirectionalDijkstraOnCtx(ctx, kc, krev, src, dst)
			},
			canonC: func() ([]graph.NodeID, int64, error) { return search.BidirectionalDijkstra(canon, src, dst) },
		},
		{
			name:   "AStar",
			got:    func() ([]graph.NodeID, int64, error) { return search.AStarSource(ctx, s, src, dst, zeroH, acct) },
			exact:  func() ([]graph.NodeID, int64, error) { return search.AStarCtx(ctx, kc, src, dst, zeroH) },
			canonC: func() ([]graph.NodeID, int64, error) { return search.AStarCtx(ctx, canon, src, dst, zeroH) },
		},
	} {
		p, c, err := alg.got()
		ep, ec, eerr := alg.exact()
		if !sameErr(err, eerr) || c != ec || !slices.Equal(p, ep) {
			t.Fatalf("%s %d→%d = %v, %d, %v; want %v, %d, %v", alg.name, src, dst, p, c, err, ep, ec, eerr)
		}
		_, cc, cerr := alg.canonC()
		if !sameErr(err, cerr) || c != cc {
			t.Fatalf("%s %d→%d cost %d (%v), CSR order %d (%v)", alg.name, src, dst, c, err, cc, cerr)
		}
		if err == nil && !validPath(kc, p, src, dst, c) {
			t.Fatalf("%s %d→%d returned %v at cost %d, not a path of that cost", alg.name, src, dst, p, c)
		}
	}

	// k shortest loopless paths: exact lists over kc; cost lists over canon,
	// equal across Yen, the queue-based loopless search and Eppstein.
	const k = 3
	gotY, err := search.YenKShortestSource(ctx, s, src, dst, k, acct)
	if err != nil {
		t.Fatalf("YenKShortestSource %d→%d: %v", src, dst, err)
	}
	wantY, err := search.YenKShortestCtx(ctx, kc, src, dst, k)
	if err != nil {
		t.Fatalf("YenKShortestCtx %d→%d: %v", src, dst, err)
	}
	if !equalPaths(gotY, wantY) {
		t.Fatalf("Yen %d→%d =\n %v\nwant %v", src, dst, gotY, wantY)
	}
	gotL, err := search.KShortestPathsLooplessSource(ctx, s, src, dst, k, search.KShortestPathsLooplessOpts{}, acct)
	if err != nil {
		t.Fatalf("KShortestPathsLooplessSource %d→%d: %v", src, dst, err)
	}
	wantL, err := search.KShortestPathsLooplessCtx(ctx, kc, src, dst, k)
	if err != nil {
		t.Fatalf("KShortestPathsLooplessCtx %d→%d: %v", src, dst, err)
	}
	if !equalPaths(gotL, wantL) {
		t.Fatalf("KShortestPathsLoopless %d→%d =\n %v\nwant %v", src, dst, gotL, wantL)
	}
	// Yen enumerates node-simple paths (parallel arcs collapse to the
	// lightest) and the loopless search edge-distinct ones (rmp #1967), so
	// each is compared with its own family over canon: Yen with Yen, the
	// loopless search with Eppstein (its deprecated alias).
	canonY, err := search.YenKShortestCtx(ctx, canon, src, dst, k)
	if err != nil {
		t.Fatalf("YenKShortestCtx canon %d→%d: %v", src, dst, err)
	}
	canonE, err := search.EppsteinKShortestCtx(ctx, canon, src, dst, k)
	if err != nil {
		t.Fatalf("EppsteinKShortestCtx canon %d→%d: %v", src, dst, err)
	}
	if !slices.Equal(costs(gotY), costs(canonY)) {
		t.Fatalf("Yen %d→%d costs: source %v, CSR order %v", src, dst, costs(gotY), costs(canonY))
	}
	if !slices.Equal(costs(gotL), costs(canonE)) {
		t.Fatalf("loopless k-shortest %d→%d costs: source %v, Eppstein CSR order %v", src, dst, costs(gotL), costs(canonE))
	}
	for _, p := range gotY {
		if !validPath(kc, p.Nodes, src, dst, p.Cost) || hasRepeat(p.Nodes) {
			t.Fatalf("Yen %d→%d returned %v at cost %d: not a node-simple path of that cost", src, dst, p.Nodes, p.Cost)
		}
	}
	for _, p := range gotL {
		if !edgeDistinctCost(kc, p.Nodes, src, dst, p.Cost) || hasRepeat(p.Nodes) {
			t.Fatalf("loopless k-shortest %d→%d returned %v at cost %d: no loopless choice of arcs costs that", src, dst, p.Nodes, p.Cost)
		}
	}
}

// checkPPR compares push personalised PageRank from src: bit-exact over kc,
// within the push's residual bound over canon.
func checkPPR(t parityTB, s search.AdjacencySource[int64], kc, canon *csr.CSR[int64], src graph.NodeID, acct *memtrack.Account) {
	t.Helper()
	ctx := context.Background()
	opts := centrality.PPRPushOptions{Damping: 0.85, Epsilon: 1e-7}
	got, err := centrality.PersonalisedPushPageRankSource(ctx, s, src, opts, acct)
	if err != nil {
		t.Fatalf("PPR source from %d: %v", src, err)
	}
	want, err := centrality.PersonalisedPushPageRankCtx(ctx, kc, src, opts)
	if err != nil {
		t.Fatalf("PPR kernel CSR from %d: %v", src, err)
	}
	other, err := centrality.PersonalisedPushPageRankCtx(ctx, canon, src, opts)
	if err != nil {
		t.Fatalf("PPR CSR order from %d: %v", src, err)
	}
	for id := range got {
		if uint64(id) >= uint64(len(want)) {
			t.Fatalf("PPR from %d ranks %d, outside the id range %d", src, id, len(want))
		}
	}
	// The push stops once every residual is below ε·max(deg, 1), so two
	// push orders differ per node by at most the total residual left, below
	// ε·(arcs + nodes).
	tol := opts.Epsilon * float64(len(kc.EdgesSlice())+len(want))
	for id, w := range want {
		g := got[graph.NodeID(id)]
		if math.Float64bits(g) != math.Float64bits(w) {
			t.Fatalf("PPR from %d at %d: source %v, kernel CSR %v", src, id, g, w)
		}
		if math.Abs(g-other[id]) > tol {
			t.Fatalf("PPR from %d at %d: source %v, CSR order %v (tolerance %v)", src, id, g, other[id], tol)
		}
	}
}

// TestBellmanFordSourceParitySigned proves Bellman-Ford parity with negative
// weights — distances and paths exact, a reachable negative cycle reported by
// both — and that DijkstraSource reports ErrNegativeWeight exactly when a
// negative arc is reachable (FINDING 4799: per-arc validation), where the CSR
// entry point rejects the whole column.
func TestBellmanFordSourceParitySigned(t *testing.T) {
	ctx := context.Background()
	for _, pc := range parityCases(t, signedSpecs(), true) {
		t.Run(pc.name, func(t *testing.T) {
			kc, _ := pc.f.kernelCSR(true, pc.types)
			canon := pc.f.canonicalCSR(t, true, pc.types)
			defer canon.Release()
			s := pc.f.cursorSource(t, true, pc.types)
			acct := parityAccount(t, 0)
			for _, src := range pc.f.nodes {
				got, gotErr := search.BellmanFordSource(ctx, s, src, acct)
				want, wantErr := search.BellmanFordCtx(ctx, kc, src)
				_, canonErr := search.BellmanFordCtx(ctx, canon, src)
				if !sameErr(gotErr, wantErr) || !sameErr(gotErr, canonErr) {
					t.Fatalf("BellmanFord from %d: source %v, kernel CSR %v, CSR order %v", src, gotErr, wantErr, canonErr)
				}
				if gotErr == nil {
					for _, n := range pc.f.nodes {
						dg, okg := got.Distance(n)
						dw, okw := want.Distance(n)
						if dg != dw || okg != okw || !slices.Equal(got.Path(n), want.Path(n)) {
							t.Fatalf("BellmanFord %d→%d: source (%d,%t) %v, kernel CSR (%d,%t) %v",
								src, n, dg, okg, got.Path(n), dw, okw, want.Path(n))
						}
					}
					got.Release()
				}

				negReachable := false
				_ = search.BFSCtx(ctx, kc, src, func(n graph.NodeID, _ int) bool {
					for _, w := range kc.NeighboursByID(n) {
						if w < 0 {
							negReachable = true
						}
					}
					return true
				})
				d, err := search.DijkstraSource(ctx, s, src, acct)
				if negReachable != errors.Is(err, search.ErrNegativeWeight) || (!negReachable && err != nil) {
					t.Fatalf("DijkstraSource from %d: %v; negative arc reachable %t", src, err, negReachable)
				}
				if err == nil {
					d.Release()
				}
				if _, err := search.DijkstraCtx(ctx, kc, src); !errors.Is(err, search.ErrNegativeWeight) {
					t.Fatalf("DijkstraCtx over a signed column: %v, want ErrNegativeWeight", err)
				}
			}
			if u := acct.Used(); u != 0 {
				t.Fatalf("account Used after the run = %d", u)
			}
		})
	}
}

// TestSourceEntryPointsBudget proves the D11a contract of every *Source entry
// point over a CursorSource on the dense star: a nil account returns
// ErrNoBudget; an account smaller than the algorithm's visited/distance state
// (the hub reaches 400 nodes; 4 KiB holds the first entries of every
// algorithm but not that state) and a 1-byte account return an error wrapping
// memtrack.ErrPoolExhausted with nothing left charged; an unbounded account
// succeeds and ends at zero (a SourceDistances holds its map's reservation
// until Release).
func TestSourceEntryPointsBudget(t *testing.T) {
	ctx := context.Background()
	f := newParityFixture(t, &paritySpecs()[6], weightModes[0]) // star-out-dense
	s := f.cursorSource(t, true, nil)
	// The hub is the busiest out-node; the leaf, the hub's neighbour with the
	// largest id, is met last in kernel order, so the point-to-point searches
	// charge the hub's whole neighbourhood before they can stop.
	deg := make(map[graph.NodeID]int)
	for _, a := range f.arcs {
		deg[a.from]++
	}
	hub := f.nodes[0]
	for _, n := range f.nodes {
		if deg[n] > deg[hub] {
			hub = n
		}
	}
	var leaf graph.NodeID
	for _, a := range f.arcs {
		if a.from == hub && a.to != hub {
			leaf = max(leaf, a.to)
		}
	}
	noop := func(graph.NodeID, int) bool { return true }
	type entry struct {
		name string
		run  func(*memtrack.Account) (release func(), err error)
	}
	none := func() {}
	entries := []entry{
		{"BFSSource", func(a *memtrack.Account) (func(), error) { return none, search.BFSSource(ctx, s, hub, a, noop) }},
		{"DFSSource", func(a *memtrack.Account) (func(), error) { return none, search.DFSSource(ctx, s, hub, a, noop) }},
		{"BiBFSSource", func(a *memtrack.Account) (func(), error) {
			_, err := search.BiBFSSource(ctx, s, hub, leaf, a)
			return none, ignoreNoPath(err)
		}},
		{"DijkstraSource", func(a *memtrack.Account) (func(), error) {
			d, err := search.DijkstraSource(ctx, s, hub, a)
			if err != nil {
				return none, err
			}
			return d.Release, nil
		}},
		{"BellmanFordSource", func(a *memtrack.Account) (func(), error) {
			d, err := search.BellmanFordSource(ctx, s, hub, a)
			if err != nil {
				return none, err
			}
			return d.Release, nil
		}},
		{"BidirectionalDijkstraSource", func(a *memtrack.Account) (func(), error) {
			_, _, err := search.BidirectionalDijkstraSource(ctx, s, hub, leaf, a)
			return none, ignoreNoPath(err)
		}},
		{"AStarSource", func(a *memtrack.Account) (func(), error) {
			_, _, err := search.AStarSource(ctx, s, hub, leaf, func(graph.NodeID) int64 { return 0 }, a)
			return none, ignoreNoPath(err)
		}},
		{"YenKShortestSource", func(a *memtrack.Account) (func(), error) {
			_, err := search.YenKShortestSource(ctx, s, hub, leaf, 3, a)
			return none, err
		}},
		{"KShortestPathsLooplessSource", func(a *memtrack.Account) (func(), error) {
			_, err := search.KShortestPathsLooplessSource(ctx, s, hub, leaf, 3, search.KShortestPathsLooplessOpts{}, a)
			return none, err
		}},
		{"PersonalisedPushPageRankSource", func(a *memtrack.Account) (func(), error) {
			_, err := centrality.PersonalisedPushPageRankSource(ctx, s, hub, centrality.PPRPushOptions{}, a)
			return none, err
		}},
	}
	for _, e := range entries {
		t.Run(e.name, func(t *testing.T) {
			if _, err := e.run(nil); !errors.Is(err, search.ErrNoBudget) {
				t.Fatalf("nil account: %v, want ErrNoBudget", err)
			}
			for _, limit := range []int64{1, 4 << 10} {
				a := parityAccount(t, limit)
				if _, err := e.run(a); !errors.Is(err, memtrack.ErrPoolExhausted) {
					t.Fatalf("limit %d: %v, want ErrPoolExhausted", limit, err)
				}
				if u := a.Used(); u != 0 {
					t.Fatalf("limit %d: Used after the refusal = %d", limit, u)
				}
				if a.Refused() == 0 {
					t.Fatalf("limit %d: no reservation refused", limit)
				}
			}
			a := parityAccount(t, 0)
			release, err := e.run(a)
			if err != nil {
				t.Fatalf("unbounded: %v", err)
			}
			release()
			if u := a.Used(); u != 0 {
				t.Fatalf("Used after return and Release = %d", u)
			}
		})
	}
}

// TestSourceDistancesHoldsReservation proves that a SourceDistances keeps
// its map's reservation until Release, and that Release is idempotent.
func TestSourceDistancesHoldsReservation(t *testing.T) {
	ctx := context.Background()
	f := newParityFixture(t, &paritySpecs()[0], weightModes[1])
	s := f.cursorSource(t, true, nil)
	a := parityAccount(t, 0)
	d, err := search.DijkstraSource(ctx, s, f.probeNodes()[0], a)
	if err != nil {
		t.Fatal(err)
	}
	if a.Used() <= 0 {
		t.Fatalf("Used while the result is held = %d, want > 0", a.Used())
	}
	d.Release()
	d.Release()
	if u := a.Used(); u != 0 {
		t.Fatalf("Used after Release = %d", u)
	}
}

func ignoreNoPath(err error) error {
	if errors.Is(err, search.ErrNoPath) {
		return nil
	}
	return err
}

func depthMap(v []visit) map[graph.NodeID]int {
	m := make(map[graph.NodeID]int, len(v))
	for _, x := range v {
		m[x.node] = x.depth
	}
	return m
}

func sortedNodes(v []visit) []graph.NodeID {
	out := make([]graph.NodeID, len(v))
	for i, x := range v {
		out[i] = x.node
	}
	slices.Sort(out)
	return out
}

func sameErr(a, b error) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return errors.Is(a, b) || errors.Is(b, a) || errors.Unwrap(a) != nil && errors.Is(b, errors.Unwrap(a))
}

func equalPaths(a, b []search.YenPath[int64]) bool {
	return slices.EqualFunc(a, b, func(x, y search.YenPath[int64]) bool {
		return x.Cost == y.Cost && slices.Equal(x.Nodes, y.Nodes)
	})
}

func costs(p []search.YenPath[int64]) []int64 {
	out := make([]int64, len(p))
	for i, x := range p {
		out[i] = x.Cost
	}
	return out
}

func hasRepeat(p []graph.NodeID) bool {
	seen := make(map[graph.NodeID]bool, len(p))
	for _, n := range p {
		if seen[n] {
			return true
		}
		seen[n] = true
	}
	return false
}

// validPath reports whether p runs from src to dst along arcs of c and its
// cheapest weighting (the lightest of parallel arcs) costs cost.
func validPath(c *csr.CSR[int64], p []graph.NodeID, src, dst graph.NodeID, cost int64) bool {
	if len(p) == 0 || p[0] != src || p[len(p)-1] != dst {
		return false
	}
	var sum int64
	for i := 1; i < len(p); i++ {
		best, ok := int64(math.MaxInt64), false
		for nb, w := range c.NeighboursByID(p[i-1]) {
			if nb == p[i] && w < best {
				best, ok = w, true
			}
		}
		if !ok {
			return false
		}
		sum += best
	}
	return sum == cost
}

// edgeDistinctCost reports whether p runs from src to dst and some choice of
// one arc per step (parallel arcs are distinct routes) costs cost.
func edgeDistinctCost(c *csr.CSR[int64], p []graph.NodeID, src, dst graph.NodeID, cost int64) bool {
	if len(p) == 0 || p[0] != src || p[len(p)-1] != dst {
		return false
	}
	sums := map[int64]bool{0: true}
	for i := 1; i < len(p); i++ {
		next := make(map[int64]bool)
		for nb, w := range c.NeighboursByID(p[i-1]) {
			if nb != p[i] {
				continue
			}
			for s := range sums {
				next[s+w] = true
			}
		}
		if len(next) == 0 {
			return false
		}
		sums = next
	}
	return sums[cost]
}
