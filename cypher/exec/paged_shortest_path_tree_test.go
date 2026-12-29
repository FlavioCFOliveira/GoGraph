package exec

// paged_shortest_path_tree_test.go — the source tree of PagedShortestPath
// (rmp #3584): rows sharing a source are answered from one resumable BFS, and
// every answer must equal the one a fresh per-row bfsPair gives.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"reflect"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// treeRowsOp is an input operator that emits fixed rows.
type treeRowsOp struct {
	rows []Row
	i    int
}

func (o *treeRowsOp) Init(context.Context) error { o.i = 0; return nil }

func (o *treeRowsOp) Next(out *Row) (bool, error) {
	if o.i >= len(o.rows) {
		return false, nil
	}
	*out = o.rows[o.i]
	o.i++
	return true, nil
}

func (o *treeRowsOp) Close() error { return nil }

// treeGraph is a paged graph read at one snapshot and its node ids in
// ascending order.
type treeGraph struct {
	ps  PagedSource
	ids []uint64
}

// newTreeGraph builds a graph of n nodes and the edges (i, j, type), and
// returns it read at a snapshot released at the end of the test.
func newTreeGraph(t testing.TB, n int, edges [][3]int, types []string) treeGraph {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	key := func(i int) string { return fmt.Sprintf("n%04d", i) }
	for i := range n {
		if err := g.AddNode(key(i)); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
	}
	for _, e := range edges {
		if err := g.AddEdgeLabeled(key(e[0]), key(e[1]), 1, types[e[2]]); err != nil {
			t.Fatalf("AddEdgeLabeled: %v", err)
		}
	}
	snap := g.BeginRead()
	t.Cleanup(func() { g.EndRead(snap) })
	ps, ok := g.ReadAt(snap).Paged().(PagedSource)
	if !ok {
		t.Fatalf("the paged view does not implement PagedSource")
	}
	nc := ps.PagedKernel().NodeCursor()
	defer nc.Close()
	nc.Scan(context.Background(), ps.PagedSnapshot(), 0, 0)
	var ids []uint64
	for nc.Next() {
		ids = append(ids, nc.ID())
	}
	if err := nc.Err(); err != nil {
		t.Fatalf("node scan: %v", err)
	}
	if len(ids) != n {
		t.Fatalf("scanned %d nodes, want %d", len(ids), n)
	}
	return treeGraph{ps: ps, ids: ids}
}

// treeConfig is one operator configuration of the equivalence test.
type treeConfig struct {
	dir              Direction
	types            []string
	minHops, maxHops int
}

func (c treeConfig) String() string {
	return fmt.Sprintf("dir=%d/types=%v/min=%d/max=%d", c.dir, c.types, c.minHops, c.maxHops)
}

// refPlain is the per-row search PagedShortestPath ran before rmp #3584: a
// fresh bfsPair for src != dst, the cycle searches otherwise.
func refPlain(t *testing.T, ps PagedSource, c treeConfig, src, dst uint64) expr.Value {
	t.Helper()
	s := newPagedPathSearch(ps, c.types, c.dir, 0, 1)
	s.minHops, s.maxHops = c.minHops, c.maxHops
	if err := s.begin(context.Background()); err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer s.end()
	var (
		v     expr.Value
		found bool
		err   error
	)
	switch {
	case src != dst:
		v, found, err = s.bfsPair(src, dst, false)
	case s.minHops == 0:
		v, found = expr.ListValue{expr.IntegerValue(int64(src))}, true
	case s.undirected:
		v, found, err = s.cycleBranch(src, false)
	default:
		v, found, err = s.cycleDirected(src, false)
	}
	if err != nil {
		t.Fatalf("reference search (%d, %d): %v", src, dst, err)
	}
	if !found {
		return expr.Null
	}
	return v
}

// runTreeOp drains an OPTIONAL PagedShortestPath over rows and returns each
// row's path cell and the relationships the operator read.
func runTreeOp(t *testing.T, ps PagedSource, c treeConfig, rows []Row) ([]expr.Value, int64) {
	t.Helper()
	op := NewPagedShortestPath(&treeRowsOp{rows: rows}, ps, c.types, c.dir, 0, 1).
		WithHopBounds(c.minHops, c.maxHops).
		WithOptional(true)
	out, err := Drain(context.Background(), op)
	if err != nil {
		t.Fatalf("%v: drain: %v", c, err)
	}
	if len(out) != len(rows) {
		t.Fatalf("%v: %d rows out, want %d", c, len(out), len(rows))
	}
	paths := make([]expr.Value, len(out))
	for i, r := range out {
		paths[i] = r[2]
	}
	return paths, op.storageAccesses()
}

func pairRow(src, dst uint64) Row {
	return Row{expr.IntegerValue(int64(src)), expr.IntegerValue(int64(dst))}
}

