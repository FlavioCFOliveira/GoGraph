package exec

// shortest_path_tree_test.go — differential and work-shape gates for the
// single-source answering of rows that share an endpoint (rmp #3320).
//
// The reference for every row is the per-pair search, called directly on a
// separately initialised operator of the same configuration:
//
//   - shortestPath: same found/not-found, same length as the per-pair route
//     (two-sided when eligible); the path is validated against the graph; a row
//     answered by a forward (src-rooted) tree must equal the forward-only
//     per-pair search's path exactly — the documented tie-break.
//   - allShortestPaths: a forward tree returns the per-pair list exactly, in
//     order; a backward (dst-rooted) tree the same set.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// treeRows is an Operator yielding a fixed list of rows.
type treeRows struct {
	rows []Row
	i    int
}

func (r *treeRows) Init(context.Context) error { r.i = 0; return nil }
func (r *treeRows) Close() error               { return nil }
func (r *treeRows) Next(out *Row) (bool, error) {
	if r.i >= len(r.rows) {
		return false, nil
	}
	*out = r.rows[r.i]
	r.i++
	return true, nil
}

// treeElem is one element-predicate configuration: banned node ids and banned
// relationship handles. nil means no element predicates.
type treeElem struct {
	nodes map[uint64]bool
	rels  map[uint64]bool
}

func (e *treeElem) preds() (node, rel func(Row) (bool, error)) {
	node = func(r Row) (bool, error) {
		lv := r[len(r)-1].(expr.ListValue)
		return !e.nodes[uint64(lv[0].(expr.IntegerValue))], nil
	}
	rel = func(r Row) (bool, error) {
		lv := r[len(r)-1].(expr.ListValue)
		return !e.rels[uint64(lv[1].(expr.IntegerValue))], nil
	}
	return node, rel
}

type treeCfg struct {
	g        biTestGraph
	dir      Direction
	fc       biFilterCase
	min, max int
	elem     *treeElem
}

func (c *treeCfg) sp(t *testing.T, input Operator) *ShortestPath {
	t.Helper()
	fwd, rev := c.g.csrPair()
	op := NewShortestPath(input, StaticAdjacency(fwd, rev, filterFor(fwd, c.fc)), c.dir, 0, 1).
		WithHopBounds(c.min, c.max)
	if c.fc.admits != nil {
		op.WithTypeFilter("K")
	}
	if c.elem != nil {
		node, rel := c.elem.preds()
		op.WithPathPredicate(func(Row) (bool, error) { return true, nil }).
			WithElementPredicates(node, rel, nil).
			WithRowInvariantElementPredicates()
	}
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return op
}

func (c *treeCfg) asp(t *testing.T, input Operator) *AllShortestPaths {
	t.Helper()
	fwd, rev := c.g.csrPair()
	op := NewAllShortestPaths(input, StaticAdjacency(fwd, rev, filterFor(fwd, c.fc)), c.dir, 0, 1).
		WithHopBounds(c.min, c.max)
	if c.fc.admits != nil {
		op.WithTypeFilter("K")
	}
	if c.elem != nil {
		node, rel := c.elem.preds()
		op.WithPathPredicate(func(Row) (bool, error) { return true, nil }).
			WithElementPredicates(node, rel, nil).
			WithRowInvariantElementPredicates()
	}
	if err := op.Init(context.Background()); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return op
}

// treeRandomGraph builds a small random multigraph (parallel edges and
// self-loops allowed).
func treeRandomGraph(rng *rand.Rand, n, m int) biTestGraph {
	g := biTestGraph{n: n}
	for range m {
		g.edges = append(g.edges, [2]int{rng.IntN(n), rng.IntN(n)})
	}
	return g
}

// anchoredRows returns the rows of one run: (r, d) for every d when
// srcAnchored, (s, r) for every s otherwise, the anchor itself included.
func anchoredRows(n int, r uint64, srcAnchored bool) []Row {
	rows := make([]Row, 0, n)
	for i := range n {
		x := uint64(i)
		if srcAnchored {
			rows = append(rows, Row{expr.IntegerValue(int64(r)), expr.IntegerValue(int64(x))})
		} else {
			rows = append(rows, Row{expr.IntegerValue(int64(x)), expr.IntegerValue(int64(r))})
		}
	}
	return rows
}

func pathKey(v expr.Value) string { return v.String() }

