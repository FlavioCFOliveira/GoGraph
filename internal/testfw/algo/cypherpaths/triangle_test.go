package cypherpaths

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
)

// triangles returns every ordered triple of distinct arcs a→b→c→a whose second
// arc mid admits and whose third end admits.
func triangles(g *oracle.Graph[float64], mid, end hop) [][]int {
	out := [][]int{}
	for i, x := range g.Arcs {
		for j, y := range g.Arcs {
			if i == j || y.From != x.To || !mid.admits(y.Type) {
				continue
			}
			for k, z := range g.Arcs {
				if k != i && k != j && z.From == y.To && z.To == x.From && end.admits(z.Type) {
					out = append(out, []int{i, j, k})
				}
			}
		}
	}
	return out
}

// outgoing draws the types of an outgoing hop.
func outgoing(h hop) hop { h.dir = oracle.Outgoing; return h }

// TestTriangleStatements compares a cyclic pattern with and without the fused
// expand: both give every triangle, in the same order, and the plans show that
// the option took effect.
func TestTriangleStatements(t *testing.T) {
	testfw.Begin(t)
	eachStore(t, 1, 12, func(t *testing.T, env *testfw.Env, f *fixture) int {
		r, compared := env.Rand(), 0
		// Only the option under test differs between the engines: a drawn planner
		// option may change the order of rows.
		on := f.engine(t, env, func(o *cypher.EngineOptions) { *o = cypher.EngineOptions{EnableCyclicIntersect: true} })
		off := f.engine(t, env, func(o *cypher.EngineOptions) { *o = cypher.EngineOptions{} })
		for range testfw.AtLeast(r, 6) {
			mid, end := outgoing(randomHop(r)), outgoing(randomHop(r))
			forms := map[string]struct {
				stmt string
				want [][]int
			}{
				"triangle": {
					"MATCH (a)-[r1]->(b)" + mid.pattern("r2", "") + "(c)" + end.pattern("r3", "") + "(a) RETURN r1, r2, r3",
					triangles(f.g, mid, end),
				},
				"sibling": {
					"MATCH (a)-[r0]->(d), (a)-[r1]->(b)" + mid.pattern("r2", "") + "(c)" + end.pattern("r3", "") + "(a) RETURN r1, r2, r3, r0",
					withSibling(f.g, triangles(f.g, mid, end)),
				},
			}
			for name, form := range forms {
				var answers [2][][]int
				for i, e := range []*cypher.Engine{on, off} {
					rows, err := query(t.Context(), e, form.stmt, nil)
					if err != nil {
						t.Error(err)
						continue
					}
					answers[i] = [][]int{}
					for _, row := range rows {
						arcs, err := f.relList(expr.ListValue(row))
						if err != nil {
							t.Fatalf("%s: %v", form.stmt, err)
						}
						answers[i] = append(answers[i], arcs)
					}
					if err := oracle.SameBag(form.want, answers[i]); err != nil {
						t.Errorf("%s, fused %t: %v", form.stmt, i == 0, err)
					}
				}
				if ordered(end) {
					if err := oracle.Identical(answers[1], answers[0]); err != nil {
						t.Errorf("%s: the fused expand changes the order of rows: %v", form.stmt, err)
					}
				}
				if name == "triangle" && (!plans(t, on, form.stmt) || plans(t, off, form.stmt)) {
					t.Errorf("%s: fused plan with the option %t, without it %t", form.stmt, plans(t, on, form.stmt), plans(t, off, form.stmt))
				}
				compared += 3
			}
		}
		return compared
	})
}

// ordered reports whether the paged fused expand keeps the order of rows of the
// expands it replaces for a closing hop. With several types it does not:
// TestTriangleOrderAcrossTypes.
func ordered(end hop) bool { return len(end.types) == 1 }

// TestTriangleOrderAcrossTypes closes one triangle by two parallel relationships
// whose creation order is not the order of their types.
// cypher.EngineOptions.EnableCyclicIntersect documents an identical order.
func TestTriangleOrderAcrossTypes(t *testing.T) {
	env := testfw.Begin(t)
	testfw.AwaitsFix(t, "rmp #3821: the paged fused cyclic expand reorders closing relationships of different types")
	f := load(t, env, &oracle.Graph[float64]{N: 3, Target: 2, Arcs: []oracle.Arc[float64]{
		{From: 0, To: 1}, {From: 1, To: 2}, {From: 2, To: 0}, {From: 2, To: 0}, {From: 2, To: 0}, {From: 2, To: 0}, {From: 2, To: 0}, {From: 2, To: 0},
	}})
	const stmt = "MATCH (a)-[r1]->(b)-[r2]->(c)-[r3]->(a) RETURN r1, r2, r3"
	var answers [2][][]expr.Value
	for i, on := range []bool{false, true} {
		rows, err := query(t.Context(), f.engine(t, env, func(o *cypher.EngineOptions) { *o = cypher.EngineOptions{EnableCyclicIntersect: on} }), stmt, nil)
		if err != nil {
			t.Fatal(err)
		}
		answers[i] = rows
	}
	if err := oracle.Identical(answers[0], answers[1]); err != nil {
		t.Errorf("%s: the fused expand changes the order of rows: %v (types %v)", stmt, err, arcTypes(f.g))
	}
}