// TestPagedShortestPathTree_EqualsPerRowBFS drives runs of rows sharing a
// source — every destination in a shuffled order, the source itself among them
// (src == dst takes the cycle searches, which move the cursor), sources
// changing and returning — through one operator, and requires every row's path
// to equal a fresh per-row search's, over every direction, type sets with and
// without a missing type, minHops 0 and 1, and bounded and unbounded lengths.
func TestPagedShortestPathTree_EqualsPerRowBFS(t *testing.T) {
	t.Parallel()
	const n = 36
	rng := rand.New(rand.NewPCG(3584, 1)) //nolint:gosec // G404: a seeded, reproducible fixture, not a secret
	types := []string{"A", "B", "C"}
	edges := make([][3]int, 0, 95)
	for range 90 {
		edges = append(edges, [3]int{rng.IntN(n), rng.IntN(n), rng.IntN(len(types))})
	}
	// Self-loops and parallel relationships.
	edges = append(edges, [3]int{0, 0, 0}, [3]int{1, 1, 2}, [3]int{2, 3, 0}, [3]int{2, 3, 0}, [3]int{3, 2, 1})
	tg := newTreeGraph(t, n, edges, types)

	// Sources 0, 1, 5, then 0 again; each with every destination, shuffled.
	sources := []int{0, 1, 5, 0}
	rows := make([]Row, 0, len(sources)*n)
	for _, si := range sources {
		perm := rng.Perm(n)
		for _, di := range perm {
			rows = append(rows, pairRow(tg.ids[si], tg.ids[di]))
		}
	}

	configs := make([]treeConfig, 0, 3*5*6)
	for _, dir := range []Direction{DirOut, DirIn, DirBoth} {
		for _, ty := range [][]string{nil, {"A"}, {"A", "C"}, {"Z"}, {"B", "Z"}} {
			for _, b := range [][2]int{{1, shortestNoMaxHops}, {0, shortestNoMaxHops}, {0, 0}, {1, 0}, {1, 1}, {1, 2}, {0, 3}, {2, 4}} {
				configs = append(configs, treeConfig{dir: dir, types: ty, minHops: b[0], maxHops: b[1]})
			}
		}
	}
	found := 0
	for _, c := range configs {
		got, _ := runTreeOp(t, tg.ps, c, rows)
		for i, r := range rows {
			src, dst, _ := extractEndpoints(r, 0, 1)
			want := refPlain(t, tg.ps, c, src, dst)
			if !reflect.DeepEqual(got[i], want) {
				t.Fatalf("%v row %d (%d → %d): path %v, per-row BFS %v", c, i, src, dst, got[i], want)
			}
			if want != expr.Null {
				found++
			}
		}
	}
	if found == 0 {
		t.Fatal("no row found a path; the fixture proves nothing")
	}
}

// chainOrder returns the node ids of a directed chain graph from its head:
// node ids are not allocated in creation order.
func chainOrder(t *testing.T, tg treeGraph) []uint64 {
	t.Helper()
	ctx := context.Background()
	tc := tg.ps.PagedKernel().RelTraversalCursor()
	defer tc.Close()
	succ := make(map[uint64]uint64, len(tg.ids))
	hasPred := make(map[uint64]bool, len(tg.ids))
	for _, id := range tg.ids {
		tc.Init(ctx, tg.ps.PagedSnapshot(), id, pagedDirection(DirOut), nil)
		for tc.Next() {
			succ[id] = tc.Other()
			hasPred[tc.Other()] = true
		}
		if err := tc.Err(); err != nil {
			t.Fatalf("traversal of %d: %v", id, err)
		}
	}
	var order []uint64
	for _, id := range tg.ids {
		if !hasPred[id] {
			order = append(order, id)
		}
	}
	if len(order) != 1 {
		t.Fatalf("%d chain heads, want 1", len(order))
	}
	for next, ok := succ[order[0]]; ok; next, ok = succ[next] {
		order = append(order, next)
	}
	if len(order) != len(tg.ids) {
		t.Fatalf("chain of %d nodes, want %d", len(order), len(tg.ids))
	}
	return order
}

// TestPagedShortestPathTree_OneBFSPerSource is the regression guard of rmp
// #3584: a run of rows sharing a source reads each relationship of the BFS at
// most once per endpoint, where the per-row search read the BFS once per row.
func TestPagedShortestPathTree_OneBFSPerSource(t *testing.T) {
	t.Parallel()
	// A chain 0 → 1 → … → n-1: the per-row search from 0 to node k reads k
	// relationships, n²/2 over all rows.
	const n = 200
	edges := make([][3]int, 0, n-1)
	for i := range n - 1 {
		edges = append(edges, [3]int{i, i + 1, 0})
	}
	tg := newTreeGraph(t, n, edges, []string{"E"})
	chain := chainOrder(t, tg)
	rows := make([]Row, 0, n-1)
	for i := n - 1; i >= 1; i-- { // farthest first, then answered from the tree
		rows = append(rows, pairRow(chain[0], chain[i]))
	}
	for _, dir := range []Direction{DirOut, DirBoth} {
		c := treeConfig{dir: dir, minHops: 1, maxHops: shortestNoMaxHops}
		paths, reads := runTreeOp(t, tg.ps, c, rows)
		for i, p := range paths {
			if p == expr.Null {
				t.Fatalf("dir %d row %d: no path on a chain", dir, i)
			}
		}
		// Each node is expanded once; undirected, each relationship is read
		// from both of its endpoints. The first row is a search of its own, from both ends
		// (rmp #4019), before the operator knows that the source repeats.
		limit := int64(2 * (n - 1))
		if dir == DirBoth {
			limit *= 2
		}
		if reads > limit {
			t.Fatalf("dir %d: %d relationships read for %d rows sharing a source, want <= %d (one BFS after the first row)", dir, reads, len(rows), limit)
		}
	}
}

