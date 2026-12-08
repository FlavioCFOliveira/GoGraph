package indexes_test

import (
	"os"
	"strings"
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

// TestIndexedWriteABIsCounterbalanced: within each round the indexed (A) and
// unindexed (B) write blocks run A B B A, so the position effect measured in
// rmp #3277 (R6: the second block about 8 % slower at p50 whichever variant it
// was) cancels instead of loading one variant.
func TestIndexedWriteABIsCounterbalanced(t *testing.T) {
	b, err := os.ReadFile("../../scripts/indexes/indexes.bench")
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	for line := range strings.SplitSeq(string(b), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		switch {
		case strings.Contains(line, "IndexedWrite(indexes: true)"):
			order = append(order, "A")
		case strings.Contains(line, "IndexedWrite(indexes: false)"):
			order = append(order, "B")
		}
	}
	if got := strings.Join(order, " "); got != "A B B A" {
		t.Fatalf("IndexedWrite blocks run %q, want \"A B B A\"", got)
	}
}
