package cypherpaths

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
)

// function names a path function and judges its answer for one pair.
type function struct {
	name  string
	judge func(want, got [][]int) error
}

func functions() []function {
	return []function{{"shortestPath", judgeOne}, {"allShortestPaths", judgeAll}}
}

// bind binds a and b to the nodes $s and $d. One MATCH (a), (b) with both
// conditions would filter the product of all pairs of nodes.
const bind = "MATCH (a) WHERE id(a) = $s MATCH (b) WHERE id(b) = $d "

// quantifier draws the bounds of a shortest-path pattern: a lower bound of 0 or
// 1, equivalent between different nodes, and an upper one or none (-1).
func quantifier(r *rand.Rand) (text string, limit int) {
	low := testfw.Pick(r, []string{"", "0", "1"})
	if r.IntN(2) == 0 {
		if low == "" {
			return "*", -1
		}
		return "*" + low + "..", -1
	}
	limit = testfw.IntBetween(r, 1, 5)
	return fmt.Sprintf("*%s..%d", low, limit), limit
}

func TestShortestPathStatements(t *testing.T) {
	testfw.Begin(t)
	eachStore(t, 1, 12, func(t *testing.T, env *testfw.Env, f *fixture) int {
		return checkStatements(t, env.Rand(), f, f.engine(t, env, nil), testfw.AtLeast(env.Rand(), 6))
	})
}

// checkStatements runs rounds random statements of every form and returns the
// number of answers compared.
func checkStatements(t *testing.T, r *rand.Rand, f *fixture, e *cypher.Engine, rounds int) int {
	t.Helper()
	compared := 0
	for range rounds {
		h := randomHop(r)
		q, limit := quantifier(r)
		src := testfw.Pick(r, f.nodes())
		for _, fn := range functions() {
			compared += checkPair(t, f, e, fn, h, q, limit, src, testfw.Pick(r, f.nodes()))
			compared += checkFrom(t, f, e, fn, h, q, limit, src, f.targets(r))
			compared += checkPredicates(t, r, f, e, fn, h, src, testfw.Pick(r, f.nodes()))
		}
	}
	return compared
}

// checkPair compares the path between two bound nodes, as MATCH and as OPTIONAL
// MATCH, which gives a null path where MATCH gives no row.
func checkPair(t *testing.T, f *fixture, e *cypher.Engine, fn function, h hop, q string, limit int, src, dst graph.NodeID) int {
	t.Helper()
	if src == dst {
		return 0
	}
	want := h.shortest(f.g, src, dst, limit)
	params := map[string]expr.Value{"s": integer(src), "d": integer(dst)}
	for _, match := range []string{"MATCH", "OPTIONAL MATCH"} {
		stmt := fmt.Sprintf(bind+"%s p = %s((a)%s(b)) RETURN p", match, fn.name, h.pattern("", q))
		rows, err := query(t.Context(), e, stmt, params)
		if err != nil {
			t.Error(err)
			continue
		}
		if match != "MATCH" && len(want) == 0 {
			if len(rows) != 1 || rows[0][0].Kind() != expr.KindNull {
				t.Errorf("%s, s=%d d=%d: rows %v, want one null path", stmt, src, dst, rows)
			}
			continue
		}
		var got [][]int
		for _, row := range rows {
			arcs, err := f.decodePath(row[0], src, dst)
			if err != nil {
				t.Errorf("%s, s=%d d=%d: %v", stmt, src, dst, err)
			}
			got = append(got, arcs)
		}
		if err := fn.judge(want, got); err != nil {
			t.Errorf("%s, s=%d d=%d: %v", stmt, src, dst, err)
		}
	}
	return 2
}

// checkFrom compares the paths from one node to many: consecutive input rows
// share an endpoint, which the operators answer from one search.
func checkFrom(t *testing.T, f *fixture, e *cypher.Engine, fn function, h hop, q string, limit int, src graph.NodeID, targets []graph.NodeID) int {
	t.Helper()
	stmt := fmt.Sprintf("MATCH (a) WHERE id(a) = $s MATCH (b) WHERE id(b) IN $d MATCH p = %s((a)%s(b)) RETURN id(b), p, relationships(p)", fn.name, h.pattern("", q))
	list := make(expr.ListValue, len(targets))
	for i, v := range targets {
		list[i] = integer(v)
	}
	rows, err := query(t.Context(), e, stmt, map[string]expr.Value{"s": integer(src), "d": list})
	if err != nil {
		t.Error(err)
		return 0
	}
	got := map[graph.NodeID][][]int{}
	for _, row := range rows {
		id, ok := row[0].(expr.IntegerValue)
		if !ok {
			t.Fatalf("%s: id(b) is %v", stmt, row[0])
		}
		dst := graph.NodeID(id)
		arcs, err := f.decodePath(row[1], src, dst)
		if err != nil {
			t.Errorf("%s, s=%d: %v", stmt, src, err)
		}
		if rels, ok := row[2].(expr.ListValue); !ok || len(rels) != len(arcs) {
			t.Errorf("%s, s=%d: relationships(p) is %v on %v", stmt, src, row[2], row[1])
		}
		got[dst] = append(got[dst], arcs)
	}
	compared := 0
	for _, dst := range targets {
		if dst == src {
			continue
		}
		if err := fn.judge(h.shortest(f.g, src, dst, limit), got[dst]); err != nil {
			t.Errorf("%s, s=%d d=%d: %v", stmt, src, dst, err)
		}
		compared++
	}
	return compared
}

