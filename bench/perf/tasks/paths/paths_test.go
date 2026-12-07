package paths_test

import (
	"slices"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

const (
	traversal = "../../scripts/paths/traversal.bench"
	allPairs  = "../../scripts/paths/allpairs.bench"
)

// TestScriptsIdenticalWork runs every paths script at scale=tiny twice: each
// execution verifies its result against a reference in Teardown (a mismatch
// fails the run), and the two runs must record identical work.
func TestScriptsIdenticalWork(t *testing.T) {
	for _, s := range []string{traversal, allPairs} {
		t.Run(s[strings.LastIndex(s, "/")+1:], func(t *testing.T) {
			t.Parallel()
			a := perftest.Run(t, s, "scale=tiny")
			b := perftest.Run(t, s, "scale=tiny")
			perftest.RequireIdenticalWork(t, a, b)
		})
	}
}

// TestDigestsEqualAcrossWidths: width 1 × 64 iterations and width 64 × 1
// iteration draw the same 64 sources from the feed, so every kernel's multiset
// of per-execution digests must be equal between the two rounds.
func TestDigestsEqualAcrossWidths(t *testing.T) {
	out := perftest.Run(t, traversal, "scale=tiny", "workers=sweep(w: 1, 64)", "paths.iters=sweep(i: 64, 1)")
	recs, err := perftest.ReadRecords(out)
	if err != nil {
		t.Fatal(err)
	}
	byRound := [2]map[string][]string{{}, {}}
	for _, r := range recs {
		if r.Round > 1 || !strings.Contains(r.Path, "/Query/") {
			continue
		}
		task := r.Path[strings.LastIndex(r.Path, "/")+1:]
		byRound[r.Round][task] = append(byRound[r.Round][task], r.Digest)
	}
	if len(byRound[0]) != 8 {
		t.Fatalf("round 0 recorded %d kernels, want 8", len(byRound[0]))
	}
	for task, d0 := range byRound[0] {
		d1 := byRound[1][task]
		slices.Sort(d0)
		slices.Sort(d1)
		if len(d0) != 64 || !slices.Equal(d0, d1) {
			t.Errorf("%s: width 1 and width 64 digests differ (%d and %d executions)", task, len(d0), len(d1))
		}
	}
}
