package cypher_test

// shortest_path_bound_cycle_test.go — regression and differential gates for
// rmp #3322 and #3323.
//
//   - #3322: a shortestPath()/allShortestPaths() whose bound endpoint is written
//     on the RIGHT (`MATCH (a {..}) MATCH p = shortestPath((b:N)-[*]-(a))`) was
//     planned as a non-correlated Apply, so the search never saw a.
//   - #3323: the undirected allShortestPaths cycle search (start == end) emitted
//     only the 2-cycles pairing the FIRST parallel relationship with each other
//     one, dropping the rest on a multigraph.
//
// The differential gate compares every shape (bound left, right, both, cycle,
// optional) of both functions in every direction with an independent
// brute-force oracle: every relationship-unique walk (trail) between the two
// endpoints, enumerated in Go over the graph's relationship list. The engine's
// exhaustive search (#1786, forced by a whole-path predicate true for every
// path) is checked against the same oracle.

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// TestShortestPath_RightBoundEndpoint pins #3322 on a 3-node chain 0->1->2:
// the bound node a (id 2) written on the right must be the path's end.
func TestShortestPath_RightBoundEndpoint(t *testing.T) {
	t.Parallel()
	eng := scNewEng(t, true)
	scSeed(t, eng, `CREATE (:N {id: 0})-[:R]->(:N {id: 1})-[:R]->(:N {id: 2})`)
	for _, fn := range []string{"shortestPath", "allShortestPaths"} {
		for _, q := range []string{
			`MATCH (a:N {id: 2}) MATCH p = ` + fn + `((b:N)-[*..4]-(a))`,
			`MATCH (a:N {id: 2}), p = ` + fn + `((b:N)-[*..4]-(a))`,
			`MATCH (a:N {id: 2}) MATCH p = ` + fn + `((b:N)-[*..4]->(a))`,
			`MATCH (a:N {id: 2}) WITH a MATCH p = ` + fn + `((b:N)-[*..4]-(a))`,
			`MATCH (a:N {id: 2}) OPTIONAL MATCH p = ` + fn + `((b:N)-[*..4]-(a))`,
		} {
			rows := scRows(t, eng, q+` RETURN b.id AS b, [x IN nodes(p) | x.id] AS ns ORDER BY b`)
			got := make([]string, len(rows))
			for i, r := range rows {
				got[i] = sprintfV(r["b"]) + ":" + sprintfV(r["ns"])
			}
			want := []string{"0:[0, 1, 2]", "1:[1, 2]"}
			if !slices.Equal(got, want) {
				t.Errorf("%s:\ngot  %v\nwant %v", q, got, want)
			}
		}
	}
}

// TestAllShortestPaths_ParallelCycles pins #3323: three parallel relationships
// between x and y give six ordered 2-cycles from x (every ordered pair of
// distinct relationships), in both the undirected and the directed search.
func TestAllShortestPaths_ParallelCycles(t *testing.T) {
	t.Parallel()
	eng := scNewEng(t, true)
	scSeed(t, eng,
		`CREATE (x:N {id: 0}), (y:N {id: 1})
		 CREATE (x)-[:R]->(y), (x)-[:R]->(y), (y)-[:R]->(x)`)
	for _, tc := range []struct {
		pat  string
		want int
	}{
		{`-[*..4]-`, 6},  // 3 relationships, every ordered pair: 3*2
		{`-[*..4]->`, 2}, // 2 out, 1 back: 2*1
		{`<-[*..4]-`, 2}, // 1 in, 2 back: 1*2
	} {
		q := `MATCH (a:N {id: 0}) MATCH p = allShortestPaths((a)` + tc.pat + `(a))
			RETURN [r IN relationships(p) | id(r)] AS rs`
		rows := scRows(t, eng, q)
		seen := map[string]struct{}{}
		for _, r := range rows {
			seen[sprintfV(r["rs"])] = struct{}{}
		}
		if len(rows) != tc.want || len(seen) != tc.want {
			t.Errorf("%s: %d rows (%d distinct), want %d distinct 2-cycles: %v", q, len(rows), len(seen), tc.want, rows)
		}
	}
}

