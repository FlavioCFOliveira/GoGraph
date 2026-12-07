package quality

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
	"github.com/FlavioCFOliveira/GoGraph/search/community"
)

// captureSink keeps every emitted record.
type captureSink struct {
	mu   sync.Mutex
	recs []perf.Record
}

func (s *captureSink) Emit(rec perf.Record) error { //nolint:gocritic // hugeParam: perf.Sink takes the record by value
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs = append(s.recs, rec)
	return nil
}

func (s *captureSink) ClearStats() error { return nil }

// TestModularityLabelPropagationUsesRunSeed runs Modularity(algorithm:
// "labelpropagation") on a planted-partition fixture under run seed 7 and
// checks that the recorded partition digest is the one label propagation
// computes with Seed 7 on the same fixture, and differs from the one it
// computes with Seed 0, so the check would fail if the run seed were dropped.
func TestModularityLabelPropagationUsesRunSeed(t *testing.T) {
	t.Parallel()
	const seed = 7
	src := "seed = 7\nscale = tiny\n---\n" +
		"QualityGraph(gen: \"sbm\", k: 4, size: 32, pin: 50, pout: 2)\n" +
		"Modularity(algorithm: \"labelpropagation\", graph: \"sbm\")\n"
	s, err := script.Parse("seed.bench", strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	reg := perf.NewRegistry()
	if err := Register(reg); err != nil {
		t.Fatal(err)
	}
	plan, err := perf.Bind(s, reg)
	if err != nil {
		t.Fatal(err)
	}
	var sink captureSink
	var e perf.Engine
	if err := e.Run(context.Background(), plan, &sink); err != nil {
		t.Fatal(err)
	}
	var got uint64
	found := false
	for i := range sink.recs {
		if strings.HasPrefix(sink.recs[i].Task, "Modularity(") {
			got, found = sink.recs[i].Digest, true
		}
	}
	if !found {
		t.Fatalf("no Modularity record among %d records", len(sink.recs))
	}

	fx, err := plantedFixture(GenSBM, GenSBM, shapegen.PlantedPartition, 4, 32, 50, 2, csrfix.Mix(seed^csrfix.HashString(GenSBM)))
	if err != nil {
		t.Fatal(err)
	}
	digest := func(lpaSeed uint64) uint64 {
		part, err := community.LabelPropagationCtx(context.Background(), fx.g.Sym(), labelPropagationOptions(lpaSeed))
		if err != nil {
			t.Fatal(err)
		}
		return labelsDigest(part.Community)
	}
	want, seedZero := digest(seed), digest(0)
	if want == seedZero {
		t.Fatalf("label propagation gives one partition under Seed %d and Seed 0: the fixture cannot show the routing", seed)
	}
	if got != want {
		t.Errorf("Modularity digest %x, want %x (Seed %d); Seed 0 gives %x", got, want, seed, seedZero)
	}
}