// checkPredicates compares searches with a predicate on the path, which returns
// the shortest trail that satisfies it: on the whole path (its length), on every
// relationship (its type) and on every node.
func checkPredicates(t *testing.T, r *rand.Rand, f *fixture, e *cypher.Engine, fn function, h hop, src, dst graph.NodeID) int {
	t.Helper()
	if src == dst {
		return 0
	}
	limit := f.depth
	least := testfw.IntBetween(r, 2, limit)
	barred := testfw.Pick(r, f.nodes())
	typ := r.IntN(types)
	forms := []struct {
		where string
		keep  func(tr oracle.Trail) bool
	}{
		{"length(p) >= $k", func(tr oracle.Trail) bool { return len(tr.Arcs) >= least }},
		{"none(r IN relationships(p) WHERE type(r) = $t)", func(tr oracle.Trail) bool {
			return !slices.ContainsFunc(tr.Arcs, func(k int) bool { return f.g.Arcs[k].Type == typ })
		}},
		{"all(n IN nodes(p) WHERE id(n) <> $x)", func(tr oracle.Trail) bool { return !slices.Contains(tr.Nodes, barred) }},
	}
	params := map[string]expr.Value{
		"s": integer(src), "d": integer(dst), "k": expr.IntegerValue(int64(least)), "x": integer(barred),
		"t": expr.StringValue(oracle.TypeName(typ)),
	}
	for _, form := range forms {
		stmt := fmt.Sprintf(bind+"MATCH p = %s((a)%s(b)) WHERE %s RETURN p",
			fn.name, h.pattern("", fmt.Sprintf("*..%d", limit)), form.where)
		rows, err := query(t.Context(), e, stmt, params)
		if err != nil {
			t.Error(err)
			continue
		}
		var got [][]int
		for _, row := range rows {
			arcs, err := f.decodePath(row[0], src, dst)
			if err != nil {
				t.Errorf("%s: %v", stmt, err)
			}
			got = append(got, arcs)
		}
		want := firstLength(h.trails(f.g, src, 1, limit, func(tr oracle.Trail) bool {
			return tr.Nodes[len(tr.Nodes)-1] == dst && form.keep(tr)
		}))
		if err := fn.judge(want, got); err != nil {
			t.Errorf("%s, s=%d d=%d k=%d x=%d t=%d: %v", stmt, src, dst, least, barred, typ, err)
		}
	}
	return len(forms)
}

// variant is one implementation of a path function over rows (src, dst, index).
type variant struct {
	name  string
	build func(f *fixture, in exec.Operator, h hop, lo, hi int) exec.Operator
	// usable reports the hops the implementation supports; nil means all.
	usable func(h hop) bool
}

// emptyReverse has no arc: an in-memory outgoing search given it cannot run its
// two-sided form and falls back to the forward search.
func emptyReverse(n int) *csr.CSR[float64] {
	return csr.FromArrays(make([]uint64, n+1), nil, []float64(nil), 0, 0)
}

func shortestVariants() []variant {
	memory := func(rev func(f *fixture) *csr.CSR[float64]) func(f *fixture, in exec.Operator, h hop, lo, hi int) exec.Operator {
		return func(f *fixture, in exec.Operator, h hop, lo, hi int) exec.Operator {
			op := exec.NewShortestPath(in, exec.StaticAdjacency(f.fwd, rev(f), f.admitted(h)), h.execDir(), 0, 1).WithHopBounds(lo, hi).WithOptional(true)
			if len(h.types) > 0 {
				op = op.WithTypeFilter(h.filterName())
			}
			return op
		}
	}
	return []variant{
		{name: "paged", build: func(f *fixture, in exec.Operator, h hop, lo, hi int) exec.Operator {
			return exec.NewPagedShortestPath(in, f.view, h.typeNames(), h.execDir(), 0, 1).WithHopBounds(lo, hi).WithOptional(true)
		}},
		{name: "in-memory", build: memory(func(f *fixture) *csr.CSR[float64] { return f.rev })},
		{
			name:   "in-memory forward",
			build:  memory(func(f *fixture) *csr.CSR[float64] { return emptyReverse(f.g.N) }),
			usable: func(h hop) bool { return h.dir == oracle.Outgoing },
		},
	}
}

