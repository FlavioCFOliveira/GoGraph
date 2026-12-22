package cypherpaths

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
)

// segment is one relationship pattern of a chain: a fixed hop, or a variable-length
// one of lo to hi hops.
type segment struct {
	hop
	fixed  bool
	lo, hi int
	name   string
}

func (s segment) String() string {
	if s.fixed {
		return s.pattern(s.name, "")
	}
	return s.pattern(s.name, fmt.Sprintf("*%d..%d", s.lo, s.hi))
}

// randomChain draws a chain of one to four segments of either kind.
func randomChain(r *rand.Rand) []segment {
	chain := make([]segment, 1+r.IntN(4))
	for i := range chain {
		s := segment{hop: randomHop(r), fixed: r.IntN(2) == 0, lo: 1, hi: 1}
		if !s.fixed {
			s.lo = r.IntN(2)
			s.hi = s.lo + r.IntN(2)
		}
		if r.IntN(2) == 0 {
			s.name = fmt.Sprintf("r%d", i)
		}
		chain[i] = s
	}
	return chain
}

// chainPaths returns every match of chain from src as its nodes, a -1 and its arcs:
// the trails of each segment from where the one before ended, no arc twice in all.
func chainPaths(g *oracle.Graph[float64], src graph.NodeID, chain []segment) [][]int {
	var out [][]int
	var walk func(rest []segment, nodes, arcs []int)
	walk = func(rest []segment, nodes, arcs []int) {
		if len(rest) == 0 {
			out = append(out, slices.Concat(nodes, []int{-1}, arcs))
			return
		}
		s := rest[0]
		spec := &oracle.TrailSpec{Dir: s.dir, Types: s.types, Min: s.lo, Max: s.hi, Exclude: func(arc int) bool { return slices.Contains(arcs, arc) }}
		var trails [][2][]int
		oracle.Trails(g, graph.NodeID(nodes[len(nodes)-1]), spec, func(tr oracle.Trail) bool {
			ids := make([]int, 0, len(tr.Nodes))
			for _, n := range tr.Nodes[1:] {
				ids = append(ids, int(n))
			}
			trails = append(trails, [2][]int{ids, slices.Clone(tr.Arcs)})
			return true
		})
		for _, tr := range trails {
			walk(rest[1:], slices.Concat(nodes, tr[0]), slices.Concat(arcs, tr[1]))
		}
	}
	walk(chain, []int{int(src)}, nil)
	return out
}

// pathCells is a path value in the form of [chainPaths].
func (f *fixture) pathCells(v expr.Value) ([]int, error) {
	p, ok := v.(expr.PathValue)
	if !ok || len(p.Nodes) == 0 {
		return nil, fmt.Errorf("%v (%T) is not a path", v, v)
	}
	arcs, err := f.decodePath(v, graph.NodeID(p.Nodes[0].ID), graph.NodeID(p.Nodes[len(p.Nodes)-1].ID))
	if err != nil {
		return nil, err
	}
	var out []int
	for _, n := range p.Nodes {
		out = append(out, int(n.ID))
	}
	return slices.Concat(out, []int{-1}, arcs), nil
}

