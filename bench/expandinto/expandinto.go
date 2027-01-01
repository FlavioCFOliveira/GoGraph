// Package expandinto holds the permanent benchmarks for the bound-destination
// expand seek (rmp #2149) and the symmetric anchor swap (#2150), measured under
// #2152.
//
// # Why both arms run in ONE process
//
// Every benchmark here measures the two access paths against each other INSIDE a
// single binary, toggled by EngineOptions, rather than by comparing two commits.
// That is deliberate. The project's `bench-history.sh` recorder compares runs
// back-to-back by construction, and sprint 313 established empirically that a
// back-to-back A/B on this machine manufactures significance: a byte-identical
// control produced 22 of 36 "significant" rows spanning −11%…+4%, inventing two
// phantom regressions. A same-process A/B is immune to that class of error,
// because both arms see the same binary, the same fixture and the same thermal
// state, and `-count` interleaves them.
//
// # Why the sweep, not a point
//
// The claim this sprint makes about the closing hop is ASYMPTOTIC — Θ(d) per input
// row becoming O(log d + r) — not a constant factor. A single degree cannot show
// that, so the harness sweeps out-degree and [FitExponent] fits the growth
// exponent from the series. The exponent is the claim; individual points are
// evidence for it.
//
// # What the audit's numbers are worth
//
// The motivating audit (docs/audit-planner-vs-neo4j-memgraph-2026-07-25.md §2.3)
// reported 625.8 ms / 9.68 M allocs at out-degree 8 and 41.68 s / 577.9 M allocs
// at 64, an exponent of 2.02. Those points are NOT reproducible at HEAD and must
// not be used as a baseline: they predate #2206, which stopped the operator
// building a row per neighbour, and #2142, which made the read-path probes
// O(log d). Re-running the audit's own harness at the sprint-314 base measured
// 71.98 ms / 686 K allocs and 2.981 s / 6.54 M allocs — 8.7× and 14.0× faster,
// with 14× and 88× fewer allocations — for an exponent of 1.79. The disabled arm
// of these benchmarks is the honest baseline.
package expandinto

import (
	"context"
	"errors"
	"fmt"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// ClosingQuery is the audit's §2.3 shape: a 2-cycle whose second hop has an
// already-bound destination. It is the shape the seek exists for, and the one
// whose end-to-end exponent the seek can actually move — see [TriangleQuery].
const ClosingQuery = `MATCH (a:P)-[:K]->(b:P)-[:K]->(a) RETURN count(*) AS n`

// TriangleQuery closes a 3-cycle. Its middle hop is OPEN and therefore
// materialises Θ(n·d²) intermediate rows no matter how the closing hop is
// executed, so its end-to-end exponent stays near 2 even with the seek engaged.
// It is measured to keep that limit on the record rather than to show a win: a
// blended exponent across both shapes would misstate the result.
const TriangleQuery = `MATCH (a:P)-[:K]->(b:P)-[:K]->(c:P)-[:K]->(a) RETURN count(*) AS n`

// OpenControlQuery is the same two hops with the destination left free, so no
// bound-destination path applies. It bounds how much of a paired difference is the
// fixture rather than the access path.
const OpenControlQuery = `MATCH (a:P)-[:K]->(b:P)-[:K]->(c:P) RETURN count(*) AS n`

// SeedRing builds a labelled multigraph of n nodes, every node :P with an integer
// property i, where node k has out-edges of type K to k+1 … k+degree modulo n.
//
// mutual additionally adds the back-edge k → k−1, which is what makes 2-cycles
// and triangles genuinely EXIST. Without it a ring of small degree closes no
// cycle at all — d1+d2 < n — so the closing queries match nothing and the
// benchmark measures the wasted enumeration only. Both are worth measuring: pass
// false for the pure-waste worst case (the audit's own fixture) and true for a
// fixture that also emits rows.
func SeedRing(n, degree int, mutual bool) (g *lpg.Graph[string, float64], err error) {
	opened, err := fixture.NewSeedStringGraph(context.Background())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil { // close the graph this call opened; the result is nil on error
			err = errors.Join(err, opened.Close())
			g = nil
		}
	}()
	g = opened
	s := seeder{g: g}
	keys := make([]string, n)
	for i := 0; i < n; i++ {
		k := "n" + itoa(i)
		keys[i] = k
		s.node(k, "P")
		s.intProperty(k, "i", int64(i))
	}
	for i := 0; i < n; i++ {
		for d := 1; d <= degree; d++ {
			s.edge(keys[i], keys[(i+d)%n], "K")
		}
		if mutual {
			s.edge(keys[i], keys[(i-1+n)%n], "K")
		}
	}
	return s.result()
}