// TestShortestPath_CycleMaxHops pins the hop bound of the undirected cycle
// search (found by the #3323 differential): on a 5-node ring the only cycle has
// 5 hops, so `*..4` must return no cycle and `*..5` the ring.
func TestShortestPath_CycleMaxHops(t *testing.T) {
	t.Parallel()
	eng := scNewEng(t, true)
	scSeed(t, eng, `CREATE (n0:N {id: 0})-[:R]->(:N {id: 1})-[:R]->(:N {id: 2})-[:R]->(:N {id: 3})-[:R]->(:N {id: 4})-[:R]->(n0)`)
	for _, tc := range []struct {
		fn   string
		max  int
		want []string
	}{
		{"shortestPath", 4, nil},
		{"allShortestPaths", 4, nil},
		{"shortestPath", 5, []string{"5"}},
		{"allShortestPaths", 5, []string{"5", "5"}}, // both orientations
	} {
		q := fmt.Sprintf(`MATCH (a:N {id: 0}) MATCH p = %s((a)-[*..%d]-(a)) RETURN length(p) AS len`, tc.fn, tc.max)
		var got []string
		for _, r := range scRows(t, eng, q) {
			got = append(got, sprintfV(r["len"]))
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", q, got, tc.want)
		}
	}
}

// spGraph is the oracle's view of the stored graph.
type spGraph struct {
	propID map[int64]int64 // node id -> its id property
	rels   []spRel
}

type spRel struct {
	id, from, to int64
	typ          string
}

// spStep is one traversal of a relationship in a trail.
type spStep struct {
	rel, to int64
}

func spLoadGraph(t *testing.T, eng *cypher.Engine) spGraph {
	t.Helper()
	g := spGraph{propID: map[int64]int64{}}
	for _, r := range scRows(t, eng, `MATCH (n) RETURN id(n) AS n, n.id AS i`) {
		g.propID[int64(r["n"].(expr.IntegerValue))] = int64(r["i"].(expr.IntegerValue))
	}
	for _, r := range scRows(t, eng, `MATCH (x)-[r]->(y) RETURN id(x) AS x, id(r) AS r, id(y) AS y, type(r) AS t`) {
		g.rels = append(g.rels, spRel{
			id:   int64(r["r"].(expr.IntegerValue)),
			from: int64(r["x"].(expr.IntegerValue)),
			to:   int64(r["y"].(expr.IntegerValue)),
			typ:  string(r["t"].(expr.StringValue)),
		})
	}
	return g
}

// spPattern is one relationship pattern of the matrix and its oracle reading.
type spPattern struct {
	text       string
	dir        int // 1 out, -1 in, 0 both
	typ        string
	minH, maxH int
}

// shortest returns the signatures ("ns/rs" over node ids) of every shortest
// trail from s to t admitted by p.
func (g spGraph) shortest(p spPattern, s, t int64) []string {
	if s == t && p.minH == 0 {
		return []string{fmt.Sprintf("[%d]/[]", s)}
	}
	adj := map[int64][]spStep{}
	for _, r := range g.rels {
		if p.typ != "" && r.typ != p.typ {
			continue
		}
		if p.dir >= 0 {
			adj[r.from] = append(adj[r.from], spStep{rel: r.id, to: r.to})
		}
		// An undirected self-loop is one traversal, recorded above.
		if p.dir < 0 || (p.dir == 0 && r.from != r.to) {
			adj[r.to] = append(adj[r.to], spStep{rel: r.id, to: r.from})
		}
	}
	best := -1
	var out []string
	nodes := []int64{s}
	var rels []int64
	var walk func(at int64)
	walk = func(at int64) {
		if len(rels) >= max(p.minH, 1) && at == t {
			if best == -1 || len(rels) < best {
				best, out = len(rels), nil
			}
			if len(rels) == best {
				out = append(out, fmt.Sprintf("%v/%v", spList(nodes), spList(rels)))
			}
		}
		if len(rels) == p.maxH || (best != -1 && len(rels) >= best) {
			return
		}
		for _, st := range adj[at] {
			if slices.Contains(rels, st.rel) {
				continue
			}
			nodes, rels = append(nodes, st.to), append(rels, st.rel)
			walk(st.to)
			nodes, rels = nodes[:len(nodes)-1], rels[:len(rels)-1]
		}
	}
	walk(s)
	slices.Sort(out)
	return out
}

