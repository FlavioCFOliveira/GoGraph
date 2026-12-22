package oracle

import (
	"fmt"
	"math"
	"math/rand/v2"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// The bipartite graph of a matching is the one search.HopcroftKarp documents:
// left vertices are the ids [0, nLeft), right vertices a separate copy of every
// id, and an arc u→v with u < nLeft joins left u and right v. Arcs leaving other
// ids are ignored.

// MaxMatching returns the size of a maximum matching by augmenting one left
// vertex at a time (Kuhn, Naval Res. Logist. Q. 2, 1955; Berge, PNAS 43, 1957).
func MaxMatching[W Weight](g *Graph[W], nLeft int) int {
	out := g.Out()
	matchR := make([]int, g.N)
	for i := range matchR {
		matchR[i] = -1
	}
	var augment func(u int, seen []bool) bool
	augment = func(u int, seen []bool) bool {
		for _, k := range out[u] {
			v := g.Arcs[k].To
			if seen[v] {
				continue
			}
			seen[v] = true
			if matchR[v] < 0 || augment(matchR[v], seen) {
				matchR[v] = u
				return true
			}
		}
		return false
	}
	size := 0
	for u := range nLeft {
		if augment(u, make([]bool, g.N)) {
			size++
		}
	}
	return size
}

// CheckMatching verifies a maximum matching. Validity: matchL and matchR are
// inverse on the matched pairs and [Unmatched] elsewhere, every matched pair is
// an arc, and size counts the pairs. Optimality: with Z the vertices reachable
// from the free left vertices by alternating paths, (L∖Z) ∪ (R∩Z) is a vertex
// cover of size edges (Kőnig 1931; Diestel Thm 2.1.1), and no matching is larger
// than a cover.
func CheckMatching[W Weight](g *Graph[W], nLeft int, matchL, matchR []graph.NodeID, size int) error {
	if len(matchL) != nLeft || len(matchR) != g.N {
		return fmt.Errorf("arrays of %d and %d entries for %d left and %d right vertices", len(matchL), len(matchR), nLeft, g.N)
	}
	pairs := 0
	for u, v := range matchL {
		if v == Unmatched {
			continue
		}
		if v >= nid(g.N) || matchR[v] != nid(u) {
			return fmt.Errorf("left %d is matched to %d, which is not matched back", u, v)
		}
		if !g.hasArc(nid(u), v) {
			return fmt.Errorf("matched pair %d–%d is not an arc", u, v)
		}
		pairs++
	}
	for v, u := range matchR {
		if u != Unmatched && (u >= nid(nLeft) || matchL[u] != nid(v)) {
			return fmt.Errorf("right %d is matched to %d, which is not matched back", v, u)
		}
	}
	if pairs != size {
		return fmt.Errorf("%d matched pairs, size %d", pairs, size)
	}
	left, right := make([]bool, nLeft), make([]bool, g.N) // Z
	out := g.Out()
	var reach func(u graph.NodeID)
	reach = func(u graph.NodeID) {
		if left[u] {
			return
		}
		left[u] = true
		for _, k := range out[u] {
			v := g.Arcs[k].To
			right[v] = true
			if matchR[v] != Unmatched {
				reach(matchR[v])
			}
		}
	}
	for u, v := range matchL {
		if v == Unmatched {
			reach(nid(u))
		}
	}
	cover := 0
	for _, z := range left {
		if !z {
			cover++
		}
	}
	for _, z := range right {
		if z {
			cover++
		}
	}
	for _, a := range g.Arcs {
		if a.From < nid(nLeft) && left[a.From] && !right[a.To] {
			return fmt.Errorf("arc %d→%d is not covered", a.From, a.To)
		}
	}
	if cover != size {
		return fmt.Errorf("size %d is not maximum: the alternating-path cover has %d vertices", size, cover)
	}
	return nil
}

// CostMatrix is an assignment problem: Cost is row-major, N rows by M columns.
type CostMatrix struct {
	N, M int
	Cost []float64
}

// RandomCosts draws an n×m matrix of dyadic costs k/2^j with |k| ≤ 2^20 and
// j ≤ 10, half of them small integers so that ties occur, negative ones
// included; every sum of up to 2^12 of them is exact.
func RandomCosts(r *rand.Rand, n, m int) *CostMatrix {
	c := &CostMatrix{N: n, M: m, Cost: make([]float64, n*m)}
	for i := range c.Cost {
		c.Cost[i] = dyadic[float64](r, 0, 1<<20, 10)
		if r.IntN(2) == 0 {
			c.Cost[i] = 0 - c.Cost[i] // 0 − 0 is +0
		}
	}
	return c
}

// BestAssignment returns the minimum total cost of assigning every row to a
// distinct column, N ≤ M, by trying every injection. Keep N ≤ 7 and M ≤ 8.
func BestAssignment(c *CostMatrix) float64 {
	used := make([]bool, c.M)
	best := math.Inf(1)
	var place func(row int, sum float64)
	place = func(row int, sum float64) {
		if row == c.N {
			best = min(best, sum)
			return
		}
		for col := range c.M {
			if !used[col] {
				used[col] = true
				place(row+1, sum+c.Cost[row*c.M+col])
				used[col] = false
			}
		}
	}
	place(0, 0)
	return best
}

// CheckAssignment verifies an optimal assignment: rowToCol is an injection into
// [0, M), total is the exact sum of the chosen costs, and no exchange lowers it.
// The last holds iff the residual graph — a free or exchanged column for every
// row — has no negative cycle, and the shortest-path potentials that prove it
// are an optimal dual solution (Ahuja, Magnanti and Orlin §9.3, §12.4).
func CheckAssignment(c *CostMatrix, rowToCol []int, total float64) error {
	if len(rowToCol) != c.N {
		return fmt.Errorf("%d rows assigned, want %d", len(rowToCol), c.N)
	}
	owner := make([]int, c.M)
	for j := range owner {
		owner[j] = -1
	}
	var sum float64
	for i, j := range rowToCol {
		if j < 0 || j >= c.M {
			return fmt.Errorf("row %d is assigned to column %d of %d", i, j, c.M)
		}
		if owner[j] >= 0 {
			return fmt.Errorf("column %d is assigned to rows %d and %d", j, owner[j], i)
		}
		owner[j] = i
		sum += c.Cost[i*c.M+j]
	}
	if sum != total {
		return fmt.Errorf("the chosen costs sum to %v, reported %v", sum, total)
	}
	// Rows are ids [0, N), columns [N, N+M), and free is one more vertex
	// through which a row may give up its column for an unassigned one.
	free := c.N + c.M
	residual := &Graph[float64]{N: free + 1}
	arc := func(u, v int, w float64) {
		residual.Arcs = append(residual.Arcs, Arc[float64]{From: nid(u), To: nid(v), W: w})
	}
	for i := range c.N {
		for j := range c.M {
			if j == rowToCol[i] {
				arc(c.N+j, i, -c.Cost[i*c.M+j])
			} else {
				arc(i, c.N+j, c.Cost[i*c.M+j])
			}
		}
	}
	for j, i := range owner {
		if i < 0 {
			arc(c.N+j, free, 0)
		} else {
			arc(free, c.N+j, 0)
		}
	}
	if HasNegativeCycle(residual) {
		return fmt.Errorf("assignment %v of cost %v is not optimal: an exchange lowers it", rowToCol, total)
	}
	return nil
}
