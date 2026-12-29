package cypherpaths

import (
	"fmt"
	"math"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
)

// predicate is a condition of a path operator over a row that ends in a path list.
type predicate = func(exec.Row) (bool, error)

// condition is a WHERE over a path p, as text, as the reference reads it and as the
// operators take it. A nil node or rel admits every element; rest, when set, is on the
// whole path.
type condition struct {
	where     string
	keep      func(tr oracle.Trail) bool
	node, rel func(id uint64) bool
	rest      func(length int) bool
}

// conditions returns conditions that bar the node x or the relationship type typ.
func (f *fixture) conditions(x graph.NodeID, typ, least int) []condition {
	const onNode, onRel = "all(n IN nodes(p) WHERE id(n) <> $x)", "none(r IN relationships(p) WHERE type(r) = $t)"
	node := func(id uint64) bool { return id != uint64(x) }
	rel := func(id uint64) bool { return f.g.Arcs[f.arc[id]].Type != typ }
	nodes := func(tr oracle.Trail) bool { return !slices.Contains(tr.Nodes, x) }
	rels := func(tr oracle.Trail) bool {
		return !slices.ContainsFunc(tr.Arcs, func(k int) bool { return f.g.Arcs[k].Type == typ })
	}
	return []condition{
		{where: onNode, keep: nodes, node: node},
		{where: onRel, keep: rels, rel: rel},
		{where: onNode + " AND " + onRel, keep: func(tr oracle.Trail) bool { return nodes(tr) && rels(tr) }, node: node, rel: rel},
		{
			where: onNode + " AND length(p) >= $k", node: node, rest: func(n int) bool { return n >= least },
			keep: func(tr oracle.Trail) bool { return nodes(tr) && len(tr.Arcs) >= least },
		},
	}
}

// restrict gives c to op, one of the four shortest-path operators.
func (c condition) restrict(op exec.Operator) exec.Operator {
	list := func(row exec.Row) expr.ListValue { return row[len(row)-1].(expr.ListValue) }
	cell := func(row exec.Row, i int) uint64 { return uint64(list(row)[i].(expr.IntegerValue)) }
	var node, rel, rest predicate
	if c.node != nil {
		node = func(row exec.Row) (bool, error) { return c.node(cell(row, 0)), nil }
	}
	if c.rel != nil {
		rel = func(row exec.Row) (bool, error) { return c.rel(cell(row, 1)), nil }
	}
	if c.rest != nil {
		rest = func(row exec.Row) (bool, error) { return c.rest(len(list(row)) / exec.VLEHopStride), nil }
	}
	// The whole condition is only read after an error of a part, and none fails.
	whole := func(exec.Row) (bool, error) {
		return false, fmt.Errorf("the search was repeated without its conditions")
	}
	switch op := op.(type) {
	case *exec.PagedShortestPath:
		return op.WithPathPredicate(whole).WithElementPredicates(node, rel, rest)
	case *exec.PagedAllShortestPaths:
		return op.WithPathPredicate(whole).WithElementPredicates(node, rel, rest)
	case *exec.ShortestPath:
		return op.WithPathPredicate(whole).WithElementPredicates(node, rel, rest)
	case *exec.AllShortestPaths:
		return op.WithPathPredicate(whole).WithElementPredicates(node, rel, rest)
	}
	panic(fmt.Sprintf("cypherpaths: %T takes no condition", op))
}

// conditionedCycles compares the shortest paths from a node to itself under a condition,
// of the statements and of every operator, with a filter over all trails (rmp #4137).
func conditionedCycles(t *testing.T, env *testfw.Env, f *fixture) int {
	r, compared := env.Rand(), 0
	e := f.engine(t, env, nil)
	for range testfw.AtLeast(r, 4) {
		h, lo := randomHop(r), r.IntN(2)
		if r.IntN(2) == 0 {
			h.types = nil // more cycles
		}
		limit := f.depth + 1
		x, typ, least := testfw.Pick(r, f.nodes()), r.IntN(types), testfw.IntBetween(r, 2, limit)
		for _, c := range f.conditions(x, typ, least) {
			want := map[graph.NodeID][][]int{}
			for _, src := range f.nodes() {
				want[src] = firstLength(h.trails(f.g, src, lo, limit, func(tr oracle.Trail) bool {
					return tr.Nodes[len(tr.Nodes)-1] == src && c.keep(tr)
				}))
			}
			at := fmt.Sprintf("%+v [%d, %d] WHERE %s, x=%d t=%d k=%d", h, lo, limit, c.where, x, typ, least)
			for i, variants := range [][]variant{shortestVariants(), allShortestVariants()} {
				fn := functions()[i]
				compared += f.judgeCycleOperators(t, fn, variants, h, lo, limit, c, want, at)
				params := map[string]expr.Value{
					"x": integer(x), "t": expr.StringValue(oracle.TypeName(typ)), "k": expr.IntegerValue(int64(least)),
				}
				compared += f.judgeCycleStatement(t, e, fn, h, lo, limit, c, params, want, at)
			}
		}
	}
	return compared
}