func allShortestVariants() []variant {
	return []variant{
		{name: "paged", build: func(f *fixture, in exec.Operator, h hop, lo, hi int) exec.Operator {
			return exec.NewPagedAllShortestPaths(in, f.view, h.typeNames(), h.execDir(), 0, 1).WithHopBounds(lo, hi).WithOptional(true)
		}},
		{name: "in-memory", build: func(f *fixture, in exec.Operator, h hop, lo, hi int) exec.Operator {
			op := exec.NewAllShortestPaths(in, exec.StaticAdjacency(f.fwd, f.rev, f.admitted(h)), h.execDir(), 0, 1).WithHopBounds(lo, hi).WithOptional(true)
			if len(h.types) > 0 {
				op = op.WithTypeFilter(h.filterName())
			}
			return op
		}},
	}
}

// inputs returns the runs of endpoint pairs that select the searches of the
// operators: every pair alone in its own execution (the pair search), all
// targets of one source and all sources of one target (the shared tree, rooted
// at either end), and a shuffled mix.
func inputs(r *rand.Rand, nodes []graph.NodeID) map[string][][][2]graph.NodeID {
	at := testfw.Pick(r, nodes)
	from, into, mixed := make([][2]graph.NodeID, len(nodes)), make([][2]graph.NodeID, len(nodes)), make([][2]graph.NodeID, len(nodes))
	alone := make([][][2]graph.NodeID, len(nodes))
	for i, v := range nodes {
		from[i] = [2]graph.NodeID{at, v}
		into[i] = [2]graph.NodeID{v, at}
		mixed[i] = [2]graph.NodeID{testfw.Pick(r, nodes), testfw.Pick(r, nodes)}
		alone[i] = mixed[i : i+1]
	}
	return map[string][][][2]graph.NodeID{"alone": alone, "one source": {from}, "one target": {into}, "mixed": {mixed}}
}

// answers runs an operator over pairs and returns the decoded paths of each.
func (f *fixture) answers(ctx context.Context, op func(in exec.Operator) exec.Operator, pairs [][2]graph.NodeID) ([][][]int, error) {
	in := &rowsOp{}
	for i, p := range pairs {
		in.rows = append(in.rows, exec.Row{integer(p[0]), integer(p[1]), expr.IntegerValue(int64(i))})
	}
	rows, err := exec.Drain(ctx, op(in))
	if err != nil {
		return nil, err
	}
	out := make([][][]int, len(pairs))
	seen := make([]bool, len(pairs))
	for _, row := range rows {
		i, ok := row[2].(expr.IntegerValue)
		if !ok || len(row) != 4 {
			return nil, fmt.Errorf("row %v, want the input row and a path", row)
		}
		seen[i] = true
		if row[3].Kind() == expr.KindNull {
			continue
		}
		arcs, err := f.decodeList(row[3])
		if err != nil {
			return nil, err
		}
		out[i] = append(out[i], arcs)
	}
	if i := slices.Index(seen, false); i >= 0 {
		return nil, fmt.Errorf("no row for the pair %v", pairs[i])
	}
	return out, nil
}

// TestShortestPathOperators judges every implementation on the same rows. A pair
// of equal nodes, which openCypher does not settle, is only compared between
// implementations: equal lengths for one path, equal sets for all.
func TestShortestPathOperators(t *testing.T) {
	testfw.Begin(t)
	eachStore(t, 1, 12, func(t *testing.T, env *testfw.Env, f *fixture) int {
		r, compared := env.Rand(), 0
		for range testfw.AtLeast(r, 5) {
			h, lo, hi := randomHop(r), r.IntN(2), 0
			if r.IntN(2) == 0 {
				hi = testfw.IntBetween(r, 1, 5)
			}
			limit := hi
			if hi == 0 {
				limit = -1
			}
			for form, runs := range inputs(r, f.nodes()) {
				for i, variants := range [][]variant{shortestVariants(), allShortestVariants()} {
					fn := functions()[i]
					for _, pairs := range runs {
						compared += checkRun(t, f, fn, variants, h, lo, hi, limit, form, pairs)
					}
				}
			}
		}
		return compared
	})
}

