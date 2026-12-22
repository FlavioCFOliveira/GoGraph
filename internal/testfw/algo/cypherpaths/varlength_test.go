package cypherpaths

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
)

// relList turns a list of relationship values into arc indexes.
func (f *fixture) relList(v expr.Value) ([]int, error) {
	list, ok := v.(expr.ListValue)
	if !ok {
		return nil, fmt.Errorf("%v (%T) is not a list", v, v)
	}
	out := []int{}
	for _, c := range list {
		rel, ok := c.(expr.RelationshipValue)
		if !ok {
			return nil, fmt.Errorf("%v (%T) is not a relationship", c, c)
		}
		k, err := f.relArc(rel)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, nil
}

// bounds draws a length range [lo, hi] with hi at most depth, sometimes empty.
func bounds(r *rand.Rand, depth int) (lo, hi int) {
	lo, hi = r.IntN(4), testfw.IntBetween(r, 0, depth)
	if lo > hi && r.IntN(4) > 0 {
		lo, hi = hi, lo
	}
	return lo, hi
}

func TestVarLengthStatements(t *testing.T) {
	testfw.Begin(t)
	eachStore(t, 1, 12, func(t *testing.T, env *testfw.Env, f *fixture) int {
		pruned := f.engine(t, env, func(o *cypher.EngineOptions) { o.DisableVarLengthPruning = false })
		plain := f.engine(t, env, func(o *cypher.EngineOptions) { o.DisableVarLengthPruning = true })
		return checkVarLength(t, env.Rand(), f, pruned, plain, testfw.AtLeast(env.Rand(), 8))
	})
}

func checkVarLength(t *testing.T, r *rand.Rand, f *fixture, pruned, plain *cypher.Engine, rounds int) int {
	t.Helper()
	compared := 0
	rows := func(e *cypher.Engine, stmt string, src graph.NodeID) [][]expr.Value {
		out, err := query(t.Context(), e, stmt, map[string]expr.Value{"s": integer(src)})
		if err != nil {
			t.Error(err)
		}
		return out
	}
	number := func(v expr.Value) int {
		n, ok := v.(expr.IntegerValue)
		if !ok {
			t.Errorf("%v (%T) is not an integer", v, v)
		}
		return int(n)
	}
	for range rounds {
		h := randomHop(r)
		lo, hi := bounds(r, f.depth)
		src := testfw.Pick(r, f.nodes())
		pattern := h.pattern("r", fmt.Sprintf("*%d..%d", lo, hi))
		fail := func(stmt string, err error) { t.Errorf("%s, s=%d: %v", stmt, src, err) }

		// Every trail, as (endpoint, relationships).
		all := h.trails(f.g, src, lo, hi, nil)
		want := make([][]int, 0, len(all))
		ends := map[int]bool{}
		for _, tr := range all {
			end := int(tr.Nodes[len(tr.Nodes)-1])
			want = append(want, append([]int{end}, tr.Arcs...))
			ends[end] = true
		}
		stmt := "MATCH (a)" + pattern + "(b) WHERE id(a) = $s RETURN id(b), r"
		answer := rows(plain, stmt, src)
		got := make([][]int, 0, len(answer))
		for _, row := range answer {
			arcs, err := f.relList(row[1])
			if err != nil {
				fail(stmt, err)
			}
			got = append(got, append([]int{number(row[0])}, arcs...))
		}
		if err := oracle.SameBag(want, got); err != nil {
			fail(stmt, err)
		}

		// The distinct endpoints, with the endpoint-pruning search and without.
		stmt = "MATCH (a)" + h.pattern("", fmt.Sprintf("*%d..%d", lo, hi)) + "(b) WHERE id(a) = $s RETURN DISTINCT b"
		for name, e := range map[string]*cypher.Engine{"pruning": pruned, "enumerating": plain} {
			seen := map[int]bool{}
			for _, row := range rows(e, stmt, src) {
				node, ok := row[0].(expr.NodeValue)
				if !ok || seen[int(node.ID)] || !ends[int(node.ID)] {
					fail(stmt, fmt.Errorf("%s: unexpected or repeated endpoint %v", name, row[0]))
				}
				seen[int(node.ID)] = true
			}
			if len(seen) != len(ends) {
				fail(stmt, fmt.Errorf("%s: %d endpoints, want %d", name, len(seen), len(ends)))
			}
		}
		compared += 3 + checkSiblings(t, f, plain, h, pattern, lo, hi, src)
	}
	return compared
}

// checkSiblings compares a variable-length pattern next to a fixed one in the
// same MATCH: no relationship may serve both (openCypher 9 §3.2.2).
func checkSiblings(t *testing.T, f *fixture, e *cypher.Engine, h hop, pattern string, lo, hi int, src graph.NodeID) int {
	t.Helper()
	want := [][]int{}
	for k, a := range f.g.Arcs {
		if a.From != src {
			continue
		}
		oracle.Trails(f.g, src, &oracle.TrailSpec{
			Dir: h.dir, Types: h.types, Min: lo, Max: hi, Exclude: func(arc int) bool { return arc == k },
		}, func(tr oracle.Trail) bool {
			want = append(want, append([]int{k, int(tr.Nodes[len(tr.Nodes)-1])}, tr.Arcs...))
			return true
		})
	}
	stmt := "MATCH (a)-[x]->(c), (a)" + pattern + "(b) WHERE id(a) = $s RETURN x, id(b), r"
	rows, err := query(t.Context(), e, stmt, map[string]expr.Value{"s": integer(src)})
	if err != nil {
		t.Error(err)
		return 0
	}
	got := [][]int{}
	for _, row := range rows {
		x, errX := f.relList(expr.ListValue{row[0]})
		arcs, errR := f.relList(row[2])
		end, ok := row[1].(expr.IntegerValue)
		if err := errors.Join(errX, errR); err != nil || !ok {
			t.Errorf("%s, s=%d: row %v: %v", stmt, src, row, err)
			return 0
		}
		got = append(got, append([]int{x[0], int(end)}, arcs...))
	}
	if err := oracle.SameBag(want, got); err != nil {
		t.Errorf("%s, s=%d: %v", stmt, src, err)
	}
	return 1
}

// caps are the traversal caps of an expansion; 0 is the default.
type caps struct{ row, query int }

// vleVariant is one implementation of the variable-length expansion.
type vleVariant struct {
	name  string
	build func(f *fixture, in exec.Operator, h hop, lo, hi int, excluded []int, c caps, prune bool) exec.Operator
	// slots counts the arcs the implementation reads at node v.
	slots func(f *fixture, h hop, v graph.NodeID) int
}

func varLengthVariants() []vleVariant {
	return []vleVariant{
		{
			name: "paged",
			build: func(f *fixture, in exec.Operator, h hop, lo, hi int, excluded []int, c caps, prune bool) exec.Operator {
				return exec.NewPagedVarLengthExpand(in, f.view, &exec.PagedVarLengthConfig{
					Types: h.typeNames(), ExcludedRelCols: excluded, MinHops: lo, MaxHops: hi, Direction: h.execDir(),
					MaxEdgesTraversed: c.row, MaxTotalEdgesTraversed: c.query, PruneToEndpoints: prune,
				})
			},
			// The cursor yields admitted relationships only, a self-loop once.
			slots: func(f *fixture, h hop, v graph.NodeID) int {
				n := 0
				for _, a := range f.g.Arcs {
					if h.admits(a.Type) && ((a.From == v && h.dir != oracle.Incoming) || (a.To == v && h.dir != oracle.Outgoing)) {
						n++
					}
				}
				return n
			},
		},
		{
			name: "in-memory",
			build: func(f *fixture, in exec.Operator, h hop, lo, hi int, excluded []int, c caps, prune bool) exec.Operator {
				return exec.NewVarLengthExpand(in, exec.StaticAdjacency(f.fwd, f.rev, f.admitted(h)), &exec.VarLengthConfig{
					EdgeType: h.filterName(), ExcludedRelCols: excluded, MinHops: lo, MaxHops: hi, Direction: h.execDir(),
					MaxEdgesTraversed: c.row, MaxTotalEdgesTraversed: c.query, PruneToEndpoints: prune,
				})
			},
			// Every slot of the runs is read before its type is tested, and an
			// undirected search reads a self-loop in both.
			slots: func(f *fixture, h hop, v graph.NodeID) int {
				n := 0
				for _, a := range f.g.Arcs {
					if a.From == v && h.dir != oracle.Incoming {
						n++
					}
					if a.To == v && h.dir != oracle.Outgoing {
						n++
					}
				}
				return n
			},
		},
	}
}

// TestVarLengthOperators judges both implementations on the same rows: every
// trail with its endpoint, shorter ones first for each source, no excluded
// relationship, and exactly the runs above a traversal cap refused.
func TestVarLengthOperators(t *testing.T) {
	testfw.Begin(t)
	eachStore(t, 1, 12, func(t *testing.T, env *testfw.Env, f *fixture) int {
		r, compared := env.Rand(), 0
		for range testfw.AtLeast(r, 8) {
			h := randomHop(r)
			lo, hi := bounds(r, f.depth)
			sources := []graph.NodeID{testfw.Pick(r, f.nodes()), testfw.Pick(r, f.nodes())}
			barred := r.IntN(len(f.g.Arcs))
			for _, v := range varLengthVariants() {
				compared += checkExpansion(t, f, v, h, lo, hi, sources, barred)
				compared += checkCaps(t, f, v, h, lo, hi, sources)
				if lo <= 1 {
					compared += checkPruned(t, f, v, h, lo, hi, sources[0])
				}
			}
		}
		// Whether an undirected cycle returns to the source is the hard case of the
		// pruned search, and rare among random rows: try every node.
		for _, src := range f.nodes() {
			h := randomHop(r)
			h.dir = oracle.Both
			if r.IntN(2) == 0 {
				h.types = nil
			}
			for _, v := range varLengthVariants() {
				compared += checkPruned(t, f, v, h, 1, testfw.IntBetween(r, 2, 4), src)
			}
		}
		return compared
	})
}

// sourceRows returns one row (source, relationship, index) per source.
func (f *fixture) sourceRows(sources []graph.NodeID, rel int) []exec.Row {
	rows := make([]exec.Row, 0, len(sources))
	for i, s := range sources {
		rows = append(rows, exec.Row{integer(s), expr.IntegerValue(int64(f.ls.Rels[rel])), expr.IntegerValue(int64(i))})
	}
	return rows
}

func checkExpansion(t *testing.T, f *fixture, v vleVariant, h hop, lo, hi int, sources []graph.NodeID, barred int) int {
	t.Helper()
	for _, exclude := range []bool{false, true} {
		var cols []int
		if exclude {
			cols = []int{1}
		}
		what := fmt.Sprintf("%s, %+v [%d, %d], sources %v, excluded arc %d: %t", v.name, h, lo, hi, sources, barred, exclude)
		want := [][]int{}
		for i, s := range sources {
			oracle.Trails(f.g, s, &oracle.TrailSpec{
				Dir: h.dir, Types: h.types, Min: lo, Max: hi, Exclude: func(k int) bool { return exclude && k == barred },
			}, func(tr oracle.Trail) bool {
				want = append(want, append([]int{i, int(tr.Nodes[len(tr.Nodes)-1])}, tr.Arcs...))
				return true
			})
		}
		rows, err := exec.Drain(t.Context(), v.build(f, &rowsOp{rows: f.sourceRows(sources, barred)}, h, lo, hi, cols, caps{}, false))
		if err != nil {
			t.Errorf("%s: %v", what, err)
			continue
		}
		got := make([][]int, 0, len(rows))
		last := make([]int, len(sources))
		for _, row := range rows {
			i, okI := row[2].(expr.IntegerValue)
			end, okE := row[4].(expr.IntegerValue)
			arcs, err := f.decodeList(row[3])
			if err != nil || !okI || !okE {
				t.Fatalf("%s: row %v: %v", what, row, err)
			}
			if len(arcs) < last[i] {
				t.Errorf("%s: a path of %d arcs follows one of %d", what, len(arcs), last[i])
			}
			last[i] = len(arcs)
			got = append(got, append([]int{int(i), int(end)}, arcs...))
		}
		if err := oracle.SameBag(want, got); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	return 2
}

// reads returns the number of arcs an expansion from src reads: those at the end
// of every trail that may still grow.
func (v vleVariant) reads(f *fixture, h hop, hi int, src graph.NodeID) int {
	if hi == 0 {
		return 0
	}
	n := 0
	for _, tr := range h.trails(f.g, src, 0, hi-1, nil) {
		n += v.slots(f, h, tr.Nodes[len(tr.Nodes)-1])
	}
	return n
}

// checkCaps runs with caps equal to the arcs read, which must succeed, and one
// below, which must fail.
func checkCaps(t *testing.T, f *fixture, v vleVariant, h hop, lo, hi int, sources []graph.NodeID) int {
	t.Helper()
	most, total := 0, 0
	for _, s := range sources {
		n := v.reads(f, h, hi, s)
		most, total = max(most, n), total+n
	}
	compared := 0
	for _, c := range []struct {
		caps   caps
		exceed bool
	}{{caps{row: most}, false}, {caps{row: most - 1}, true}, {caps{query: total}, false}, {caps{query: total - 1}, true}} {
		if c.caps.row <= 0 && c.caps.query <= 0 {
			continue // 0 selects the default cap
		}
		_, err := exec.Drain(t.Context(), v.build(f, &rowsOp{rows: f.sourceRows(sources, 0)}, h, lo, hi, nil, c.caps, false))
		if errors.Is(err, exec.ErrVarLenCapExceeded) != c.exceed || (!c.exceed && err != nil) {
			t.Errorf("%s, %+v [%d, %d], sources %v, caps %+v of %d and %d arcs: error %v, want exceeded %t",
				v.name, h, lo, hi, sources, c.caps, most, total, err, c.exceed)
		}
		compared++
	}
	return compared
}

// checkPruned requires the endpoint-pruning form to give, without a path, each
// endpoint of the trails of one arc or more once, and the source once more for
// the empty trail when lo is 0: the operator keeps the two apart because they
// differ in form, and the consumers it is planned under ignore multiplicity.
func checkPruned(t *testing.T, f *fixture, v vleVariant, h hop, lo, hi int, src graph.NodeID) int {
	t.Helper()
	var want []int
	for _, tr := range h.trails(f.g, src, 1, hi, nil) {
		want = append(want, int(tr.Nodes[len(tr.Nodes)-1]))
	}
	slices.Sort(want)
	want = slices.Compact(want)
	if lo == 0 {
		want = append(want, int(src))
		slices.Sort(want)
	}
	rows, err := exec.Drain(t.Context(), v.build(f, &rowsOp{rows: f.sourceRows([]graph.NodeID{src}, 0)}, h, lo, hi, nil, caps{}, true))
	if err != nil {
		t.Errorf("%s pruning, %+v [%d, %d], source %d: %v", v.name, h, lo, hi, src, err)
		return 0
	}
	var got []int
	for _, row := range rows {
		end, ok := row[4].(expr.IntegerValue)
		if !ok || row[3].Kind() != expr.KindNull {
			t.Errorf("%s pruning: row %v, want a null path and an endpoint", v.name, row)
		}
		got = append(got, int(end))
	}
	slices.Sort(got)
	if !slices.Equal(want, got) {
		t.Errorf("%s pruning, %+v [%d, %d], source %d: endpoints %v, want %v", v.name, h, lo, hi, src, got, want)
	}
	return 1
}