func TestShortestPathTree_Differential(t *testing.T) {
	dirs := []Direction{DirOut, DirIn, DirBoth}
	bounds := [][2]int{{1, shortestNoMaxHops}, {0, shortestNoMaxHops}, {0, 0}, {1, 2}, {1, 3}}
	var forwardTreeRows, backwardTreeRows int
	for seed := uint64(1); seed <= 12; seed++ {
		rng := rand.New(rand.NewPCG(seed, 3320)) //nolint:gosec // G404: seeded test-graph generator
		n := 5 + rng.IntN(4)
		g := treeRandomGraph(rng, n, n+rng.IntN(2*n))
		elems := []*treeElem{nil, {
			nodes: map[uint64]bool{uint64(rng.IntN(n)): true},
			rels:  map[uint64]bool{uint64(rng.IntN(len(g.edges))): true},
		}}
		for _, dir := range dirs {
			for _, fc := range biFilterCases {
				for _, b := range bounds {
					for ei, el := range elems {
						cfg := treeCfg{g: g, dir: dir, fc: fc, min: b[0], max: b[1], elem: el}
						for r := range uint64(n) {
							for _, srcAnchored := range []bool{true, false} {
								name := fmt.Sprintf("seed=%d/dir=%d/%s/min=%d,max=%d/elem=%d/anchor=%d/src=%v",
									seed, dir, fc.name, b[0], b[1], ei, r, srcAnchored)
								fr, br := treeCheckRun(t, name, &cfg, r, srcAnchored)
								forwardTreeRows += fr
								backwardTreeRows += br
							}
						}
					}
				}
			}
		}
	}
	// The matrix must actually reach both tree orientations.
	if forwardTreeRows == 0 || backwardTreeRows == 0 {
		t.Fatalf("tree rows: forward %d, backward %d; both must be exercised", forwardTreeRows, backwardTreeRows)
	}
}

// treeCheckRun runs one anchored run through both operators and checks every
// row against the per-pair reference. It returns how many rows were answered by
// a forward and by a backward tree.
func treeCheckRun(t *testing.T, name string, cfg *treeCfg, r uint64, srcAnchored bool) (fwdRows, bwdRows int) {
	t.Helper()
	rows := anchoredRows(cfg.g.n, r, srcAnchored)
	fwdCSR, _ := cfg.g.csrPair()

	// shortestPath.
	in := &treeRows{rows: rows}
	op := cfg.sp(t, in)
	ref := cfg.sp(t, biNoInput{})
	var out Row
	got := map[[2]uint64]expr.Value{}
	for {
		ok, err := op.Next(&out)
		if err != nil {
			t.Fatalf("%s: shortestPath: %v", name, err)
		}
		if !ok {
			break
		}
		s, d, _ := extractEndpoints(out, 0, 1)
		got[[2]uint64{s, d}] = out[2]
		if op.anchor.active && s != d {
			if op.anchor.tree.backward {
				bwdRows++
			} else {
				fwdRows++
			}
		}
	}
	for i, row := range rows {
		s, d, _ := extractEndpoints(row, 0, 1)
		var (
			want  expr.Value
			found bool
			err   error
		)
		if cfg.elem != nil {
			want, found, err = ref.prunedShortestPath(s, d, row)
		} else {
			want, found, err = ref.bfsShortestPath(s, d)
		}
		if err != nil {
			t.Fatalf("%s: reference: %v", name, err)
		}
		g, ok := got[[2]uint64{s, d}]
		if ok != found {
			t.Fatalf("%s: row %d (%d,%d): found %v, per-pair found %v", name, i, s, d, ok, found)
		}
		if !found {
			continue
		}
		if pathLen(g) != pathLen(want) {
			t.Fatalf("%s: row %d (%d,%d): length %d, per-pair %d (%v vs %v)", name, i, s, d, pathLen(g), pathLen(want), g, want)
		}
		validatePath(t, fwdCSR, g, s, d, cfg.fc.admits)
		// A row answered by a forward tree carries the forward-only search's path.
		if s != d && srcAnchored && cfg.min <= 1 && (i > 0 || cfg.elem != nil || !ref.canBidirectional()) {
			var fw expr.Value
			if cfg.elem != nil {
				fw = want // the pruned per-pair route IS the forward search
			} else {
				fw, _, _ = ref.bfsShortestPathForward(s, d)
			}
			if pathKey(fw) != pathKey(g) {
				t.Fatalf("%s: row %d (%d,%d): path %v, forward-only per-pair %v", name, i, s, d, g, fw)
			}
		}
	}

	// allShortestPaths.
	ain := &treeRows{rows: rows}
	aop := cfg.asp(t, ain)
	aref := cfg.asp(t, biNoInput{})
	agot := map[[2]uint64][]string{}
	for {
		ok, err := aop.Next(&out)
		if err != nil {
			t.Fatalf("%s: allShortestPaths: %v", name, err)
		}
		if !ok {
			break
		}
		s, d, _ := extractEndpoints(out, 0, 1)
		k := [2]uint64{s, d}
		agot[k] = append(agot[k], pathKey(out[2]))
		validatePath(t, fwdCSR, out[2], s, d, cfg.fc.admits)
	}
	for _, row := range rows {
		s, d, _ := extractEndpoints(row, 0, 1)
		aref.inputRow = row
		want, err := aref.bfsAllShortest(s, d)
		if err != nil {
			t.Fatalf("%s: ASP reference: %v", name, err)
		}
		ws := make([]string, len(want))
		for i, w := range want {
			ws[i] = pathKey(w)
		}
		gs := agot[[2]uint64{s, d}]
		if !srcAnchored {
			slices.Sort(ws)
			gs = slices.Clone(gs)
			slices.Sort(gs)
		}
		if !slices.Equal(gs, ws) {
			t.Fatalf("%s: ASP (%d,%d):\n got %v\nwant %v", name, s, d, gs, ws)
		}
	}
	return fwdRows, bwdRows
}