// SeedReverseHub builds the anchor-swap fixture: one :Hub node with hubOut
// outgoing R-edges — all but one to :Other nodes — and nLeaf :Leaf nodes, exactly
// one of which receives an R-edge from the Hub.
//
// The written form `MATCH (a:Hub)-[:R]->(b:Leaf)` anchors the Hub and walks every
// one of its out-edges. Re-rooting onto Leaf walks the single in-edge instead, at
// the price of scanning nLeaf nodes and probing the Hub's forward range for that
// edge. Before #2150 that re-rooting was vetoed for being reverse-introducing.
func SeedReverseHub(hubOut, nLeaf int) (g *lpg.Graph[string, float64], err error) {
	opened, err := fixture.NewSeedStringGraph(context.Background())
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil { // close the graph this call opened; the result is nil on error
			err = errors.Join(err, opened.Close())
			g = nil
		}
	}()
	g = opened
	s := seeder{g: g}
	s.node("hub", "Hub")
	s.intProperty("hub", "tag", 0)
	for i := 0; i < hubOut-1; i++ {
		k := "o" + itoa(i)
		s.node(k, "Other")
		s.edge("hub", k, "R")
	}
	for i := 0; i < nLeaf; i++ {
		k := "l" + itoa(i)
		s.node(k, "Leaf")
		s.intProperty(k, "i", int64(i))
	}
	s.edge("hub", "l0", "R")
	return s.result()
}

// seeder writes a fixture into g one lpg call at a time and keeps the first
// error, so each call's error wrapping exists once rather than at every call
// site. After an error every later call is a no-op, and result reports that
// error. The calls, and their order, are exactly those the seed functions made
// before the helper existed; on success the graph is identical. A seeder is
// not safe for concurrent use.
type seeder struct {
	g   *lpg.Graph[string, float64]
	err error
}

// node adds key with label.
func (s *seeder) node(key, label string) {
	if s.err != nil {
		return
	}
	if err := s.g.AddNode(key); err != nil {
		s.err = fmt.Errorf("AddNode(%s): %w", key, err)
		return
	}
	if err := s.g.SetNodeLabel(key, label); err != nil {
		s.err = fmt.Errorf("SetNodeLabel(%s, %s): %w", key, label, err)
	}
}

// intProperty sets the integer property name of key to v.
func (s *seeder) intProperty(key, name string, v int64) {
	if s.err != nil {
		return
	}
	if err := s.g.SetNodeProperty(key, name, lpg.Int64Value(v)); err != nil {
		s.err = fmt.Errorf("SetNodeProperty(%s, %s): %w", key, name, err)
	}
}

// edge adds the directed edge src->dst with weight 1 and relationship type label.
func (s *seeder) edge(src, dst, label string) {
	if s.err != nil {
		return
	}
	// The type is set at creation: a stored relationship's type is immutable
	// on the paged engine (D565).
	if err := s.g.AddEdgeLabeled(src, dst, 1.0, label); err != nil {
		s.err = fmt.Errorf("AddEdgeLabeled(%s->%s, %s): %w", src, dst, label, err)
	}
}

// result returns the seeded graph, or nil and the first error.
func (s *seeder) result() (*lpg.Graph[string, float64], error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.g, nil
}

// SwapQuery is the single-edge pattern whose cheaper anchor requires a reverse
// expand, so it is admissible only since #2150.
const SwapQuery = `MATCH (a:Hub)-[:R]->(b:Leaf) RETURN a.tag AS at, b.i AS bi`

// FitExponent returns the least-squares slope of log(cost) against log(degree) —
// the empirical growth exponent — over parallel degree and cost series.
//
// It is the figure the sprint's claim is made in, so it is computed here rather
// than eyeballed from a table: an exponent read off two endpoints is at the mercy
// of whichever endpoint carries the most fixed cost, and a least-squares fit over
// the whole sweep is not.
//
// Degrees and costs must be the same length, at least two points, all strictly
// positive, and the degrees must contain at least two DISTINCT values. It returns
// NaN otherwise rather than a plausible-looking number.
//
// The distinctness check is explicit and not left to the denominator. With no
// spread in x the slope is mathematically undefined, but `n·Σx² − (Σx)²` does not
// evaluate to exactly zero in floating point — for degrees {4, 4} it rounds to a
// tiny non-zero value and the division returns a finite, entirely plausible 0.25.
// A harness that reports a confident number for an undefined quantity is precisely
// the failure this package's comments warn about, so the degenerate case is
// rejected on the inputs instead. Distinct means distinct in x = log(degree), not
// as integers: degrees 2^53 and 2^53+1 differ as ints but share one float64, and
// an integer comparison let them through to a finite exponent.
func FitExponent(degrees []int, costs []float64) float64 {
	if len(degrees) != len(costs) || len(degrees) < 2 {
		return math.NaN()
	}
	var sx, sy, sxx, sxy float64
	n := float64(len(degrees))
	distinct := false
	x0 := math.Log(float64(degrees[0]))
	for i, d := range degrees {
		if d <= 0 || costs[i] <= 0 {
			return math.NaN()
		}
		x, y := math.Log(float64(d)), math.Log(costs[i])
		if x != x0 {
			distinct = true
		}
		sx += x
		sy += y
		sxx += x * x
		sxy += x * y
	}
	if !distinct {
		return math.NaN()
	}
	den := n*sxx - sx*sx
	if den == 0 || math.IsNaN(den) || math.IsInf(den, 0) {
		return math.NaN()
	}
	return (n*sxy - sx*sy) / den
}

// itoa avoids pulling strconv into a hot fixture loop's import set for one call.
func itoa(i int) string { return fmt.Sprintf("%d", i) }
