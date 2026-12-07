package indexes_test

import (
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// TestIndexesScriptDoesIdenticalWork: indexes.bench runs at tiny scale across
// the full worker sweep with every seek checked against its naive scan and
// every build and the post-write index state verified, and two runs record
// identical count and digest columns.
func TestIndexesScriptDoesIdenticalWork(t *testing.T) {
	const script = "../../scripts/indexes/indexes.bench"
	a := perftest.Run(t, script, "scale=tiny")
	b := perftest.Run(t, script, "scale=tiny")
	perftest.RequireIdenticalWork(t, a, b)
}
