package sim

import (
	"context"
	"strings"
	"testing"
)

// TestDDLCheckpointCrash_Scenario_Passes runs the registered scenario: a UNIQUE
// constraint and two indexes declared before a checkpoint that moves the redo
// position past them must survive the crash and be recovered from the data
// files — still enforcing, still answering seeks, still introspectable.
func TestDDLCheckpointCrash_Scenario_Passes(t *testing.T) {
	reg, err := DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	sc, ok := reg.Lookup(ScenarioDDLCheckpointCrash)
	if !ok {
		t.Fatalf("ddl-checkpoint-crash scenario not registered")
	}
	report, err := sc.Run(context.Background(), sc.DefaultSeed)
	if err != nil {
		t.Fatalf("ddl-checkpoint-crash run: %v", err)
	}
	if report != nil {
		t.Fatalf("ddl-checkpoint-crash reported a violation:\n%s", report)
	}
}

// TestDDLCheckpointCrash_NonVacuous is the measured-evidence gate: it asserts
// the run really did what the scenario claims, with numbers read off the
// durable image rather than inferred.
func TestDDLCheckpointCrash_NonVacuous(t *testing.T) {
	ev, report, err := runDDLCheckpointCrashWith(context.Background(),
		ddlCheckpointCrashScenario().DefaultSeed, defaultDDLCheckpointOptions())
	if err != nil {
		t.Fatalf("runDDLCheckpointCrashWith: %v", err)
	}
	if report != nil {
		t.Fatalf("violation:\n%s", report)
	}
	if len(ev.cycles) != len(ddlCheckpointPhases()) {
		t.Fatalf("run completed %d phases, want %d", len(ev.cycles), len(ddlCheckpointPhases()))
	}
	if ev.checkpoints == 0 {
		t.Fatal("no checkpoint completed: the checkpoint path was never exercised")
	}
	var pure, tailed int
	for i := range ev.cycles {
		c := &ev.cycles[i]
		t.Logf("phase %-22s DDL WAL %d -> %d, checkpointed=%t, recovery: found=%t redo=%d commits=%d applied=%d, "+
			"dupRejected=%d freshAccepted=%d",
			c.name, c.ddlStart, c.ddlEnd, c.checkpointed, c.checkpointFound, c.redoLSN, c.commits, c.applied,
			c.dupRejected, c.freshAccepted)
		if v := checkDDLBeforeRedo(1, c); len(v) > 0 {
			t.Errorf("phase %q: %v", c.name, v)
		}
		if c.dupRejected == 0 || c.freshAccepted == 0 {
			t.Errorf("phase %q adjudicated %d rejections / %d acceptances, want both non-zero",
				c.name, c.dupRejected, c.freshAccepted)
		}
		if c.pure() {
			pure++
		}
		if c.commits > 0 {
			tailed++
		}
	}
	if pure == 0 {
		t.Error("no phase recovered from the data files ALONE (a checkpoint found, nothing applied)")
	}
	if tailed == 0 {
		t.Error("no phase recovered through the checkpoint + redo path")
	}
}

// cleanDDLCycle is the evidence of a phase that proves what the scenario
// claims: DDL made durable, a checkpoint taken, and a recovery that started at
// it, past the DDL, redoing no committed transaction.
func cleanDDLCycle() ddlCheckpointCycleEvidence {
	return ddlCheckpointCycleEvidence{
		name: "probe", ddlStart: 100, ddlEnd: 200, checkpointed: true,
		recovered: true, checkpointFound: true, redoLSN: 300,
	}
}