func (f *fixture) judgeCycleOperators(t *testing.T, fn function, variants []variant, h hop, lo, hi int, c condition, want map[graph.NodeID][][]int, at string) int {
	t.Helper()
	pairs := make([][2]graph.NodeID, 0, len(want))
	for _, src := range f.nodes() {
		pairs = append(pairs, [2]graph.NodeID{src, src})
	}
	compared := 0
	for _, v := range variants {
		if v.usable != nil && !v.usable(h) {
			continue
		}
		got, err := f.answers(t.Context(), func(in exec.Operator) exec.Operator { return c.restrict(v.build(f, in, h, lo, hi)) }, pairs)
		if err != nil {
			t.Errorf("%s, %s, %s: %v", v.name, fn.name, at, err)
			continue
		}
		for i, p := range pairs {
			if err := fn.judge(want[p[0]], got[i]); err != nil {
				t.Errorf("%s, %s, %s, from %d: %v", v.name, fn.name, at, p[0], err)
			}
			compared++
		}
	}
	return compared
}

func (f *fixture) judgeCycleStatement(t *testing.T, e *cypher.Engine, fn function, h hop, lo, hi int, c condition, params map[string]expr.Value, want map[graph.NodeID][][]int, at string) int {
	t.Helper()
	stmt := fmt.Sprintf("MATCH (a) MATCH p = %s((a)%s(a)) WHERE %s RETURN id(a), p", fn.name, h.pattern("", fmt.Sprintf("*%d..%d", lo, hi)), c.where)
	rows, err := query(t.Context(), e, stmt, params)
	if err != nil {
		t.Error(err)
		return 0
	}
	got := map[graph.NodeID][][]int{}
	for _, row := range rows {
		id, ok := row[0].(expr.IntegerValue)
		if !ok {
			t.Fatalf("%s: id(a) is %v", stmt, row[0])
		}
		src := graph.NodeID(id)
		arcs, err := f.decodePath(row[1], src, src)
		if err != nil {
			t.Errorf("%s, from %d: %v", stmt, src, err)
		}
		got[src] = append(got[src], arcs)
	}
	for src, paths := range want {
		if err := fn.judge(paths, got[src]); err != nil {
			t.Errorf("statement, %s, %s, from %d: %v", fn.name, at, src, err)
		}
	}
	return len(want)
}

// TestConditionedCyclesOfDenseGraphs asks for cycles that no trail closes, or only a short one,
// where the admitted graph has more trails than a search may list (rmp #4137).
func TestConditionedCyclesOfDenseGraphs(t *testing.T) {
	const n = 30 // the node n-1 is barred, the node 0 the source
	arcs := func(first graph.NodeID) *oracle.Graph[float64] {
		g := &oracle.Graph[float64]{N: n}
		for u := first; u < n; u++ { // from each to every later one
			for v := u + 1; v < n; v++ {
				g.Arcs = append(g.Arcs, oracle.Arc[float64]{From: u, To: v, W: 1})
			}
		}
		return g
	}
	complete := arcs(0)
	pendant := arcs(1) // 0 hangs on 1 by one relationship, and on the barred node
	pendant.Arcs = append(pendant.Arcs, oracle.Arc[float64]{From: 0, To: 1, W: 1}, oracle.Arc[float64]{From: n - 1, To: 0, W: 1})
	for _, c := range []struct {
		name   string
		g      *oracle.Graph[float64]
		dir    oracle.Direction
		length int // of the shortest cycles, 0 for none
		all    int // how many
	}{
		{"directed without a cycle", complete, oracle.Outgoing, 0, 0},
		{"incoming without a cycle", complete, oracle.Incoming, 0, 0},
		{"directed cycle through a barred node", pendant, oracle.Outgoing, 0, 0},
		{"undirected pendant", pendant, oracle.Both, 0, 0},
		{"undirected triangles", complete, oracle.Both, 3, (n - 2) * (n - 3)}, // ordered pairs of the other nodes
	} {
		t.Run(c.name, func(t *testing.T) {
			env := testfw.Begin(t)
			f := load(t, env, c.g)
			src, barred := f.ls.ID[0], f.ls.ID[n-1] // the store numbers its nodes itself
			h := hop{dir: c.dir}
			for _, cond := range f.conditions(barred, types, 0)[:3] { // no arc has the barred type
				if cond.node == nil && c.g == pendant {
					continue // the barred node is what leaves no cycle
				}
				all := c.all
				if cond.node == nil && all > 0 {
					all = (n - 1) * (n - 2) // no node is barred
				}
				for i, variants := range [][]variant{shortestVariants(), allShortestVariants()} {
					want := min(all, 1)
					if i == 1 {
						want = all
					}
					for _, v := range variants {
						if v.usable != nil && !v.usable(h) {
							continue
						}
						got, err := f.answers(t.Context(), func(in exec.Operator) exec.Operator { return cond.restrict(v.build(f, in, h, 1, math.MaxInt)) }, [][2]graph.NodeID{{src, src}})
						if err != nil {
							t.Errorf("%s, %s, WHERE %s: %v", v.name, functions()[i].name, cond.where, err)
							continue
						}
						if len(got[0]) != want {
							t.Errorf("%s, %s, WHERE %s: %d paths, want %d", v.name, functions()[i].name, cond.where, len(got[0]), want)
						}
						for _, p := range got[0] {
							if len(p) != c.length {
								t.Errorf("%s, %s, WHERE %s: path %v, want %d relationships", v.name, functions()[i].name, cond.where, p, c.length)
							}
						}
					}
				}
			}
		})
	}
}
