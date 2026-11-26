package csrorder

import (
	"testing"
)

// distribution_test.go — the permanent degree-distribution report.
//
// docs/design-degree-adaptive-adjacency.md §12 records that the degree
// distribution behind §2.4 was measured with "a temporary test ... removed after
// use", and §2.4 itself is refuted partly BECAUSE its harness was retained
// outside the repository and so cannot be re-run. rmp #2145 requires that
// measurement be made permanent instead. This file is that permanence.
//
// The short-layer tests here assert the shape guards on SMALL fixtures built by
// the same generators and projection as the benchmark fixtures (shortPowerLawN,
// shortRMATScale, smallHubGraph). The same guards on the benchmark fixtures
// themselves, and the fixture report, are in csrorder_soak_test.go: building the
// benchmark-sized power-law, RMAT and hub graphs costs about 70 s of CPU under
// -race. The soak-layer test in distribution_soak_test.go reproduces §2.4's
// published rows at their original parameters and asserts the costFrac figures,
// which is what turns §2.4's surviving table into something a future reader can
// verify rather than inherit on trust.

// reportThresholds are the two thresholds every distribution is reported at: the
// CALIBRATED crossover of 16 from §2.2, and the 64 the refuted §2.4 assumed. Both
// are shown so the cost of having believed 64 stays legible — at 64 roughly a
// third of the available scan cost sits in the band it recommended keeping linear.
var reportThresholds = []int{probeThreshold, auditThreshold}

// shortPowerLawN and shortRMATScale size the short-layer contrast fixtures. They
// keep the benchmark fixtures' generators, seeds, m0 and edge factor and shrink
// only n. Measured under -race (2026-11-26): the n=2 000 power law has max degree
// 218 against a median of 11 (19.8x, guard 8x) and costFrac 83.5% against
// vertexFrac 23.8% at T=16 (guard 2x); at T=64 the scale-11 RMAT reports costFrac
// 82.9% against the power law's 48.9%.
const (
	shortPowerLawN = 2_000
	shortRMATScale = 11
)

// TestProfileFractionsAreOrdered asserts the cost model's ordering invariant on
// every fixture kind this package benchmarks, at both report thresholds.
//
// CostFrac weights by d², so it can never be below EdgeFrac, which weights by d,
// which can never be below VertexFrac. If this ordering ever inverts, the cost
// model is computed wrongly and every benchmark result read against it is
// misattributed. The invariant is a property of ProfileDegrees, so it is checked
// on the small fixtures; TestFixtureDegreeDistribution (soak) checks it on the
// benchmark fixtures and prints their distributions.
func TestProfileFractionsAreOrdered(t *testing.T) {
	t.Parallel()

	pl, err := BuildPowerLawGraph(shortPowerLawN, PowerLawM0, PowerLawSeed)
	if err != nil {
		t.Fatalf("BuildPowerLawGraph: %v", err)
	}
	hubDegrees := []int{8, 16, 64}
	fixtures := make([]*Fixture, 0, 1+len(hubDegrees))
	fixtures = append(fixtures, &Fixture{Name: "barabasi-albert (small)", Graph: pl})
	for _, d := range hubDegrees {
		fixtures = append(fixtures, &Fixture{Name: "hub uniform (small)", Graph: smallHubGraph(t, d)})
	}
	for _, f := range fixtures {
		for _, th := range reportThresholds {
			p := ProfileDegrees(f.Graph.AdjList(), th)
			checkProfileFractions(t, f.Name, &p)
		}
	}
}

// checkProfileFractions holds one profile to the fixture invariants: arcs exist,
// and CostFrac >= EdgeFrac >= VertexFrac.
func checkProfileFractions(t *testing.T, name string, p *DegreeProfile) {
	t.Helper()
	if p.Sources == 0 {
		t.Errorf("%s: fixture has no arc-bearing sources", name)
	}
	if p.Arcs == 0 {
		t.Errorf("%s: fixture has no arcs", name)
	}
	if p.CostFrac < p.EdgeFrac {
		t.Errorf("%s T=%d: costFrac %.4f < edgeFrac %.4f — the d² weighting is wrong",
			name, p.Threshold, p.CostFrac, p.EdgeFrac)
	}
	if p.EdgeFrac < p.VertexFrac {
		t.Errorf("%s T=%d: edgeFrac %.4f < vertexFrac %.4f — the d weighting is wrong",
			name, p.Threshold, p.EdgeFrac, p.VertexFrac)
	}
}

