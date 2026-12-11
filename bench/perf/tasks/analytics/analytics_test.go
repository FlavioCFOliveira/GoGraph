package analytics_test

import (
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// TestScriptIdenticalWork runs analytics.bench at scale=tiny twice: each
// execution verifies its result against a reference in Teardown (a mismatch
// fails the run), and the two runs must record identical work — for Leiden and
// label propagation that is the fixed partition digest for a fixed seed.
func TestScriptIdenticalWork(t *testing.T) {
	const script = "../../scripts/analytics/analytics.bench"
	a := perftest.Run(t, script, "scale=tiny")
	b := perftest.Run(t, script, "scale=tiny")
	perftest.RequireIdenticalWork(t, a, b)
}
