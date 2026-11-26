//go:build soak

package csrorder

import (
	"testing"
)

// csrorder_soak_test.go — the fixture guards on the BENCHMARK-SIZED fixtures.
//
// The short layer runs the same guards on small fixtures built by the same code
// (csrorder_test.go, distribution_test.go). These run them on exactly the graphs
// the benchmarks measure, which costs about 270 s of CPU under -race: nine
// 65 536-node hub builds, the 20 000-node power law and the scale-16 RMAT.
// Run them before quoting a benchmark result from this package:
//
//	go test -tags=soak -run 'TestBuildHubGraph_DegreeIsExactAtBenchmarkSize|TestFixtureDegreeDistribution|TestPowerLawFixtureIsSkewed|TestRMATOverstatesTheWin$' -v ./bench/csrorder/...

// TestBuildHubGraph_DegreeIsExactAtBenchmarkSize is TestBuildHubGraph_DegreeIsExact
// on BuildHubGraph itself, at HubFixtureArcs over TargetSpace.
func TestBuildHubGraph_DegreeIsExactAtBenchmarkSize(t *testing.T) {
	t.Parallel()
	checkHubDegreeIsExact(t, HubFixtureArcs, BuildHubGraph)
}

// TestFixtureDegreeDistribution reports the out-degree distribution of every
// fixture this package benchmarks, at both thresholds, and holds each profile to
// the invariants TestProfileFractionsAreOrdered checks on the small fixtures.
//
// It is a reporting test: the numbers are output for a human to read alongside a
// benchmark run. Run it with -v to see the table.
func TestFixtureDegreeDistribution(t *testing.T) {
	t.Parallel()

	type entry struct {
		name  string
		build func(threshold int) (*Fixture, error)
	}
	entries := []entry{
		{"barabasi-albert (PRIMARY)", PowerLawFixture},
		{"hub uniform d=8", func(th int) (*Fixture, error) { return HubFixture(8, th) }},
		{"hub uniform d=16", func(th int) (*Fixture, error) { return HubFixture(16, th) }},
		{"hub uniform d=64", func(th int) (*Fixture, error) { return HubFixture(64, th) }},
	}

	for _, e := range entries {
		for _, th := range reportThresholds {
			f, err := e.build(th)
			if err != nil {
				t.Fatalf("%s: build: %v", e.name, err)
			}
			t.Logf("%-26s %s", e.name, f.Profile)
			checkProfileFractions(t, e.name, &f.Profile)
		}
	}
}

// TestPowerLawFixtureIsSkewed is TestPowerLawGeneratorIsSkewed on the PRIMARY
// benchmark fixture.
func TestPowerLawFixtureIsSkewed(t *testing.T) {
	t.Parallel()

	f, err := PowerLawFixture(probeThreshold)
	if err != nil {
		t.Fatalf("PowerLawFixture: %v", err)
	}
	checkPowerLawSkew(t, &f.Profile)
}

// TestRMATOverstatesTheWin is TestRMATOverstatesTheWinSmall on the benchmark
// fixtures.
func TestRMATOverstatesTheWin(t *testing.T) {
	t.Parallel()

	powerLaw, err := PowerLawFixture(auditThreshold)
	if err != nil {
		t.Fatalf("PowerLawFixture: %v", err)
	}
	rmat, err := RMATFixture(auditThreshold)
	if err != nil {
		t.Fatalf("RMATFixture: %v", err)
	}
	checkRMATOverstates(t, &powerLaw.Profile, &rmat.Profile)
}