func spList(xs []int64) string {
	parts := make([]string, len(xs))
	for i, x := range xs {
		parts[i] = fmt.Sprint(x)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// spShape is one placement of the bound node a (id property i) in the query.
type spShape struct {
	name     string
	query    string // %[1]s fn, %[2]s pattern, %[3]d bound id
	optional bool
	left     bool // the path starts at a (else it ends at a)
}

var spShapes = []spShape{
	{"left", `MATCH (a:N {id: %[3]d}) MATCH p = %[1]s((a)%[2]s(b:N))`, false, true},
	{"right", `MATCH (a:N {id: %[3]d}) MATCH p = %[1]s((b:N)%[2]s(a))`, false, false},
	{"right-same-clause", `MATCH (a:N {id: %[3]d}), p = %[1]s((b:N)%[2]s(a))`, false, false},
	{"right-with", `MATCH (a:N {id: %[3]d}) WITH a MATCH p = %[1]s((b:N)%[2]s(a))`, false, false},
	{"right-optional", `MATCH (a:N {id: %[3]d}) OPTIONAL MATCH p = %[1]s((b:N)%[2]s(a))`, true, false},
	{"both-left", `MATCH (a:N {id: %[3]d}), (b:N) MATCH p = %[1]s((a)%[2]s(b))`, false, true},
	{"both-right", `MATCH (a:N {id: %[3]d}), (b:N) MATCH p = %[1]s((b)%[2]s(a))`, false, false},
	{"cycle", `MATCH (a:N {id: %[3]d}) MATCH p = %[1]s((a)%[2]s(a))`, false, true},
}

// TestShortestPath_BoundAndCycle_Differential runs the shape x function x
// pattern matrix over seeded random multigraphs (parallel relationships,
// anti-parallel pairs, self-loops) and compares every row with the oracle.
func TestShortestPath_BoundAndCycle_Differential(t *testing.T) {
	t.Parallel()
	patterns := []spPattern{
		{`-[*..4]->`, 1, "", 1, 4},
		{`<-[*..4]-`, -1, "", 1, 4},
		{`-[*..4]-`, 0, "", 1, 4},
		{`-[:R*0..3]-`, 0, "R", 0, 3},
	}
	// Two graph families: dense (6 nodes, 11 relationships, a parallel bundle
	// between ids 0 and 1, so short cycles through a bundle) and sparse
	// (7 nodes, 10 relationships, the bundle between ids 2 and 3, so longer
	// cycles whose interior crosses a bundle).
	families := []struct {
		nodes, edges, bx, by int
		seeds                []uint64
	}{
		{6, 11, 0, 1, []uint64{3322, 3323, 20261209}},
		{7, 10, 2, 3, []uint64{1, 2, 3, 4, 5, 6}},
	}
	cycleLens := map[string]bool{} // "dir/len" of oracle cycles exercised
	for _, fam := range families {
		for _, seed := range fam.seeds {
			rng := rand.New(rand.NewPCG(seed, seed)) //nolint:gosec // G404: seeded test-graph generator
			eng := scNewEng(t, true)
			for i := range fam.nodes {
				scSeed(t, eng, fmt.Sprintf("CREATE (:N {id: %d})", i))
			}
			for e := range fam.edges {
				x, y := rng.IntN(fam.nodes), rng.IntN(fam.nodes)
				if e%4 == 0 {
					x, y = fam.bx, fam.by // guarantee a parallel bundle
				}
				typ := []string{"R", "S"}[rng.IntN(2)]
				scSeed(t, eng, fmt.Sprintf("MATCH (x {id: %d}), (y {id: %d}) CREATE (x)-[:%s]->(y)", x, y, typ))
			}
			g := spLoadGraph(t, eng)
			byProp := map[int64]int64{}
			for id, prop := range g.propID {
				byProp[prop] = id
			}
			for _, pat := range patterns {
				for id := range g.propID {
					if sigs := g.shortest(pat, id, id); len(sigs) > 0 {
						cycleLens[fmt.Sprintf("%d/%d", pat.dir, strings.Count(strings.SplitN(sigs[0], "/", 2)[0], ","))] = true
					}
				}
			}
			for _, fn := range []string{"shortestPath", "allShortestPaths"} {
				for _, pat := range patterns {
					for _, shape := range spShapes {
						for i := range fam.nodes {
							spCheck(t, eng, g, byProp, seed, fn, pat, shape, i)
						}
					}
				}
			}
		}
	}
	// The matrix must reach 2-, 3- and 4-hop cycles, undirected and directed.
	for _, k := range []string{"0/2", "0/3", "0/4", "1/2", "1/3"} {
		if !cycleLens[k] {
			t.Errorf("no oracle cycle of dir/len %s exercised; have %v", k, cycleLens)
		}
	}
}

func spCheck(t *testing.T, eng *cypher.Engine, g spGraph, byProp map[int64]int64, seed uint64, fn string, pat spPattern, shape spShape, i int) {
	t.Helper()
	a := byProp[int64(i)]
	// Oracle: per pair (s, t) the sorted shortest trail signatures.
	want := map[string][]string{}
	others := []int64{a}
	if shape.name != "cycle" {
		others = others[:0]
		for id := range g.propID {
			others = append(others, id)
		}
	}
	for _, b := range others {
		s, e := b, a
		if shape.left {
			s, e = a, b
		}
		if sigs := g.shortest(pat, s, e); len(sigs) > 0 {
			want[fmt.Sprintf("%d>%d", s, e)] = sigs
		}
	}

	ret := ` RETURN p IS NULL AS pn, [x IN nodes(p) | id(x)] AS ns, [r IN relationships(p) | id(r)] AS rs`
	queries := []string{fmt.Sprintf(shape.query, fn, pat.text, i) + ret}
	if shape.name == "both-left" || shape.name == "cycle" {
		// The engine's exhaustive per-pair search (#1786) against the same oracle.
		queries = append(queries, fmt.Sprintf(shape.query, fn, pat.text, i)+" WHERE length(p) >= 0"+ret)
	}
	for _, q := range queries {
		name := fmt.Sprintf("seed=%d %s", seed, q)
		got := map[string][]string{}
		nulls := 0
		for _, r := range scRows(t, eng, q) {
			if r["pn"] == expr.BoolValue(true) {
				nulls++
				continue
			}
			ns, rs := sprintfV(r["ns"]), sprintfV(r["rs"])
			ids := strings.Split(strings.Trim(ns, "[]"), ", ")
			pair := ids[0] + ">" + ids[len(ids)-1]
			got[pair] = append(got[pair], ns+"/"+rs)
		}
		if shape.optional {
			if wantNull := len(want) == 0; wantNull != (nulls > 0) {
				t.Errorf("%s: %d null rows, oracle has %d pairs", name, nulls, len(want))
			}
		} else if nulls > 0 {
			t.Errorf("%s: %d null paths in a non-optional match", name, nulls)
		}
		for pair, sigs := range got {
			slices.Sort(sigs)
			ref, ok := want[pair]
			switch {
			case !ok:
				t.Errorf("%s: pair %s has no trail in the oracle, got %v", name, pair, sigs)
			case fn == "allShortestPaths" && !slices.Equal(sigs, ref):
				t.Errorf("%s: pair %s:\ngot    %v\noracle %v", name, pair, sigs, ref)
			case fn == "shortestPath" && (len(sigs) != 1 || !slices.Contains(ref, sigs[0])):
				t.Errorf("%s: pair %s: got %v, want one of %v", name, pair, sigs, ref)
			}
		}
		for pair, ref := range want {
			if _, ok := got[pair]; !ok {
				t.Errorf("%s: pair %s missing, oracle %v", name, pair, ref)
			}
		}
	}
}
