package exec

// varlen_visited_test.go — rmp #3317: the relationship-uniqueness set of
// VarLengthExpand is sized by the path, not by the largest edge identity.
//
// The differential test enumerates trails from the raw edge list, with no
// reference to any CSR, filter map or operator state, and requires the operator
// to emit exactly that multiset of paths in every mode the uniqueness rule
// distinguishes: directed and undirected, self-loops, parallel and antiparallel
// relationships, a relationship-type filter, an excluded sibling relationship,
// and snapshots with and without a stable handle column.

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// vleOracleTrails returns every trail from src whose length lies in [lo, hi],
// rendered as "dst|e0:d0,e1:d1,…" (edge index in g.edges, direction marker), in
// sorted order. A trail never repeats an edge and never uses the edge at index
// excluded. admit, when non-nil, restricts the edges a trail may use. On an
// undirected traversal a self-loop is one relationship and is walked once.
func vleOracleTrails(g biTestGraph, dir Direction, lo, hi, src, excluded int, admit func(int) bool) []string {
	var out []string
	used := make([]bool, len(g.edges))
	var steps []string
	var walk func(cur, depth int)
	walk = func(cur, depth int) {
		if depth >= lo && depth <= hi {
			out = append(out, fmt.Sprintf("%d|%s", cur, strings.Join(steps, ",")))
		}
		if depth >= hi {
			return
		}
		for e, edge := range g.edges {
			if used[e] || e == excluded || (admit != nil && !admit(e)) {
				continue
			}
			type move struct{ to, marker int }
			var moves []move
			if dir != DirIn && edge[0] == cur {
				moves = append(moves, move{edge[1], VLEDirForward})
			}
			if dir != DirOut && edge[1] == cur && (dir != DirBoth || edge[0] != edge[1]) {
				moves = append(moves, move{edge[0], VLEDirReverse})
			}
			for _, m := range moves {
				used[e] = true
				steps = append(steps, fmt.Sprintf("%d:%d", e, m.marker))
				walk(m.to, depth+1)
				steps = steps[:len(steps)-1]
				used[e] = false
			}
		}
	}
	walk(src, 0)
	slices.Sort(out)
	return out
}

// vleOperatorTrails drains a VarLengthExpand over one input row and renders its
// paths like [vleOracleTrails]. edgeIndex maps an emitted relationship id back
// to the edge's index in the fixture's edge list.
func vleOperatorTrails(t *testing.T, src AdjacencySource, cfg *VarLengthConfig, row Row, edgeIndex func(uint64) int) []string {
	t.Helper()
	op := NewVarLengthExpand(&memoRowsInput{rows: []Row{row}}, src, cfg)
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	rows := drainCopy(t, op)
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		list, ok := r[len(row)].(expr.ListValue)
		if !ok {
			t.Fatalf("path column is %T, want ListValue", r[len(row)])
		}
		steps := make([]string, 0, len(list)/VLEHopStride)
		for i := 1; i+2 < len(list); i += VLEHopStride {
			id := uint64(list[i].(expr.IntegerValue))
			steps = append(steps, fmt.Sprintf("%d:%d", edgeIndex(id), list[i+2].(expr.IntegerValue)))
		}
		out = append(out, fmt.Sprintf("%v|%s", r[len(row)+1], strings.Join(steps, ",")))
	}
	slices.Sort(out)
	return out
}

