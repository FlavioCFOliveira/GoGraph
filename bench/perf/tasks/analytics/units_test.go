package analytics_test

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/analytics"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
)

// unitSink keeps every emitted record.
type unitSink struct {
	mu   sync.Mutex
	recs []perf.Record
}

func (s *unitSink) Emit(rec perf.Record) error { //nolint:gocritic // hugeParam: perf.Sink takes the record by value
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs = append(s.recs, rec)
	return nil
}

func (*unitSink) ClearStats() error { return nil }

// liveOf returns the live-node count of the tiny fixture gen under the run
// seed, and fails unless the fixture has isolated ids, so that counting the
// id space instead of the live nodes would be caught.
func liveOf(t *testing.T, seed uint64, gen string) int64 {
	t.Helper()
	g, err := csrfix.Generate(csrfix.Spec{Name: gen, Gen: gen, Nodes: 256, Degree: 8, Seed: csrfix.Mix(seed ^ csrfix.HashString(gen))})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Live) == g.N {
		t.Fatalf("fixture %s has no isolated id: it cannot tell live nodes from the id space", gen)
	}
	return int64(len(g.Live))
}

// TestWorkUnits: a whole-graph kernel counts the fixture's live nodes, never
// its id space, and a single-source or single-pair query whose answer is a
// scalar counts one query, never its answer (rmp #3278, F9).
func TestWorkUnits(t *testing.T) {
	t.Parallel()
	const seed = 20261207
	s, err := script.Parse("units.bench", strings.NewReader("seed = 20261207\nscale = tiny\n---\nAnalyticsGraph(gen: \"rmat\")\nAnalyticsGraph(gen: \"simple\")\nAnalyticsGraph(gen: \"rmat\", name: \"flow\", nodes: 64, degree: 4)\nAnalyticsSources(width: 1)\nPageRank\nPersonalisedPushPageRank\nBetweenness\nBetweennessParallel\nWeightedBetweenness\nCloseness\nHarmonic\nEigenvector\nKatz\nLeiden\nLabelPropagation\nMaxFlow\nEdmondsKarp\nPushRelabelMaxFlow\nMinCostMaxFlow\n"))
	if err != nil {
		t.Fatal(err)
	}
	reg := perf.NewRegistry()
	if err := analytics.Register(reg); err != nil {
		t.Fatal(err)
	}
	plan, err := perf.Bind(s, reg)
	if err != nil {
		t.Fatal(err)
	}
	var sink unitSink
	var e perf.Engine
	if err := e.Run(context.Background(), plan, &sink); err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{}
	for _, n := range []string{"PageRank", "Betweenness", "BetweennessParallel", "WeightedBetweenness", "Closeness", "Harmonic", "Katz"} {
		want[n] = liveOf(t, seed, csrfix.GenRMAT)
	}
	for _, n := range []string{"Eigenvector", "Leiden", "LabelPropagation"} {
		want[n] = liveOf(t, seed, csrfix.GenSimple)
	}
	for _, n := range []string{"PersonalisedPushPageRank", "MaxFlow", "EdmondsKarp", "PushRelabelMaxFlow", "MinCostMaxFlow"} {
		want[n] = 1
	}
	seen := map[string]int{}
	for _, r := range sink.recs {
		name, _, _ := strings.Cut(r.Task, "(")
		w, ok := want[name]
		if !ok {
			continue
		}
		seen[name]++
		if r.Count != w {
			t.Errorf("%s (unit %s) counted %d, want %d", r.Task, r.Unit, r.Count, w)
		}
		if w == 1 && r.Unit != "query" {
			t.Errorf("%s has unit %q, want query", r.Task, r.Unit)
		}
	}
	for name := range want {
		if seen[name] == 0 {
			t.Errorf("no record of %s", name)
		}
	}

}
