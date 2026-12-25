package exec

// The two-sided search of shortestPath() returns the path of the one-sided one, hop by hop, and
// reads little more than it even when the target has very many relationships (rmp #4019).

import (
	"errors"
	"math/rand/v2"
	"reflect"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// bidirSearch returns a search over ps under c, closed at the end of the test.
func bidirSearch(t *testing.T, ps PagedSource, c treeConfig) *pagedPathSearch {
	t.Helper()
	s := newPagedPathSearch(ps, c.types, c.dir, 0, 1)
	s.minHops, s.maxHops = c.minHops, c.maxHops
	if err := s.begin(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.end)
	return &s
}

// bidirEdges draws a graph: few or many relationships, some nodes with very many, self-loops and
// parallel ones.
func bidirEdges(r *rand.Rand, n, m int) [][3]int {
	hub := 1 + r.IntN(n)
	edges := make([][3]int, 0, m)
	for range m {
		a, b := r.IntN(n), r.IntN(n)
		if r.IntN(3) == 0 {
			b = r.IntN(hub)
		}
		if r.IntN(3) == 0 {
			a, b = b, a
		}
		edges = append(edges, [3]int{a, b, r.IntN(3)})
		if r.IntN(8) == 0 {
			edges = append(edges, edges[len(edges)-1])
		}
	}
	return edges
}

func TestTwoSidedSearchEqualsOneSided_4019(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	types := []string{"A", "B", "C"}
	bad := errors.New("no value")
	var found, long, none, failed, taken int
	for range testfw.AtLeast(r, 12) {
		n := 8 + r.IntN(60)
		tg := newTreeGraph(t, n, bidirEdges(r, n, n/2+r.IntN(3*n)), types)
		for _, dir := range []Direction{DirOut, DirIn, DirBoth} {
			c := treeConfig{dir: dir, minHops: 1, maxHops: r.IntN(9)}
			if c.maxHops == 8 {
				c.maxHops = shortestNoMaxHops
			}
			if r.IntN(2) == 0 {
				c.types = [][]string{{"A"}, {"A", "C"}, {"B", "Z"}, {"Z"}}[r.IntN(4)]
			}
			if r.IntN(4) == 0 {
				c.minHops = 2
			}
			one, two := bidirSearch(t, tg.ps, c), bidirSearch(t, tg.ps, c)
			salt := r.Uint64()
			broken := r.Uint64N(6) == 0
			admits := func(share uint64) func(Row) (bool, error) {
				return func(row Row) (bool, error) {
					l := row[len(row)-1].(expr.ListValue)
					id := uint64(l[min(1, len(l)-1)].(expr.IntegerValue)) // the node, or the relationship of the hop
					h := (id ^ salt) * 0x9E3779B97F4A7C15 >> 32
					if broken && h%31 == 0 {
						return false, bad
					}
					return h%share != 0, nil
				}
			}
			plain := NewPagedShortestPath(nil, tg.ps, c.types, c.dir, 0, 1).WithHopBounds(c.minHops, c.maxHops)
			plain.s.t.src = tg.ps
			for range 120 {
				src, dst := tg.ids[r.IntN(n)], tg.ids[r.IntN(n)]
				if src == dst {
					continue
				}
				want, ok, err := one.bfsPair(src, dst, false)
				if err != nil {
					t.Fatal(err)
				}
				got, gotOK, err := two.twoSided(src, dst, false)
				if err != nil || gotOK != ok || !reflect.DeepEqual(got, want) {
					t.Fatalf("%v, %d to %d: two-sided %v, %v, %v\none-sided %v", c, src, dst, got, gotOK, err, want)
				}
				switch l, _ := want.(expr.ListValue); {
				case !ok:
					none++
				case len(l) > 1+2*VLEHopStride:
					long++
					fallthrough
				default:
					found++
				}
				if c.minHops > 1 {
					continue // the operator searches exhaustively there
				}
				one.elem, two.elem = newElemFilter(admits(9), admits(7), nil), newElemFilter(admits(9), admits(7), nil)
				one.elem.reset(nil)
				two.elem.reset(nil)
				if a, err := one.admitNode(src); err != nil || !a {
					continue
				}
				if a, err := one.admitNode(dst); err != nil || !a {
					continue
				}
				want, ok, err = one.bfsPair(src, dst, true)
				if err != nil {
					t.Fatal(err)
				}
				if got, gotOK, err = two.admittedPair(src, dst); err != nil {
					t.Fatal(err)
				}
				if two.elem.err != nil {
					failed++
				}
				if one.elem.err == nil && two.elem.err != nil {
					t.Fatalf("%v, %d to %d: error %v, the one-sided search has none", c, src, dst, two.elem.err)
				}
				// The one-sided search may fail at an element no shortest path needs.
				if one.elem.err == nil && (gotOK != ok || !reflect.DeepEqual(got, want)) {
					t.Fatalf("%v with conditions, %d to %d: two-sided %v, one-sided %v", c, src, dst, got, want)
				}
				if ok {
					taken++
				}
			}
		}
	}
	env.Logf("%d paths, %d of more than two hops, %d pairs without one, %d under conditions, %d errors", found, long, none, taken, failed)
	if long < 100 || none < 100 || taken < 100 {
		t.Errorf("%d long paths, %d pairs without a path, %d under conditions: the test shows little", long, none, taken)
	}
}

// TestShortestPathOverChangingSources_4019: rows whose source changes, repeats and returns get
// the path a search of the row alone gives, whichever of the searches answers them.
func TestShortestPathOverChangingSources_4019(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const n = 40
	tg := newTreeGraph(t, n, bidirEdges(r, n, 90), []string{"A", "B", "C"})
	for _, dir := range []Direction{DirOut, DirIn, DirBoth} {
		c := treeConfig{dir: dir, minHops: 1, maxHops: shortestNoMaxHops}
		rows := make([]Row, 0, 600)
		src := 0
		for range 600 {
			if r.IntN(3) == 0 {
				src = r.IntN(4) // the same few sources again and again
			}
			rows = append(rows, pairRow(tg.ids[src], tg.ids[r.IntN(n)]))
		}
		got, _ := runTreeOp(t, tg.ps, c, rows)
		for i, row := range rows {
			s, d, _ := extractEndpoints(row, 0, 1)
			if want := refPlain(t, tg.ps, c, s, d); !reflect.DeepEqual(got[i], want) {
				t.Fatalf("%v row %d (%d to %d): %v, want %v", c, i, s, d, got[i], want)
			}
		}
	}
}

// TestTwoSidedSearchWork_4019 bounds the relationships read: a small part of the one-sided search
// on a random graph, and never many times it, even when the target side is much the larger one.
func TestTwoSidedSearchWork_4019(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	c := treeConfig{dir: DirOut, minHops: 1, maxHops: shortestNoMaxHops}
	reads := func(tg treeGraph, pairs [][2]uint64) (one, two int64) {
		a, b := bidirSearch(t, tg.ps, c), bidirSearch(t, tg.ps, c)
		for _, p := range pairs {
			if _, _, err := a.bfsPair(p[0], p[1], false); err != nil {
				t.Fatal(err)
			}
			if _, _, err := b.twoSided(p[0], p[1], false); err != nil {
				t.Fatal(err)
			}
		}
		return a.t.reads, b.t.reads
	}
	const n = 2000
	var edges [][3]int
	for i := range n {
		for range 6 {
			edges = append(edges, [3]int{i, r.IntN(n), 0})
		}
	}
	tg := newTreeGraph(t, n, edges, []string{"E"})
	var pairs [][2]uint64
	for len(pairs) < 30 {
		if a, b := tg.ids[r.IntN(n)], tg.ids[r.IntN(n)]; a != b {
			pairs = append(pairs, [2]uint64{a, b})
		}
	}
	one, two := reads(tg, pairs)
	env.Logf("random graph: %d relationships read by the one-sided search, %d by the two-sided", one, two)
	if two*5 > one {
		t.Errorf("random graph: %d relationships read, the one-sided search reads %d", two, one)
	}

	// find returns the node with these numbers of incoming and outgoing relationships.
	find := func(tg treeGraph, in, out int) uint64 {
		tc := tg.ps.PagedKernel().RelTraversalCursor()
		defer tc.Close()
		for _, id := range tg.ids {
			degree := func(d Direction) (n int) {
				tc.Init(t.Context(), tg.ps.PagedSnapshot(), id, pagedDirection(d), nil)
				for tc.Next() {
					n++
				}
				return n
			}
			if degree(DirIn) == in && degree(DirOut) == out {
				return id
			}
		}
		t.Fatalf("no node with %d incoming and %d outgoing relationships", in, out)
		return 0
	}
	for _, sh := range []struct {
		name                        string
		length                      int // of the chain to the target
		atSource, perNode, atTarget int // leaves
		reached                     bool
		sourceOut, targetIn         int
	}{
		{"a target with 3,000 relationships", 12, 3000, 0, 3000, true, 3001, 3001},
		{"an unreachable target at the end of a chain", 1000, 2, 0, 0, false, 2, 2},
		{"leaves at each node of the way", 100, 100, 90, 91, true, 101, 92},
	} {
		// Node 0 is the source, 1 to length the way, whose last node is the target.
		edges, n := edges[:0], sh.length+1
		leaf := func() int { n++; return n - 1 }
		for i := range sh.length {
			if i > 0 || sh.reached {
				edges = append(edges, [3]int{i, i + 1, 0})
			}
			for range sh.perNode {
				if i > 0 {
					edges = append(edges, [3]int{leaf(), i, 0})
				}
			}
		}
		if !sh.reached {
			edges = append(edges, [3]int{sh.length - 1, sh.length, 0}) // once more, to tell the target from the leaves
		}
		for range sh.atSource {
			edges = append(edges, [3]int{0, leaf(), 0})
		}
		for range sh.atTarget {
			edges = append(edges, [3]int{leaf(), sh.length, 0})
		}
		tg := newTreeGraph(t, n, edges, []string{"E"})
		one, two := reads(tg, [][2]uint64{{find(tg, 0, sh.sourceOut), find(tg, sh.targetIn, 0)}})
		env.Logf("%s: %d relationships read by the one-sided search, %d by the two-sided", sh.name, one, two)
		// The path itself is read once more, at most one node of it for each level.
		if most := (1+bidirShare)*one + bidirMinReads + one + 1; two > most {
			t.Errorf("%s: %d relationships read, the one-sided search reads %d", sh.name, two, one)
		}
	}
}