// TestVarLengthExpand_PathsEqualTrailOracle pins relationship uniqueness to the
// openCypher trail semantics over the fixture shapes and dense random
// multigraphs: every direction, hop windows from 0, a type filter, an excluded
// sibling relationship, and snapshots with and without stable handles (where the
// emitted identity is the handle or the forward position respectively).
func TestVarLengthExpand_PathsEqualTrailOracle(t *testing.T) {
	t.Parallel()
	windows := [][2]int{{0, 0}, {0, 1}, {1, 2}, {0, 3}, {2, 4}, {1, 5}}
	evenOnly := func(e int) bool { return e%2 == 0 }
	checked := 0
	for _, gc := range pruneTestGraphs(t) {
		fwdH, rev := gc.g.csrPair()
		// The same forward CSR without its handle column: the emitted identity
		// is then the forward position, which handles[pos] maps back to an index.
		fwdNoH := &biCSR{vertices: fwdH.vertices, edges: fwdH.edges}
		revNoH := &biCSR{vertices: rev.vertices, edges: rev.edges}
		posToIndex := func(id uint64) int { return int(fwdH.handles[id]) }
		handleToIndex := func(id uint64) int { return int(id) }
		typed := map[uint64]string{}
		for pos, h := range fwdH.handles {
			if evenOnly(int(h)) {
				typed[uint64(pos)] = "K"
			}
		}
		// excludedID renders edge index e as the identity a sibling pattern
		// carries in the row for each snapshot kind.
		indexToPos := func(e int) uint64 { return uint64(slices.Index(fwdH.handles, uint64(e))) }
		for _, handles := range []bool{true, false} {
			fwd, rv, toIndex := CSRAdjacency(fwdH), CSRAdjacency(rev), handleToIndex
			excludedID := func(e int) uint64 { return uint64(e) }
			if !handles {
				fwd, rv, toIndex, excludedID = fwdNoH, revNoH, posToIndex, indexToPos
			}
			for _, isTyped := range []bool{false, true} {
				var filter map[uint64]string
				var admit func(int) bool
				edgeType := ""
				if isTyped {
					filter, admit, edgeType = typed, evenOnly, "K"
				}
				src := StaticAdjacency(fwd, rv, filter)
				for _, dir := range []Direction{DirOut, DirIn, DirBoth} {
					for _, w := range windows {
						for s := 0; s < gc.g.n; s++ {
							for _, excluded := range []int{-1, 0} {
								cfg := VarLengthConfig{Direction: dir, EdgeType: edgeType, MinHops: w[0], MaxHops: w[1]}
								row := Row{expr.IntegerValue(int64(s))}
								if excluded >= 0 {
									cfg.ExcludedRelCols = []int{1}
									row = append(row, expr.IntegerValue(int64(excludedID(excluded))))
								}
								got := vleOperatorTrails(t, src, &cfg, row, toIndex)
								want := vleOracleTrails(gc.g, dir, w[0], w[1], s, excluded, admit)
								if !slices.Equal(got, want) {
									t.Fatalf("%s handles=%v typed=%v dir=%v *%d..%d from %d excluding %d:\n got %v\nwant %v",
										gc.name, handles, isTyped, dir, w[0], w[1], s, excluded, got, want)
								}
								checked++
							}
						}
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no case was checked")
	}
}

// vleHighPositionChains builds a forward CSR in which every chain relationship
// sits at a forward position of at least padding: node 0 carries padding
// parallel relationships to node 1 (filling positions [0, padding)), then each of
// the chains is a path of hops relationships over fresh nodes. It returns the
// adjacency and the first node of every chain.
func vleHighPositionChains(padding, chains, hops int) (*biCSR, []graph.NodeID) {
	n := 2 + chains*(hops+1)
	verts := make([]uint64, n+1)
	edges := make([]graph.NodeID, 0, padding+chains*hops)
	starts := make([]graph.NodeID, 0, chains)
	for range padding {
		edges = append(edges, 1)
	}
	verts[1] = uint64(padding)
	verts[2] = uint64(padding)
	node := 2
	for range chains {
		starts = append(starts, graph.NodeID(node))
		for range hops {
			edges = append(edges, graph.NodeID(node+1))
			verts[node+1] = uint64(len(edges))
			node++
		}
		verts[node+1] = uint64(len(edges)) // chain end: no outgoing relationship
		node++
	}
	return &biCSR{vertices: verts, edges: edges}, starts
}

// TestVarLengthExpand_VisitedSetIndependentOfEdgePosition guards rmp #3317: the
// uniqueness set used to be a bitset indexed by the relationship's forward
// position, copied on every hop, so a 7-hop walk over relationships stored at
// position ~2^18 allocated 7 × 32 KiB. The bytes a walk allocates must not grow
// with where its relationships are stored.
func TestVarLengthExpand_VisitedSetIndependentOfEdgePosition(t *testing.T) {
	const padding, hops = 1 << 18, 7
	fwd, starts := vleHighPositionChains(padding, 1, hops)
	src := StaticAdjacency(fwd, &biCSR{vertices: make([]uint64, len(fwd.vertices))}, nil)
	cfg := VarLengthConfig{Direction: DirOut, MinHops: 0, MaxHops: hops}
	run := func() int {
		op := NewVarLengthExpand(&memoRowsInput{rows: []Row{{expr.IntegerValue(int64(starts[0]))}}}, src, &cfg)
		rows, err := Drain(context.Background(), op)
		if err != nil {
			t.Fatalf("Drain: %v", err)
		}
		return len(rows)
	}
	if got := run(); got != hops+1 {
		t.Fatalf("rows = %d, want %d", got, hops+1)
	}
	// TotalAlloc is monotonic; the minimum over a few tries discards background
	// allocation by the runtime.
	const limit = 16 << 10
	best := uint64(1<<63 - 1)
	var ms runtime.MemStats
	for range 3 {
		runtime.ReadMemStats(&ms)
		before := ms.TotalAlloc
		run()
		runtime.ReadMemStats(&ms)
		best = min(best, ms.TotalAlloc-before)
	}
	if best > limit {
		t.Fatalf("a %d-hop walk over relationships at position >= %d allocated %d bytes, want <= %d",
			hops, padding, best, limit)
	}
}

// BenchmarkVarLengthExpandVisited measures the relationship-uniqueness cost of a
// variable-length expansion in the two regimes that matter:
//
//   - chain7/highpos: 512 sources each walk `*0..7` up a 7-hop chain whose
//     relationships are stored past 2^21 other relationships — the shape of the
//     `[:PARENT*0..7]` walks behind rmp #3317.
//   - tree/both: one source walks `*1..6` undirected over a complete ternary tree
//     of depth 4 at small positions, so paths branch and every hop tests
//     membership against a longer path.
func BenchmarkVarLengthExpandVisited(b *testing.B) {
	b.Run("chain7/highpos", func(b *testing.B) {
		const hops = 7
		fwd, starts := vleHighPositionChains(1<<21, 512, hops)
		src := StaticAdjacency(fwd, &biCSR{vertices: make([]uint64, len(fwd.vertices))}, nil)
		rows := make([]Row, len(starts))
		for i, s := range starts {
			rows[i] = Row{expr.IntegerValue(int64(s))}
		}
		cfg := VarLengthConfig{Direction: DirOut, MinHops: 0, MaxHops: hops}
		benchDrainVLE(b, src, &cfg, rows, len(starts)*(hops+1))
	})
	b.Run("tree/both", func(b *testing.B) {
		var edges [][2]int
		n := 1
		for frontier := []int{0}; len(frontier) > 0 && n < 1+3+9+27+81; {
			var next []int
			for _, p := range frontier {
				for range 3 {
					edges = append(edges, [2]int{p, n})
					next = append(next, n)
					n++
				}
			}
			frontier = next
		}
		g := biTestGraph{n, edges}
		fwd, rev := g.csrPair()
		cfg := VarLengthConfig{Direction: DirBoth, MinHops: 1, MaxHops: 6}
		benchDrainVLE(b, StaticAdjacency(fwd, rev, nil), &cfg, []Row{{expr.IntegerValue(0)}}, -1)
	})
}

func benchDrainVLE(b *testing.B, src AdjacencySource, cfg *VarLengthConfig, rows []Row, want int) {
	b.Helper()
	in := &memoRowsInput{rows: rows}
	op := NewVarLengthExpand(in, src, cfg)
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		if err := op.Init(ctx); err != nil {
			b.Fatal(err)
		}
		got := 0
		var r Row
		for {
			ok, err := op.Next(&r)
			if err != nil {
				b.Fatal(err)
			}
			if !ok {
				break
			}
			got++
		}
		if want >= 0 && got != want {
			b.Fatalf("rows = %d, want %d", got, want)
		}
	}
}
