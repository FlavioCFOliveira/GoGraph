package oracle

import (
	"fmt"
	"math"
	"math/big"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// Closeness returns the Wasserman–Faust closeness of every id over outgoing
// distances, (r/(n−1))·(r/Σd) with r the number of other ids reached and
// n = Order, from the all-pairs hop matrix. It performs the operations of
// search/centrality.Closeness on equal integers in the same order, so the two
// compare with ==.
func Closeness[W Weight](g *Graph[W]) []float64 {
	out := make([]float64, g.N)
	n := g.Order()
	for u, row := range AllHops(g) {
		reached, sum := 0, 0
		for _, d := range row {
			if d > 0 {
				reached++
				sum += d
			}
		}
		if reached > 0 {
			r := float64(reached)
			out[u] = (r / float64(n-1)) * (r / float64(sum))
		}
	}
	return out
}

// Harmonic returns the harmonic centrality Σ 1/d(u,v) / (n−1) of every id over
// outgoing distances, n = Order, from the all-pairs hop matrix. Compare with
// [WithinRel] and [HarmonicTol].
func Harmonic[W Weight](g *Graph[W]) []float64 {
	out := make([]float64, g.N)
	n := g.Order()
	for u, row := range AllHops(g) {
		var sum float64
		for _, d := range row {
			if d > 0 {
				sum += 1 / float64(d)
			}
		}
		if sum > 0 {
			out[u] = sum / float64(n-1)
		}
	}
	return out
}

// Betweenness returns the exact unnormalised betweenness of every id over
// ordered pairs, parallel arcs counting as distinct paths:
// C(v) = Σ_{s≠v≠t} σ_st(v)/σ_st.
//
// σ_st is entry (s, t) of the d(s,t)-th power of the arc multiplicity matrix —
// a walk of length d(s,t) is a shortest path — and σ_st(v) = σ_sv·σ_vt when
// d(s,v) + d(v,t) = d(s,t) (Brandes, J. Math. Sociol. 25(2), 2001, Lemma 1). It
// shares no step with Brandes' accumulation. O(N⁴) big-integer operations: keep
// N ≤ 24.
func Betweenness[W Weight](g *Graph[W]) []*big.Rat {
	hops := AllHops(g)
	sigma := make([][]*big.Int, g.N)
	mult := make([][]int64, g.N)
	power := make([][]*big.Int, g.N) // A^k, k ascending from 0
	longest := 0
	for i := range g.N {
		sigma[i], power[i] = zeros(g.N), zeros(g.N)
		mult[i] = make([]int64, g.N)
		power[i][i].SetInt64(1)
		for _, d := range hops[i] {
			longest = max(longest, d)
		}
	}
	for _, a := range g.Arcs {
		mult[a.From][a.To]++
	}
	for k := 0; k <= longest; k++ {
		if k > 0 {
			power = times(power, mult)
		}
		for s := range g.N {
			for t := range g.N {
				if hops[s][t] == k {
					sigma[s][t].Set(power[s][t])
				}
			}
		}
	}
	return pairDependencies(sigma, func(s, v, t int) bool {
		return hops[s][v] >= 0 && hops[v][t] >= 0 && hops[s][v]+hops[v][t] == hops[s][t]
	})
}

func zeros(n int) []*big.Int {
	out := make([]*big.Int, n)
	for i := range out {
		out[i] = new(big.Int)
	}
	return out
}

// times returns p·m.
func times(p [][]*big.Int, m [][]int64) [][]*big.Int {
	n := len(p)
	out := make([][]*big.Int, n)
	t := new(big.Int)
	for i := range n {
		out[i] = zeros(n)
		for k := range n {
			if p[i][k].Sign() == 0 {
				continue
			}
			for j := range n {
				if m[k][j] != 0 {
					out[i][j].Add(out[i][j], t.Mul(p[i][k], big.NewInt(m[k][j])))
				}
			}
		}
	}
	return out
}

// pairDependencies sums σ_sv·σ_vt/σ_st over the pairs for which v is on a
// shortest path from s to t.
func pairDependencies(sigma [][]*big.Int, on func(s, v, t int) bool) []*big.Rat {
	n := len(sigma)
	out := make([]*big.Rat, n)
	for v := range n {
		out[v] = new(big.Rat)
		for s := range n {
			for t := range n {
				if s == v || t == v || s == t || sigma[s][t].Sign() == 0 || !on(s, v, t) {
					continue
				}
				through := new(big.Int).Mul(sigma[s][v], sigma[v][t])
				out[v].Add(out[v], new(big.Rat).SetFrac(through, sigma[s][t]))
			}
		}
	}
	return out
}

// WeightedBetweenness returns the exact unnormalised betweenness over ordered
// pairs for strictly positive exact weights, by enumerating every minimum-weight
// path of every pair (depth-first over the arcs that keep d(s,u)+w+d(v,t) equal
// to d(s,t), distances from [FloydWarshall]) and counting the paths through each
// interior vertex. The number of tied paths bounds the cost: keep N ≤ 12.
func WeightedBetweenness[W Weight](g *Graph[W]) []*big.Rat {
	out := make([]*big.Rat, g.N)
	for i := range out {
		out[i] = new(big.Rat)
	}
	m, ok := FloydWarshall(g)
	if !ok {
		panic("oracle: WeightedBetweenness: the weights must be positive")
	}
	arcs := g.Out()
	for s := range g.N {
		for t := range g.N {
			target, reached := m.At(nid(s), nid(t))
			if s == t || !reached {
				continue
			}
			paths := int64(0)
			through := make([]int64, g.N)
			var stack []graph.NodeID
			var walk func(u graph.NodeID, cost W)
			walk = func(u graph.NodeID, cost W) {
				if u == nid(t) {
					paths++
					for _, v := range stack[1:] {
						through[v]++
					}
					return
				}
				stack = append(stack, u)
				for _, k := range arcs[u] {
					a := g.Arcs[k]
					if rest, ok := m.At(a.To, nid(t)); ok && cost+a.W+rest == target {
						walk(a.To, cost+a.W)
					}
				}
				stack = stack[:len(stack)-1]
			}
			walk(nid(s), 0)
			for v, c := range through {
				if c > 0 {
					out[v].Add(out[v], big.NewRat(c, paths))
				}
			}
		}
	}
	return out
}

// CheckBetweenness verifies an unweighted betweenness vector cheaply: no
// negative score; 0 at every id with at most one neighbour, no in-arc or no
// out-arc; and Σ_v C(v) = Σ_{s≠t reachable} (d(s,t) − 1), because every shortest
// path of a pair has d−1 interior vertices and the path fractions sum to 1.
// It does not prove the vector right; [Betweenness] does.
func CheckBetweenness[W Weight](g *Graph[W], score []float64) error {
	if len(score) != g.N {
		return fmt.Errorf("%d scores for %d ids", len(score), g.N)
	}
	var want int
	for _, row := range AllHops(g) {
		for _, d := range row {
			want += max(0, d-1)
		}
	}
	in, out := g.In(), g.Out()
	var sum float64
	for v, x := range score {
		sum += x
		near := map[graph.NodeID]bool{}
		into, from := 0, 0
		for _, k := range in[v] {
			if u := g.Arcs[k].From; u != nid(v) {
				near[u] = true
				into++
			}
		}
		for _, k := range out[v] {
			if u := g.Arcs[k].To; u != nid(v) {
				near[u] = true
				from++
			}
		}
		if !(x >= 0) || (x != 0 && (len(near) <= 1 || into == 0 || from == 0)) {
			return fmt.Errorf("id %d scores %v with %d neighbours, in-degree %d, out-degree %d", v, x, len(near), into, from)
		}
	}
	if math.Abs(sum-float64(want)) > 1e-12*float64(max(1, want)) {
		return fmt.Errorf("the scores sum to %v, want %d", sum, want)
	}
	return nil
}

// ---------------------------------------------------------------------------
// PageRank.

// members returns the ids for which keep holds and the index of each id among
// them (-1 for the others).
func members(keep []bool) (ids, index []int) {
	index = make([]int, len(keep))
	for i, k := range keep {
		index[i] = -1
		if k {
			index[i] = len(ids)
			ids = append(ids, i)
		}
	}
	return ids, index
}

// PageRank returns the exact PageRank vector: the solution of
// (I − d·Mᵀ)x = (1−d)/L·1 over the L live ids, M being row-stochastic with
// uniform rows at the ids without out-arcs, by [Solve] (Langville and Meyer, ch.
// 4). Parallel arcs count by multiplicity; other ids score 0. Keep the live
// count ≤ 200.
func PageRank[W Weight](g *Graph[W], damping float64) ([]float64, error) {
	return pageRank(g, damping, g.Live(), -1)
}

// PersonalisedPageRank returns the exact personalised PageRank vector of src in
// the model of the push algorithm: the walk restarts at src with probability
// 1−d, and moves to src from an id without out-arcs. An isolated src scores 1.
// src must be below N.
func PersonalisedPageRank[W Weight](g *Graph[W], damping float64, src graph.NodeID) ([]float64, error) {
	keep := g.Live()
	keep[src] = true
	return pageRank(g, damping, keep, int(src)) //nolint:gosec // src is below N
}

// pageRank solves the PageRank system over the ids in keep; src < 0 selects the
// uniform teleport and dangling distribution, otherwise both go to src.
func pageRank[W Weight](g *Graph[W], d float64, keep []bool, src int) ([]float64, error) {
	ids, index := members(keep)
	n := len(ids)
	out := g.Out()
	a, b := make([][]float64, n), make([]float64, n)
	target := func(i int) float64 { // the teleport distribution
		switch {
		case src < 0:
			return 1 / float64(n)
		case ids[i] == src:
			return 1
		}
		return 0
	}
	for i := range n {
		a[i] = make([]float64, n)
		a[i][i] = 1
		b[i] = (1 - d) * target(i)
	}
	for j, v := range ids {
		for _, k := range out[v] {
			a[index[g.Arcs[k].To]][j] -= d / float64(len(out[v]))
		}
		for i := 0; i < n && len(out[v]) == 0; i++ {
			a[i][j] -= d * target(i)
		}
	}
	return scatter(g.N, ids, a, b)
}

// scatter solves a·x = b and places x at ids in a vector of n zeros.
func scatter(n int, ids []int, a [][]float64, b []float64) ([]float64, error) {
	x, err := Solve(a, b)
	if err != nil {
		return nil, err
	}
	out := make([]float64, n)
	for i, v := range ids {
		out[v] = x[i]
	}
	return out, nil
}

// PageRankRat is [PageRank] in exact rational arithmetic, the damping factor
// being the exact value of the float. Keep the live count ≤ 30.
func PageRankRat[W Weight](g *Graph[W], damping float64) ([]*big.Rat, error) {
	ids, index := members(g.Live())
	n := len(ids)
	outArcs := g.Out()
	d := new(big.Rat).SetFloat64(damping)
	rest := new(big.Rat).Sub(big.NewRat(1, 1), d)
	a, b := make([][]*big.Rat, n), make([]*big.Rat, n)
	for i := range n {
		a[i] = make([]*big.Rat, n)
		for j := range n {
			a[i][j] = new(big.Rat)
		}
		a[i][i].SetInt64(1)
		b[i] = new(big.Rat).Mul(rest, big.NewRat(1, int64(n)))
	}
	for j, v := range ids {
		if deg := int64(len(outArcs[v])); deg > 0 {
			share := new(big.Rat).Mul(d, big.NewRat(1, deg))
			for _, k := range outArcs[v] {
				cell := a[index[g.Arcs[k].To]][j]
				cell.Sub(cell, share)
			}
			continue
		}
		share := new(big.Rat).Mul(d, big.NewRat(1, int64(n)))
		for i := range n {
			a[i][j].Sub(a[i][j], share)
		}
	}
	x, err := SolveRat(a, b)
	if err != nil {
		return nil, err
	}
	out := make([]*big.Rat, g.N)
	for i := range out {
		out[i] = new(big.Rat)
	}
	for i, v := range ids {
		out[v] = x[i]
	}
	return out, nil
}

// PageRankResidual returns ‖x − F(x)‖₁, F being one application of the PageRank
// map over the live ids; [PageRankResidualBound] turns it into a distance from
// the fixed point.
func PageRankResidual[W Weight](g *Graph[W], damping float64, x []float64) float64 {
	live := g.Live()
	n := float64(g.LiveCount())
	next := make([]float64, g.N)
	var dangling float64
	for v, arcs := range g.Out() {
		if live[v] && len(arcs) == 0 {
			dangling += x[v]
		}
		for _, k := range arcs {
			next[g.Arcs[k].To] += damping * x[v] / float64(len(arcs))
		}
	}
	for v := range next {
		if live[v] {
			next[v] += ((1 - damping) + damping*dangling) / n
		}
	}
	return L1(x, next)
}

// CheckPageRank verifies a PageRank vector computed with stopping tolerance tol:
// no negative or NaN score, 0 at every id without an arc, Σ = 1 within 1e-12
// (when an arc exists), and a fixed-point residual of at most d·tol, which one
// more step of a converged iteration cannot exceed, plus 1e-13 for rounding.
func CheckPageRank[W Weight](g *Graph[W], damping, tol float64, x []float64) error {
	if err := checkScores(g, x); err != nil {
		return err
	}
	if len(g.Arcs) == 0 {
		return nil
	}
	var sum float64
	for _, v := range x {
		sum += v
	}
	if math.Abs(sum-1) > 1e-12 {
		return fmt.Errorf("the scores sum to %v, want 1", sum)
	}
	if r := PageRankResidual(g, damping, x); r > damping*tol+1e-13 {
		return fmt.Errorf("fixed-point residual %g exceeds %g", r, damping*tol+1e-13)
	}
	return nil
}

// checkScores verifies the length, sign and ghost convention of a centrality
// vector.
func checkScores[W Weight](g *Graph[W], x []float64) error {
	if len(x) != g.N {
		return fmt.Errorf("%d scores for %d ids", len(x), g.N)
	}
	for v, live := range g.Live() {
		if !(x[v] >= 0) || (!live && x[v] != GhostScore) {
			return fmt.Errorf("id %d (live %t) scores %v", v, live, x[v])
		}
	}
	return nil
}

// CheckPush verifies a forward-push vector p from src with residue threshold
// eps against the exact vector exact ([PersonalisedPageRank]) by the push
// invariant exact = p + Σ_v r(v)·π_v with r ≥ 0 (Andersen, Chung and Lang, FOCS
// 2006, adapted to the walk whose dangling ids return to src): p(u) ≤ exact(u)
// for every u, the total deficit is below eps·Σ max(outdeg(v), 1) over the ids
// reachable from src, and an unreachable id scores 0. Rounding is allowed 1e-12.
func CheckPush[W Weight](g *Graph[W], src graph.NodeID, eps float64, p, exact []float64) error {
	if len(p) != g.N {
		return fmt.Errorf("%d scores for %d ids", len(p), g.N)
	}
	hops, out := Hops(g, src), g.Out()
	var deficit, bound float64
	for v := range p {
		if hops[v] < 0 {
			if p[v] != 0 {
				return fmt.Errorf("id %d is unreachable from %d and scores %v", v, src, p[v])
			}
			continue
		}
		d := exact[v] - p[v]
		if !(p[v] >= 0) || !(d >= -1e-12) {
			return fmt.Errorf("id %d scores %v, above the exact %v", v, p[v], exact[v])
		}
		deficit += d
		bound += eps * float64(max(1, len(out[v])))
	}
	if deficit > bound+1e-12 {
		return fmt.Errorf("the scores lack %g of mass, more than %g", deficit, bound)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Katz and eigenvector centrality.

// MaxInDegree returns the largest number of arcs, by multiplicity, entering one
// id.
func MaxInDegree[W Weight](g *Graph[W]) int {
	most := 0
	for _, in := range g.In() {
		most = max(most, len(in))
	}
	return most
}

// KatzAlpha returns the attenuation factor centrality.Katz documents for
// Alpha = 0: 0.85/(1 + maxInDegree). It is below 1/ρ(A) because ρ(A) is at most
// the largest in-degree.
func KatzAlpha[W Weight](g *Graph[W]) float64 { return 0.85 / float64(1+MaxInDegree(g)) }

// Katz returns the Katz centrality of in-arcs, scaled to unit Euclidean norm:
// the solution of (I − αAᵀ)y = β·1 over the live ids by [Solve], 0 elsewhere.
func Katz[W Weight](g *Graph[W], alpha, beta float64) ([]float64, error) {
	ids, index := members(g.Live())
	n := len(ids)
	a, b := make([][]float64, n), make([]float64, n)
	for i := range n {
		a[i] = make([]float64, n)
		a[i][i] = 1
		b[i] = beta
	}
	for _, arc := range g.Arcs {
		a[index[arc.To]][index[arc.From]] -= alpha
	}
	x, err := scatter(g.N, ids, a, b)
	if err != nil {
		return nil, err
	}
	return normalise(x), nil
}

// CheckKatz verifies a unit-norm Katz vector: checkable signs and ghosts, unit
// norm, and x − αAᵀx constant over the live ids within spread. The deviation
// from the mean constant, passed to [KatzBound], bounds the error of x.
func CheckKatz[W Weight](g *Graph[W], alpha, spread float64, x []float64) error {
	if err := checkScores(g, x); err != nil || len(g.Arcs) == 0 {
		return err
	}
	if n := norm2(x); math.Abs(n-1) > 1e-12 {
		return fmt.Errorf("norm %v, want 1", n)
	}
	y := append([]float64(nil), x...)
	for _, a := range g.Arcs {
		y[a.To] -= alpha * x[a.From]
	}
	lo, hi := math.Inf(1), math.Inf(-1)
	for v, live := range g.Live() {
		if live {
			lo, hi = min(lo, y[v]), max(hi, y[v])
		}
	}
	if hi-lo > spread {
		return fmt.Errorf("x − αAᵀx varies by %g over the live ids, more than %g", hi-lo, spread)
	}
	return nil
}

// Rayleigh returns the Rayleigh quotient μ = xᵀBx of a unit vector for
// B = I + Aᵀ, the operator of centrality.Eigenvector, and the residual
// ‖Bx − μx‖₂.
func Rayleigh[W Weight](g *Graph[W], x []float64) (mu, residual float64) {
	y := append([]float64(nil), x...)
	for _, a := range g.Arcs {
		y[a.To] += x[a.From]
	}
	for i := range x {
		mu += x[i] * y[i]
	}
	for i := range y {
		y[i] -= mu * x[i]
	}
	return mu, norm2(y)
}

// CheckEigenvector verifies an eigenvector centrality: non-negative, 0 at every
// id without an arc, unit norm, and a [Rayleigh] residual of at most residual.
func CheckEigenvector[W Weight](g *Graph[W], residual float64, x []float64) error {
	if err := checkScores(g, x); err != nil || len(g.Arcs) == 0 {
		return err
	}
	if n := norm2(x); math.Abs(n-1) > 1e-12 {
		return fmt.Errorf("norm %v, want 1", n)
	}
	if _, r := Rayleigh(g, x); r > residual {
		return fmt.Errorf("Rayleigh residual %g exceeds %g", r, residual)
	}
	return nil
}

// Perron returns, in the edge view, the unit non-negative dominant eigenvector
// of the symmetric adjacency matrix of g.Symmetric() and the gap between its two
// largest eigenvalues, by [SymmetricEigen]. The vector is unique only when the
// graph is connected, that is when gap > 0; compare with [DavisKahanBound]. The
// gap is +Inf with one live id.
func Perron[W Weight](g *Graph[W]) (x []float64, gap float64) {
	x = make([]float64, g.N)
	ids, index := members(g.Live())
	if len(ids) == 0 {
		return x, 0
	}
	a := make([][]float64, len(ids))
	for i := range a {
		a[i] = make([]float64, len(ids))
	}
	for _, arc := range g.Symmetric().Arcs {
		a[index[arc.To]][index[arc.From]]++
	}
	values, vectors := SymmetricEigen(a)
	for i, v := range ids {
		x[v] = math.Abs(vectors[0][i])
	}
	if len(ids) == 1 {
		return x, math.Inf(1)
	}
	return x, values[0] - values[1]
}

// PowerEigenvector returns the limit of x ← (I+Aᵀ)x/‖·‖₂ from the uniform unit
// vector over the live ids after steps iterations: the reference for reducible
// graphs, whose limit depends on the start vector.
func PowerEigenvector[W Weight](g *Graph[W], steps int) []float64 {
	x := make([]float64, g.N)
	for v, live := range g.Live() {
		if live {
			x[v] = 1
		}
	}
	x = normalise(x)
	for range steps {
		y := append([]float64(nil), x...)
		for _, a := range g.Arcs {
			y[a.To] += x[a.From]
		}
		x = normalise(y)
	}
	return x
}