// TestDDLCheckpointCrash_OraclesDiscriminate is the sensitivity proof of the
// two durable-image oracles: every way a phase could complete while proving
// nothing about the data files is perturbed independently and must fire; the
// unperturbed control must stay silent.
func TestDDLCheckpointCrash_OraclesDiscriminate(t *testing.T) {
	c := cleanDDLCycle()
	if v := checkDDLBeforeRedo(1, &c); len(v) > 0 {
		t.Fatalf("the DDL-before-redo control fired: %v", v)
	}
	if v := checkDDLRecoverySource(1, true, &c); len(v) > 0 {
		t.Fatalf("the recovery-source control fired: %v", v)
	}
	for _, tc := range []struct {
		perturb func(*ddlCheckpointCycleEvidence)
		name    string
		pure    bool
	}{
		{name: "checkpoint never completed", perturb: func(c *ddlCheckpointCycleEvidence) { c.checkpointed = false }, pure: true},
		{name: "DDL made nothing durable", perturb: func(c *ddlCheckpointCycleEvidence) { c.ddlEnd = c.ddlStart }, pure: true},
		{name: "no checkpoint record found", perturb: func(c *ddlCheckpointCycleEvidence) { c.checkpointFound = false }, pure: true},
		{name: "redo started before the DDL ended", perturb: func(c *ddlCheckpointCycleEvidence) { c.redoLSN = 150 }, pure: true},
		{name: "pure phase redid a committed transaction", perturb: func(c *ddlCheckpointCycleEvidence) { c.commits = 1 }, pure: true},
		{name: "tail phase redid no commit", perturb: func(*ddlCheckpointCycleEvidence) {}, pure: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := cleanDDLCycle()
			tc.perturb(&c)
			v := append(checkDDLBeforeRedo(1, &c), checkDDLRecoverySource(1, tc.pure, &c)...)
			if len(v) == 0 {
				t.Fatalf("the oracles accepted a phase that proves nothing: %+v", c)
			}
		})
	}
}

// TestDDLCheckpointCrash_NonVacuityGateWired proves the terminal
// assert-something-was-seen gate is really wired into the run rather than
// merely present: a DEGENERATE plan holding only the pure-checkpoint phase
// exercises no checkpoint + redo recovery, and the run must report that
// instead of passing.
func TestDDLCheckpointCrash_NonVacuityGateWired(t *testing.T) {
	opts := defaultDDLCheckpointOptions()
	opts.phases = ddlCheckpointPhases()[:1] // the pure-checkpoint phase alone

	_, report, err := runDDLCheckpointCrashWith(context.Background(),
		ddlCheckpointCrashScenario().DefaultSeed, opts)
	if err != nil {
		t.Fatalf("runDDLCheckpointCrashWith: %v", err)
	}
	if report == nil {
		t.Fatal("a plan that never exercises the checkpoint + redo path passed silently:" +
			" the non-vacuity gate is not wired")
	}
	if !violationMentions(report, "ddl-checkpoint non-vacuity", "checkpoint + redo path") {
		t.Fatalf("expected the non-vacuity gate to name the missing WAL-tail arm, got:\n%s", report)
	}
}

// TestDDLCheckpointCrash_UniqueAdjudicatorDetectsBothArms is the sensitivity
// proof for the constraint accept/reject adjudicator: each arm must fire when
// the property it guards is broken. Without an ENFORCED constraint the
// duplicate arm must fire; with a held key passed as the "fresh" one the
// acceptance arm must fire — so neither arm can pass by accident.
func TestDDLCheckpointCrash_UniqueAdjudicatorDetectsBothArms(t *testing.T) {
	ctx := context.Background()

	t.Run("no constraint fires the duplicate arm", func(t *testing.T) {
		engine := ddlCheckpointFixture(ctx, t, false)
		accepted, rejected, vs := checkUniqueStillEnforced(ctx, 1, engine, ddlCheckpointKey(0), ddlCheckpointKey(99))
		if len(vs) == 0 {
			t.Fatal("the adjudicator FAILED to detect an unenforced UNIQUE constraint")
		}
		if rejected != 0 {
			t.Errorf("a duplicate was rejected with no constraint declared (rejected=%d)", rejected)
		}
		if accepted != 1 {
			t.Errorf("the fresh-key control did not commit (accepted=%d)", accepted)
		}
		if !containsViolation(vs, "recovered UNIQUE enforcement", "UNIQUE enforcement gap") {
			t.Errorf("expected an enforcement-gap violation, got %v", vs)
		}
	})

	t.Run("a held key as the fresh control fires the acceptance arm", func(t *testing.T) {
		engine := ddlCheckpointFixture(ctx, t, true)
		// Both keys are held, so the "fresh" CREATE is rejected too: the control
		// that proves the rejection discriminates is itself broken.
		_, _, vs := checkUniqueStillEnforced(ctx, 1, engine, ddlCheckpointKey(0), ddlCheckpointKey(1))
		if !containsViolation(vs, "recovered UNIQUE enforcement", "was REJECTED") {
			t.Fatalf("the adjudicator FAILED to report a rejected valid write; got %v", vs)
		}
	})
}