// TestPowerLawGeneratorIsSkewed asserts the PRIMARY fixture's generator and
// projection produce a genuine power law and not an accidentally uniform graph,
// on the small n.
//
// This is the guard against the failure mode #2147 documents for example 26: a
// fixture that generates a UNIFORM out-degree cannot demonstrate a hub win, and if
// the fixture silently became uniform then BenchmarkTraversalPowerLaw would be
// measuring the same thing as BenchmarkTraversalReverse while being quoted as the
// realistic case. TestPowerLawFixtureIsSkewed (soak) asserts the same on the
// benchmark-sized fixture.
func TestPowerLawGeneratorIsSkewed(t *testing.T) {
	t.Parallel()

	g, err := BuildPowerLawGraph(shortPowerLawN, PowerLawM0, PowerLawSeed)
	if err != nil {
		t.Fatalf("BuildPowerLawGraph: %v", err)
	}
	p := ProfileDegrees(g.AdjList(), probeThreshold)
	checkPowerLawSkew(t, &p)
}

// checkPowerLawSkew asserts a power-law profile has a hub tail and concentrates
// scan cost. The thresholds are deliberately loose — they assert the SHAPE, not a
// pinned value, because the generator's exact tail depends on its seed and on n.
func checkPowerLawSkew(t *testing.T, p *DegreeProfile) {
	t.Helper()
	// A hub tail must exist: the maximum degree must be far above the median.
	if p.MaxDegree < 8*p.P50 {
		t.Errorf("max degree %d is only %.1fx the median %d — the fixture is not "+
			"meaningfully skewed and cannot stand in for a real property graph",
			p.MaxDegree, float64(p.MaxDegree)/float64(p.P50), p.P50)
	}
	// A power law concentrates scan cost far above the vertex share. On §2.4's
	// n=100k m=8 row this gap is 89.21% cost against 23.49% of vertices.
	if p.CostFrac <= 2*p.VertexFrac {
		t.Errorf("costFrac %.4f is not concentrated relative to vertexFrac %.4f — "+
			"the fixture's degree distribution has lost its tail", p.CostFrac, p.VertexFrac)
	}
	t.Logf("power-law profile: %s", p)
}

// TestRMATOverstatesTheWinSmall reproduces, on the small fixtures, the specific
// trap §2.4 recorded and §8 forbids benchmarking into: RMAT concentrates far more
// scan cost above the threshold than a power law does, so a change measured only
// on RMAT looks better than it will ever be on a real graph.
//
// It asserts the DIRECTION of the gap rather than §2.4's exact percentages, which
// the soak-layer test pins at the original parameters. Direction is the part that
// must never silently flip: if RMAT ever stopped overstating, the RMAT fixture
// would no longer be serving as a contrast and the reason it exists would be gone.
// TestRMATOverstatesTheWin (soak) asserts the same on the benchmark fixtures.
func TestRMATOverstatesTheWinSmall(t *testing.T) {
	t.Parallel()

	pl, err := BuildPowerLawGraph(shortPowerLawN, PowerLawM0, PowerLawSeed)
	if err != nil {
		t.Fatalf("BuildPowerLawGraph: %v", err)
	}
	rmat, err := BuildRMATGraph(shortRMATScale, RMATEdgeFactor, RMATSeed)
	if err != nil {
		t.Fatalf("BuildRMATGraph: %v", err)
	}
	plp, rmp := ProfileDegrees(pl.AdjList(), auditThreshold), ProfileDegrees(rmat.AdjList(), auditThreshold)
	checkRMATOverstates(t, &plp, &rmp)
}

// checkRMATOverstates asserts the RMAT profile puts more scan cost above the
// threshold than the power-law profile does.
func checkRMATOverstates(t *testing.T, powerLaw, rmat *DegreeProfile) {
	t.Helper()
	t.Logf("T=%d costFrac — power-law %.2f%%  rmat %.2f%%",
		powerLaw.Threshold, 100*powerLaw.CostFrac, 100*rmat.CostFrac)

	if rmat.CostFrac <= powerLaw.CostFrac {
		t.Errorf("RMAT costFrac %.4f is not above the power law's %.4f at T=%d — "+
			"the RMAT fixture exists only as the contrast that makes the "+
			"RMAT-only trap visible, and it is no longer serving that purpose",
			rmat.CostFrac, powerLaw.CostFrac, powerLaw.Threshold)
	}
}