// TestShortestPathTree_OneSearchPerRun pins the work shape of rmp #3320: a run
// of rows sharing an endpoint costs at most one BFS over the graph, not one
// search per row. On a ring of n nodes with n candidates per run, the slots read
// stay within two full passes over both CSRs (the first row's two-sided search
// plus one tree); the per-pair route reads on the order of n² slots.
func TestShortestPathTree_OneSearchPerRun(t *testing.T) {
	const n = 400
	g := biTestGraph{n: n}
	for i := range n {
		g.edges = append(g.edges, [2]int{i, (i + 1) % n})
	}
	bound := int64(2 * 2 * len(g.edges)) // two passes over the forward and reverse CSR
	for _, srcAnchored := range []bool{true, false} {
		for _, dir := range []Direction{DirOut, DirBoth} {
			cfg := treeCfg{g: g, dir: dir, min: 1, max: shortestNoMaxHops}
			rows := anchoredRows(n, 0, srcAnchored)

			op := cfg.sp(t, &treeRows{rows: rows})
			var out Row
			for {
				ok, err := op.Next(&out)
				if err != nil {
					t.Fatal(err)
				}
				if !ok {
					break
				}
			}
			if got := op.storageAccesses(); got > bound {
				t.Errorf("shortestPath dir=%d srcAnchored=%v: %d slots read for one run of %d rows, want <= %d",
					dir, srcAnchored, got, n, bound)
			}

			aop := cfg.asp(t, &treeRows{rows: rows})
			for {
				ok, err := aop.Next(&out)
				if err != nil {
					t.Fatal(err)
				}
				if !ok {
					break
				}
			}
			// A dst-rooted allShortestPaths tree is not used for DirOut; that run is
			// answered per pair by design.
			if !srcAnchored && dir == DirOut {
				continue
			}
			if got := aop.storageAccesses(); got > bound {
				t.Errorf("allShortestPaths dir=%d srcAnchored=%v: %d slots read for one run of %d rows, want <= %d",
					dir, srcAnchored, got, n, bound)
			}
		}
	}
}

// TestShortestPathTree_ResetOnInit pins that a re-Init (one per outer row under
// a CorrelatedApply) drops the tree: a second Init over a different snapshot
// must not answer from the first snapshot's tree.
func TestShortestPathTree_ResetOnInit(t *testing.T) {
	g1 := biTestGraph{n: 3, edges: [][2]int{{0, 1}, {1, 2}}}
	g2 := biTestGraph{n: 3, edges: [][2]int{{0, 2}}}
	rows := anchoredRows(3, 0, true)
	fwd1, rev1 := g1.csrPair()
	fwd2, rev2 := g2.csrPair()
	snap := 0
	src := func() (CSRAdjacency, CSRAdjacency, RelTypeAdmit) {
		if snap == 0 {
			return StaticAdjacency(fwd1, rev1, nil)()
		}
		return StaticAdjacency(fwd2, rev2, nil)()
	}
	op := NewShortestPath(&treeRows{rows: rows}, src, DirOut, 0, 1)
	lens := func() map[uint64]int {
		if err := op.Init(context.Background()); err != nil {
			t.Fatal(err)
		}
		got := map[uint64]int{}
		var out Row
		for {
			ok, err := op.Next(&out)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				return got
			}
			_, d, _ := extractEndpoints(out, 0, 1)
			got[d] = pathLen(out[2])
		}
	}
	if got := lens(); got[2] != 2 || got[1] != 1 {
		t.Fatalf("snapshot 1: %v", got)
	}
	snap = 1
	if got := lens(); got[2] != 1 || len(got) != 1 {
		t.Fatalf("snapshot 2 answered from a stale tree: %v", got)
	}
}