// mixedPaths compares named paths of fixed and variable-length hops in any order
// with the enumeration of their matches (rmp #3841).
func mixedPaths(t *testing.T, env *testfw.Env, f *fixture) int {
	r := env.Rand()
	e := f.engine(t, env, nil)
	compared := 0
	for range testfw.AtLeast(r, 8) {
		chain := randomChain(r)
		src := testfw.Pick(r, f.nodes())
		want := chainPaths(f.g, src, chain)
		var b strings.Builder
		for _, s := range chain {
			b.WriteString(s.String() + "()")
		}
		pattern := "p = (a)" + b.String()
		for _, stmt := range []string{
			"MATCH " + pattern + " WHERE id(a) = $s RETURN p, length(p)",
			"MATCH (q), " + pattern + " WHERE id(q) = $s AND id(a) = $s RETURN p, length(p)",
			"MATCH (a) WHERE id(a) = $s OPTIONAL MATCH " + pattern + " RETURN p, length(p)",
			"MATCH " + pattern + " WHERE id(a) = $s WITH p RETURN p, length(p)",
		} {
			rows, err := query(t.Context(), e, stmt, map[string]expr.Value{"s": integer(src)})
			if err != nil {
				t.Error(err)
				continue
			}
			if len(want) == 0 && strings.Contains(stmt, "OPTIONAL") {
				if len(rows) != 1 || !expr.IsNull(rows[0][0]) || !expr.IsNull(rows[0][1]) {
					t.Errorf("%s, s=%d: rows %v, want one null", stmt, src, rows)
				}
				compared++
				continue
			}
			got := make([][]int, 0, len(rows))
			for _, row := range rows {
				cells, err := f.pathCells(row[0])
				if err != nil {
					t.Errorf("%s, s=%d: %v", stmt, src, err)
					continue
				}
				if hops := len(cells) - slices.Index(cells, -1) - 1; row[1] != expr.Value(expr.IntegerValue(int64(hops))) {
					t.Errorf("%s, s=%d: length %v of %v", stmt, src, row[1], row[0])
				}
				got = append(got, cells)
			}
			if err := oracle.SameBag(want, got); err != nil {
				t.Errorf("%s, s=%d: %v", stmt, src, err)
			}
			compared++
		}
	}
	return compared
}

// boundRelationships matches a relationship bound by an earlier clause again, in
// every direction, in a clause and in a subquery (rmp #3842).
func boundRelationships(t *testing.T, env *testfw.Env, f *fixture) int {
	r := env.Rand()
	e := f.engine(t, env, func(o *cypher.EngineOptions) { o.DisableAdjacencyCountRewrites = r.IntN(2) == 0 })
	if len(f.g.Arcs) == 0 {
		return 1 // nothing to bind
	}
	compared := 0
	for range testfw.AtLeast(r, 4) {
		k := r.IntN(len(f.g.Arcs))
		next := segment{hop: randomHop(r), fixed: true, lo: 1, hi: 1}
		for _, dir := range []oracle.Direction{oracle.Outgoing, oracle.Incoming, oracle.Both} {
			bound := hop{dir: dir}.pattern("r", "")
			ends, longer := 0, 0
			for _, a := range f.g.Arcs[k : k+1] {
				for _, end := range [][2]graph.NodeID{{a.From, a.To}, {a.To, a.From}} {
					reversed := end[0] != a.From || end[1] != a.To
					if reversed && dir == oracle.Outgoing || !reversed && a.From != a.To && dir == oracle.Incoming {
						continue
					}
					ends++
					oracle.Trails(f.g, end[1], &oracle.TrailSpec{Dir: next.dir, Types: next.types, Min: 1, Max: 1, Exclude: func(arc int) bool { return arc == k }},
						func(oracle.Trail) bool { longer++; return true })
					if a.From == a.To {
						break // a loop has one orientation
					}
				}
			}
			for body, want := range map[string]int{
				"()" + bound + "()": ends, "(x)" + bound + "(y)": ends, "()" + bound + "()" + next.String() + "()": longer,
			} {
				for _, stmt := range []string{
					"MATCH ()-[r]->() WHERE id(r) = $r MATCH " + body + " RETURN count(*)",
					"MATCH ()-[r]->() WHERE id(r) = $r WITH r MATCH " + body + " RETURN count(*)",
					"MATCH ()-[r]->() WHERE id(r) = $r RETURN count{ " + body + " }",
				} {
					rows, err := query(t.Context(), e, stmt, map[string]expr.Value{"r": expr.IntegerValue(int64(f.ls.Rels[k]))})
					if err != nil {
						t.Error(err)
						continue
					}
					if len(rows) != 1 || rows[0][0] != expr.Value(expr.IntegerValue(int64(want))) {
						t.Errorf("%s, r=arc %d %v: %v, want %d", stmt, k, f.g.Arcs[k], rows, want)
					}
					compared++
				}
			}
		}
	}
	return compared
}