// TestPagedShortestPathTree_MemoryBounded requires the tree to charge the
// statement's memory account: under a small statement limit, a BFS that grows
// past it fails with memtrack's typed error, as the per-row search does.
func TestPagedShortestPathTree_MemoryBounded(t *testing.T) {
	t.Parallel()
	// A star whose hub has 1500 leaves: one BFS discovers them all (well past
	// memtrack.LocalSlack in predecessor entries).
	const leaves = 1500
	edges := make([][3]int, 0, leaves)
	for i := 1; i <= leaves; i++ {
		edges = append(edges, [3]int{0, i, 0})
	}
	tg := newTreeGraph(t, leaves+1, edges, []string{"E"})
	// Undirected, any node reaches every node; a destination id no node has
	// makes the BFS run to exhaustion.
	src, absent := tg.ids[0], tg.ids[len(tg.ids)-1]+1000

	pool := memtrack.NewPool(0)
	ctx, st, err := pool.Begin(context.Background(), 0, 0, 64<<10)
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer st.Close()

	op := NewPagedShortestPath(&treeRowsOp{rows: []Row{pairRow(src, absent)}}, tg.ps, nil, DirBoth, 0, 1)
	_, err = Drain(ctx, op)
	if !errors.Is(err, memtrack.ErrStatementExceeded) {
		t.Fatalf("drain under a 64 KiB statement limit: err=%v, want memtrack.ErrStatementExceeded", err)
	}

	// Control: without a limit the same row completes with no path.
	op = NewPagedShortestPath(&treeRowsOp{rows: []Row{pairRow(src, absent)}}, tg.ps, nil, DirBoth, 0, 1)
	out, err := Drain(context.Background(), op)
	if err != nil || len(out) != 0 {
		t.Fatalf("unlimited control: %d rows, err=%v; want 0 rows, nil", len(out), err)
	}
}

// treeSwitchSource is a PagedSource whose snapshot the test moves forward.
type treeSwitchSource struct{ PagedSource }

// TestPagedShortestPathTree_ReInitRebuilds requires Init to drop the tree: an
// operator re-initialised (without Close, as an Apply re-drives its inner side)
// at a newer snapshot that adds b→c must find a→c, which the tree built at the
// older snapshot does not hold.
func TestPagedShortestPathTree_ReInitRebuilds(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	if err := g.AddEdgeLabeled("a", "b", 1, "E"); err != nil {
		t.Fatal(err)
	}
	if err := g.AddNode("c"); err != nil {
		t.Fatal(err)
	}
	view := func() PagedSource {
		snap := g.BeginRead()
		t.Cleanup(func() { g.EndRead(snap) })
		return g.ReadAt(snap).Paged().(PagedSource)
	}
	sw := &treeSwitchSource{PagedSource: view()}
	nc := sw.PagedKernel().NodeCursor()
	nc.Scan(context.Background(), sw.PagedSnapshot(), 0, 0)
	var id []uint64
	for nc.Next() {
		id = append(id, nc.ID())
	}
	nc.Close()
	if len(id) != 3 {
		t.Fatalf("%d nodes, want 3", len(id))
	}
	in := &treeRowsOp{rows: []Row{pairRow(id[0], id[1]), pairRow(id[0], id[2])}}
	op := NewPagedShortestPath(in, sw, nil, DirOut, 0, 1)
	defer func() { _ = op.Close() }()
	ctx := context.Background()
	count := func() int {
		if err := op.Init(ctx); err != nil {
			t.Fatalf("Init: %v", err)
		}
		n := 0
		var r Row
		for {
			ok, err := op.Next(&r)
			if err != nil {
				t.Fatalf("Next: %v", err)
			}
			if !ok {
				return n
			}
			n++
		}
	}
	if n := count(); n != 1 {
		t.Fatalf("first run: %d rows, want 1 (a→b only)", n)
	}
	if err := g.AddEdgeLabeled("b", "c", 1, "E"); err != nil {
		t.Fatal(err)
	}
	sw.PagedSource = view()
	if n := count(); n != 2 {
		t.Fatalf("re-initialised at a snapshot with b→c: %d rows, want 2 (a→b, a→c)", n)
	}
}
