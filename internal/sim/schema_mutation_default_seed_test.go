package sim

import (
	"context"
	"slices"
	"strings"
	"testing"
)

// TestSchemaMutation_DefaultSeed runs the schema-mutation scenario at its
// catalogue DefaultSeed and full budget TWICE, and adjudicates every claim the
// package makes about that configuration over those two runs (rmp #2559).
//
// The run is bit-reproducible, and six tests used to repeat it: the catalogue
// pass, the reproducibility pair, the default-seed leg of MultiSeed, and the
// "full" legs of the MERGE and FOREACH gate-wiring tests. Each repeat cost a
// whole 500-tick DST run (about 7 s under -race) and added no evidence, because
// a pure function of the seed returns the same answer every time it is asked.
// Two runs remain, because reproducibility is a claim about two runs.
//
// The "starved" and "crash_free" legs of [TestSchemaMutation_MergeGateWired] and
// [TestSchemaMutation_ForeachGateWired] run different configurations and stay
// where they are; the "full" legs below complete them.
func TestSchemaMutation_DefaultSeed(t *testing.T) {
	sc := schemaMutationScenario()
	type outcome struct {
		report   *SimReport
		coverage []string
	}
	run := func() outcome {
		t.Helper()
		report, coverage, err := runSchemaMutationCfg(context.Background(), sc.DeterministicConfig(sc.DefaultSeed))
		if err != nil {
			t.Fatalf("runSchemaMutationCfg: %v", err)
		}
		return outcome{report: report, coverage: coverage}
	}
	first, second := run(), run()

	// The catalogue entry runs exactly this configuration: REMOVE property,
	// REMOVE label, SET label, SET n += $map and SET n = $map must each
	// round-trip and survive crash + checkpoint recovery. A nil report means
	// every mutation held on every check, including post-recovery. The entry's
	// run function is runSchemaMutation, which is runSchemaMutationCfg over
	// DeterministicConfig with the shortfalls discarded.
	t.Run("Passes", func(t *testing.T) {
		reg, err := DefaultRegistry()
		if err != nil {
			t.Fatalf("DefaultRegistry: %v", err)
		}
		entry, ok := reg.Lookup(ScenarioSchemaMutation)
		if !ok {
			t.Fatalf("schema-mutation scenario not registered")
		}
		if entry.DefaultSeed != sc.DefaultSeed || entry.MaxTicks != sc.MaxTicks {
			t.Fatalf("catalogue entry seed=%#x ticks=%d, the gate ran seed=%#x ticks=%d",
				entry.DefaultSeed, entry.MaxTicks, sc.DefaultSeed, sc.MaxTicks)
		}
		if first.report != nil {
			t.Fatalf("schema-mutation reported a violation (a mutation did not round-trip/survive):\n%s", first.report)
		}
	})

	// The same seed drives the identical op stream, so two runs reach the same
	// outcome: the same verdict and the same set of shortfall clauses.
	t.Run("Reproducible", func(t *testing.T) {
		if (first.report == nil) != (second.report == nil) {
			t.Fatalf("non-reproducible outcome: r1=%v r2=%v", first.report, second.report)
		}
		a, b := slices.Sorted(slices.Values(first.coverage)), slices.Sorted(slices.Values(second.coverage))
		if !slices.Equal(a, b) {
			t.Fatalf("non-reproducible shortfalls:\n  run 1: %v\n  run 2: %v", a, b)
		}
	})

	// The "full" leg of [TestSchemaMutation_MergeGateWired]: the gate is FED.
	// Unplugging merges.noteOp leaves every family "vacuous" and every branch
	// unfired, which this rejects. It deliberately does NOT assert an empty
	// shortfall list: two of the gate's clauses are a function of where the
	// crash schedule landed, and pinning those would rebuild the defect rmp
	// #2554 removed.
	t.Run("MergeGateFed", func(t *testing.T) {
		if first.report != nil {
			t.Fatalf("the default seed must pass every verdict:\n%s", first.report)
		}
		if tolerated := assertNoConstructedShortfall(t, "default seed", first.coverage); len(tolerated) > 0 {
			t.Logf("default seed left %d draw-dependent clause(s) unreached:\n  %s",
				len(tolerated), strings.Join(tolerated, "\n  "))
		}
	})

	// The "full" leg of [TestSchemaMutation_ForeachGateWired]: the scenario's own
	// budget and seed reach the whole FOREACH surface, so the gate is fed.
	t.Run("ForeachGateFed", func(t *testing.T) {
		if first.report != nil {
			t.Fatalf("the default seed must pass every verdict:\n%s", first.report)
		}
		for _, c := range first.coverage {
			if strings.HasPrefix(c, foreachGate+": ") {
				t.Fatalf("the scenario's own budget and seed must reach the FOREACH surface, got: %v", first.coverage)
			}
		}
	})
}
