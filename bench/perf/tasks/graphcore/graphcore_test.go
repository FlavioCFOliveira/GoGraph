package graphcore_test

import (
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
)

// TestMain fails the package when any goroutine outlives the tests: the
// background publisher and the 1 024 GenerationAcquire readers included.
func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// TestCoreScriptIdenticalWork runs core.bench at scale=tiny twice. Every
// execution verifies its result in Teardown (a mismatch fails the run), the
// sweep reaches width 1 024 for the loaders, scanners and generation readers,
// and the two runs must record identical count and digest columns.
func TestCoreScriptIdenticalWork(t *testing.T) {
	const script = "../../scripts/graphcore/core.bench"
	a := perftest.Run(t, script, "scale=tiny")
	b := perftest.Run(t, script, "scale=tiny")
	perftest.RequireIdenticalWork(t, a, b)

	recs, err := perftest.ReadRecords(a)
	if err != nil {
		t.Fatal(err)
	}
	widest := map[string]bool{}
	for _, r := range recs {
		if r.Worker == 1023 {
			widest[r.Type+"/"+lastName(r.Path)] = true
		}
	}
	for _, task := range []string{"AdjAddEdges(batch: 16)", "AdjNeighbours", "GenerationAcquire(wait: true)"} {
		if !widest["record/"+task] {
			t.Errorf("no record of %s on worker 1023: the width-1024 round did not run it", task)
		}
	}
}

func lastName(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' {
			return path[i+1:]
		}
	}
	return path
}