// withSibling extends each triangle at a by every other arc out of a.
func withSibling(g *oracle.Graph[float64], triangles [][]int) [][]int {
	out := [][]int{}
	for _, tri := range triangles {
		for k, a := range g.Arcs {
			if a.From == g.Arcs[tri[0]].From && !slices.Contains(tri, k) {
				out = append(out, append(slices.Clone(tri), k))
			}
		}
	}
	return out
}

// plans reports whether the plan of a statement holds the fused cyclic expand.
func plans(t *testing.T, e *cypher.Engine, stmt string) bool {
	t.Helper()
	res, err := e.Run(t.Context(), "EXPLAIN "+stmt, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Close()
	var holds func(n *exec.PlanNode) bool
	holds = func(n *exec.PlanNode) bool {
		if n == nil {
			return false
		}
		if n.Name == "ExpandIntersect" || n.Name == "PagedExpandIntersect" {
			return true
		}
		for i := range n.Children {
			if holds(&n.Children[i]) {
				return true
			}
		}
		return false
	}
	return holds(res.Plan())
}

// triangleVariant closes the pairs (a, b) of its input rows (a, b, relationship)
// to triangles, emitting b, r2, c, c, r3, a after each row; rel lists the input
// columns of relationships to avoid.
type triangleVariant struct {
	name  string
	build func(f *fixture, in exec.Operator, mid, end hop, rel []int) exec.Operator
	// fuses names the variant whose sequence of rows this one must repeat.
	fuses string
}

func triangleVariants() []triangleVariant {
	paged := func(seek bool) func(f *fixture, in exec.Operator, mid, end hop, rel []int) exec.Operator {
		return func(f *fixture, in exec.Operator, mid, end hop, rel []int) exec.Operator {
			open := exec.NewPagedExpand(in, f.view, exec.PagedExpandConfig{Types: mid.typeNames(), RelCols: rel, InputCol: 1, Direction: exec.DirOut})
			// The middle hop appended b, r2 and c in columns 3 to 5.
			return exec.NewPagedExpand(open, f.view, exec.PagedExpandConfig{
				Types: end.typeNames(), RelCols: append(slices.Clone(rel), 4), InputCol: 5, Direction: exec.DirOut,
			}).WithExpandInto(0).WithExpandIntoSeek(seek)
		}
	}
	return []triangleVariant{
		{name: "paged expands", build: paged(true)},
		{name: "paged expands without seek", build: paged(false), fuses: "paged expands"},
		{name: "paged fused", fuses: "paged expands", build: func(f *fixture, in exec.Operator, mid, end hop, rel []int) exec.Operator {
			return exec.NewPagedExpandIntersect(in, f.view, &exec.PagedExpandIntersectConfig{
				MidTypes: mid.typeNames(), EndTypes: end.typeNames(), RelCols: rel, MidCol: 1, EndCol: 0,
			})
		}},
		{name: "in-memory expands", build: func(f *fixture, in exec.Operator, mid, end hop, rel []int) exec.Operator {
			open := exec.NewExpand(in, exec.StaticAdjacency(f.fwd, f.rev, f.admitted(mid)),
				exec.ExpandConfig{EdgeType: mid.filterName(), RelCols: rel, InputCol: 1, Direction: exec.DirOut})
			return exec.NewExpand(open, exec.StaticAdjacency(f.fwd, f.rev, f.admitted(end)),
				exec.ExpandConfig{EdgeType: end.filterName(), RelCols: append(slices.Clone(rel), 4), InputCol: 5, Direction: exec.DirOut}).WithExpandInto(0)
		}},
		{name: "in-memory fused", fuses: "in-memory expands", build: func(f *fixture, in exec.Operator, mid, end hop, rel []int) exec.Operator {
			return exec.NewExpandIntersect(in, exec.StaticIntersectAdjacency(f.fwd, f.rev, f.admitted(mid), f.admitted(end)), &exec.ExpandIntersectConfig{
				MidEdgeType: mid.filterName(), EndEdgeType: end.filterName(), RelCols: rel, MidCol: 1, EndCol: 0,
			})
		}},
	}
}

// TestTriangleOperators judges the fused operators and the two expands they
// replace on the same rows, one per arc a→b: every triangle on that arc, and
// for a fused operator the same sequence of rows as its expands.
func TestTriangleOperators(t *testing.T) {
	testfw.Begin(t)
	eachStore(t, 1, 12, func(t *testing.T, env *testfw.Env, f *fixture) int {
		r, compared := env.Rand(), 0
		in := make([]exec.Row, 0, len(f.g.Arcs))
		for i, a := range f.g.Arcs {
			in = append(in, exec.Row{integer(a.From), integer(a.To), expr.IntegerValue(int64(f.ls.Rels[i]))})
		}
		testfw.Shuffle(r, in)
		for range testfw.AtLeast(r, 6) {
			mid, end := outgoing(randomHop(r)), outgoing(randomHop(r))
			want := triangles(f.g, mid, end)
			answers := map[string][][]int{}
			for _, v := range triangleVariants() {
				rows, err := exec.Drain(t.Context(), v.build(f, &rowsOp{rows: in}, mid, end, []int{2}))
				if err != nil {
					t.Errorf("%s: %v", v.name, err)
					continue
				}
				got := make([][]int, 0, len(rows))
				for _, row := range rows {
					tri, err := f.triangle(row)
					if err != nil {
						t.Fatalf("%s: %v", v.name, err)
					}
					got = append(got, tri)
				}
				answers[v.name] = got
				if err := oracle.SameBag(want, got); err != nil {
					t.Errorf("%s, %v then %v: %v", v.name, mid.types, end.types, err)
				}
				if v.fuses != "" && (ordered(end) || !strings.HasPrefix(v.name, "paged fused")) {
					if err := oracle.Identical(answers[v.fuses], got); err != nil {
						t.Errorf("%s against %s, %v then %v: %v", v.name, v.fuses, mid.types, end.types, err)
					}
				}
				compared++
			}
		}
		return compared
	})
}

// triangle reads the arcs of a row a, b, r1, b, r2, c, c, r3, a.
func (f *fixture) triangle(row exec.Row) ([]int, error) {
	if len(row) != 9 {
		return nil, fmt.Errorf("row %v has %d cells, want 9", row, len(row))
	}
	cell := make([]uint64, len(row))
	for i, v := range row {
		n, ok := v.(expr.IntegerValue)
		if !ok {
			return nil, fmt.Errorf("cell %d of %v is %T", i, row, v)
		}
		cell[i] = uint64(n)
	}
	var out []int
	for _, leg := range [][3]int{{0, 2, 1}, {3, 4, 5}, {6, 7, 8}} {
		k, ok := f.arc[cell[leg[1]]]
		if !ok || uint64(f.g.Arcs[k].From) != cell[leg[0]] || uint64(f.g.Arcs[k].To) != cell[leg[2]] {
			return nil, fmt.Errorf("row %v: relationship %d does not lead from %d to %d", row, cell[leg[1]], cell[leg[0]], cell[leg[2]])
		}
		out = append(out, k)
	}
	if cell[1] != cell[3] || cell[5] != cell[6] || cell[8] != cell[0] {
		return nil, fmt.Errorf("row %v does not close", row)
	}
	return out, nil
}

// TestIntersector compares the k-way intersection with counting, for every
// supported number of ranges, each a window of a longer ordered run with
// repeated destinations.
func TestIntersector(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	var it csr.Intersector
	found := 0
	for k := 1; k <= csr.MaxIntersectWays; k++ {
		for range testfw.AtLeast(r, 60) {
			universe := testfw.IntBetween(r, 1, 40)
			ranges := make([]csr.Range, k)
			in := make([]int, universe)
			empty := false
			for i := range ranges {
				length := r.IntN(3 * universe)
				if r.IntN(3) > 0 {
					length += universe
				}
				run := make([]graph.NodeID, length)
				for j := range run {
					run[j] = graph.NodeID(r.IntN(universe))
				}
				slices.Sort(run)
				lo := r.IntN(length/8 + 1)
				hi := length - r.IntN(length/8+1)
				if hi < lo {
					hi = lo
				}
				ranges[i] = csr.Range{Edges: run, Start: uint64(lo), End: uint64(hi)}
				empty = empty || lo == hi
				for _, v := range slices.Compact(slices.Clone(run[lo:hi])) {
					in[v]++
				}
			}
			var want []graph.NodeID
			for v, n := range in {
				if n == k {
					want = append(want, graph.NodeID(v))
				}
			}
			var got []graph.NodeID
			if ok := it.Init(ranges); ok == empty {
				t.Errorf("%d ranges, one empty %t: Init reports %t", k, empty, ok)
			}
			for v, ok := it.Next(); ok; v, ok = it.Next() {
				got = append(got, v)
			}
			if _, again := it.Next(); again || !slices.Equal(want, got) {
				t.Errorf("%d ranges: %v (more after the end: %t), want %v in %v", k, got, again, want, ranges)
			}
			found += len(want)
		}
	}
	if found == 0 {
		t.Error("every intersection was empty")
	}
	one := csr.Range{Edges: []graph.NodeID{1}, End: 1}
	if it.Init(nil) || it.Init(slices.Repeat([]csr.Range{one}, csr.MaxIntersectWays+1)) {
		t.Error("Init accepts no range or too many")
	}
}
