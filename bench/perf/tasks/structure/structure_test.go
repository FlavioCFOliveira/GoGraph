package structure_test

import (
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// TestScriptIdenticalWork runs structure.bench at scale=tiny twice: each
// execution verifies its result against a reference or a certificate in
// Teardown (a mismatch fails the run), and the two runs must record identical
// work.
func TestScriptIdenticalWork(t *testing.T) {
	const script = "../../scripts/structure/structure.bench"
	a := perftest.Run(t, script, "scale=tiny")
	b := perftest.Run(t, script, "scale=tiny")
	perftest.RequireIdenticalWork(t, a, b)
}