// TestDDLCheckpointCrash_SchemaModelDivergenceFires proves the recovered-schema
// arm the run calls is sensitive: dropping one declared index from the
// harness's model must make [ddlCheckpointAdjudicateSchema] fire.
func TestDDLCheckpointCrash_SchemaModelDivergenceFires(t *testing.T) {
	ctx := context.Background()
	engine := ddlCheckpointFixture(ctx, t, true)

	model := NewSchemaModel()
	model.AddUniqueConstraint(ddlCheckpointConstraintName, "Person", "key")
	model.AddIndex(ddlCheckpointCityIndexName, SchemaIndexHash, "Person", "city")
	specs := []IndexSpec{{Label: "Person", Property: "city"}, {Label: "Person", Property: "key"}}
	if v := ddlCheckpointAdjudicateSchema(1, model, engine, specs); len(v) > 0 {
		t.Fatalf("the schema arm fired on a faithful model: %v", v)
	}

	model.DropIndex(ddlCheckpointCityIndexName)
	if v := ddlCheckpointAdjudicateSchema(1, model, engine, specs); len(v) == 0 {
		t.Fatal("the schema arm FAILED to detect an index the model no longer declares")
	}
	model.AddIndex(ddlCheckpointCityIndexName, SchemaIndexHash, "Person", "city")
	model.DropConstraint(ddlCheckpointConstraintName)
	if v := ddlCheckpointAdjudicateSchema(1, model, engine, specs); len(v) == 0 {
		t.Fatal("the schema arm FAILED to detect a constraint the model no longer declares")
	}
}

// ddlCheckpointFixture builds a small in-memory engine holding the scenario's
// data shape, with the UNIQUE constraint and the city index declared only when
// withDDL is true. It is the seam the adjudicator sensitivity tests drive.
func ddlCheckpointFixture(ctx context.Context, t *testing.T, withDDL bool) *EngineAdapter {
	t.Helper()
	sm, err := New(Config{Seed: 1, MaxTicks: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = sm.Close() })
	if withDDL {
		for _, ddl := range []string{ddlCheckpointConstraintDDL, ddlCheckpointCityIndexDDL} {
			if err := engineRunDDLOn(ctx, sm.engine, ddl); err != nil {
				t.Fatalf("DDL %q: %v", ddl, err)
			}
		}
	}
	written := 0
	if err := ddlCheckpointWriteBatch(ctx, sm.engine, NewSeed(1), &written, 8); err != nil {
		t.Fatalf("seed batch: %v", err)
	}
	return sm.engine
}

// containsViolation reports whether vs holds a violation with the given Op
// whose message contains substr.
func containsViolation(vs []Violation, op, substr string) bool {
	for _, v := range vs {
		if v.Op == op && strings.Contains(v.Message, substr) {
			return true
		}
	}
	return false
}

// violationMentions is [containsViolation] over a report.
func violationMentions(report *SimReport, op, substr string) bool {
	return report != nil && containsViolation(report.Violations, op, substr)
}