func checkRun(t *testing.T, f *fixture, fn function, variants []variant, h hop, lo, hi, limit int, form string, pairs [][2]graph.NodeID) int {
	t.Helper()
	compared := 0
	var first [][][]int
	for _, v := range variants {
		if v.usable != nil && !v.usable(h) {
			continue
		}
		got, err := f.answers(t.Context(), func(in exec.Operator) exec.Operator { return v.build(f, in, h, lo, hi) }, pairs)
		if err != nil {
			t.Errorf("%s, %s, %+v [%d, %d], %s %v: %v", v.name, fn.name, h, lo, hi, form, pairs, err)
			continue
		}
		if first == nil {
			first = got
		}
		for i, p := range pairs {
			if p[0] != p[1] {
				err = fn.judge(h.shortest(f.g, p[0], p[1], limit), got[i])
			} else {
				err = sameLoops(fn, first[i], got[i])
			}
			if err != nil {
				t.Errorf("%s, %s, %+v [%d, %d], %s, %d→%d: %v", v.name, fn.name, h, lo, hi, form, p[0], p[1], err)
			}
			compared++
		}
	}
	return compared
}

// sameLoops compares two implementations' paths from a node to itself.
func sameLoops(fn function, a, b [][]int) error {
	if fn.name == "allShortestPaths" {
		return judgeAll(a, b)
	}
	if len(a) != len(b) || (len(a) == 1 && len(a[0]) != len(b[0])) {
		return fmt.Errorf("paths %v and %v differ in length", a, b)
	}
	return nil
}

// TestCancelledOperators requires every operator to report a cancelled context.
func TestCancelledOperators(t *testing.T) {
	env := testfw.Begin(t)
	f := load(t, env, oracle.Generate[float64](env.Rand(), oracle.DomainCyc, oracle.Spec{N: 8}))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	in := func() exec.Operator {
		return &rowsOp{rows: []exec.Row{{integer(f.g.Source), integer(f.g.Target), expr.IntegerValue(0)}}}
	}
	h := hop{dir: oracle.Outgoing}
	ops := map[string]exec.Operator{}
	for _, v := range shortestVariants() {
		ops["shortestPath "+v.name] = v.build(f, in(), h, 1, 0)
	}
	for _, v := range allShortestVariants() {
		ops["allShortestPaths "+v.name] = v.build(f, in(), h, 1, 0)
	}
	for _, v := range varLengthVariants() {
		ops["variable length "+v.name] = v.build(f, in(), h, 1, 3, nil, caps{}, false)
	}
	for _, v := range triangleVariants() {
		ops["triangle "+v.name] = v.build(f, in(), h, h, nil)
	}
	for name, op := range ops {
		if _, err := exec.Drain(ctx, op); !errors.Is(err, context.Canceled) {
			t.Errorf("%s: error %v, want context.Canceled", name, err)
		}
	}
	e := f.engine(t, env, nil)
	if _, err := query(ctx, e, "MATCH p = allShortestPaths((a)-[*]->(b)) RETURN p", nil); !errors.Is(err, context.Canceled) {
		t.Errorf("engine: error %v, want context.Canceled", err)
	}
}

// TestDetectors feeds the judges an engine that drops one of two equally short
// paths, one that returns a longer path and one that reports none.
func TestDetectors(t *testing.T) {
	env := testfw.Begin(t)
	g := &oracle.Graph[float64]{N: 4, Target: 3}
	for _, a := range [][2]graph.NodeID{{0, 1}, {1, 3}, {0, 2}, {2, 3}, {1, 2}} { // two routes of 2 arcs, one of 3
		g.Arcs = append(g.Arcs, oracle.Arc[float64]{From: a[0], To: a[1], W: 1})
	}
	f := load(t, env, g)
	src, dst := f.g.Source, f.g.Target
	h := hop{dir: oracle.Outgoing}
	want := h.shortest(f.g, src, dst, -1)
	if len(want) != 2 {
		t.Fatalf("%d shortest trails, want 2", len(want))
	}
	rows, err := query(t.Context(), f.engine(t, env, nil), bind+"MATCH p = allShortestPaths((a)-[*]->(b)) RETURN p",
		map[string]expr.Value{"s": integer(src), "d": integer(dst)})
	if err != nil {
		t.Fatal(err)
	}
	got := make([][]int, 0, len(rows))
	for _, row := range rows {
		arcs, err := f.decodePath(row[0], src, dst)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, arcs)
	}
	if err := judgeAll(want, got); err != nil {
		t.Fatalf("a correct answer is rejected: %v", err)
	}
	if judgeAll(want, got[:1]) == nil {
		t.Error("an answer without one of two shortest paths is accepted")
	}
	if judgeOne(want, nil) == nil {
		t.Error("a missing path is accepted")
	}
	long := h.trails(f.g, src, 3, 3, func(tr oracle.Trail) bool { return tr.Nodes[3] == dst })
	if len(long) != 1 || judgeOne(want, [][]int{long[0].Arcs}) == nil {
		t.Errorf("a path of three arcs is accepted (%d found)", len(long))
	}
}
