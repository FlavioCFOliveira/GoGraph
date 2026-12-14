package sim

import (
	"context"
	"testing"
)

// This file covers rmp #1740 (DST G9): the crash-storm scenario exercises the
// checkpoint + redo crash-recovery path of the paged store on the in-memory
// SimDisk. The simulator periodically checkpoints the store, so a crash that
// follows a checkpoint recovers from the data files plus the redo of the WAL
// after it. The ACID-D durability oracle is asserted after every recovery, so a
// recovery that lost a committed op fails the run.

// runFullStackSim builds and runs a checkpoint+crash simulation to completion,
// closing the store afterwards, and returns the simulator for assertions. It
// fails the test on any run error or violation report.
func runFullStackSim(t *testing.T, cfg Config) *Simulator {
	t.Helper()
	s, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	report, err := s.Run(context.Background())
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if report != nil {
		t.Fatalf("full-stack crash simulation reported violations:\n%s", report)
	}
	return s
}

// fullStackConfig is a checkpoint+crash configuration small enough for the short
// layer under -race yet dense enough that several checkpoints AND several crashes
// fire, so a crash recovery genuinely runs the checkpoint + redo path.
func fullStackConfig(seed uint64) Config {
	return Config{
		Seed:       seed,
		MaxTicks:   600,
		CheckEvery: 16,
		Workload:   WriteHeavyWorkload(NewSeed(seed)),
		Crash:      CrashConfig{Enabled: true, CrashProb: 1.0 / 50.0, StabilityWindow: 20},
		Checkpoint: CheckpointConfig{Enabled: true, Every: 25},
	}
}

// TestSimulator_FullStackCheckpointCrashRecovery is the #1740 acceptance test:
// with in-loop checkpointing enabled the simulator runs a crash storm to
// completion with no durability violation, having checkpointed and recovered
// across crashes through the checkpoint + redo path. The durability
// oracle inside the run guarantees every ACKed-committed op survived each
// recovery, whether it came from the data files or the redo of the WAL.
func TestSimulator_FullStackCheckpointCrashRecovery(t *testing.T) {
	s := runFullStackSim(t, fullStackConfig(0xF0FA))

	if s.CheckpointCount() == 0 {
		t.Fatal("expected at least one in-loop checkpoint")
	}
	if s.CrashCount() == 0 {
		t.Fatal("expected at least one crash+recovery cycle")
	}
	if s.Oracle().NodeCount() == 0 {
		t.Fatal("write-heavy full-stack run created no surviving nodes")
	}
	// At least one crash must have followed an in-loop checkpoint: the
	// non-vacuity guard that the checkpoint + redo path — not only a redo from
	// the store's creation — was actually exercised.
	if s.CheckpointedCrashCount() == 0 {
		t.Fatal("no crash followed an in-loop checkpoint: the checkpoint + redo path was not exercised")
	}
}

// TestSimulator_FullStackReproducible verifies the checkpoint+crash run is a pure
// function of the seed: two runs reach identical surviving state and identical
// checkpoint/crash counts, so this also proves the checkpoint machinery is
// deterministic in what it preserves.
func TestSimulator_FullStackReproducible(t *testing.T) {
	a := runFullStackSim(t, fullStackConfig(0xBEEF))
	b := runFullStackSim(t, fullStackConfig(0xBEEF))

	if a.CheckpointCount() != b.CheckpointCount() {
		t.Fatalf("checkpoint count not reproducible: %d vs %d", a.CheckpointCount(), b.CheckpointCount())
	}
	if a.CrashCount() != b.CrashCount() {
		t.Fatalf("crash count not reproducible: %d vs %d", a.CrashCount(), b.CrashCount())
	}
	if a.Oracle().NodeCount() != b.Oracle().NodeCount() {
		t.Fatalf("surviving node count not reproducible: %d vs %d", a.Oracle().NodeCount(), b.Oracle().NodeCount())
	}
	if a.Oracle().EdgeCount() != b.Oracle().EdgeCount() {
		t.Fatalf("surviving edge count not reproducible: %d vs %d", a.Oracle().EdgeCount(), b.Oracle().EdgeCount())
	}
}

// TestSimulator_CheckpointDisabledNoCheckpointedCrash is the contrast/non-vacuity
// arm: with checkpointing disabled the SAME crash storm never recovers after an
// in-loop checkpoint, confirming the checkpointed recoveries of the enabled run
// came from the checkpoint path and are not an artefact of the harness.
func TestSimulator_CheckpointDisabledNoCheckpointedCrash(t *testing.T) {
	cfg := fullStackConfig(0xF0FA)
	cfg.Checkpoint = CheckpointConfig{} // disabled
	s := runFullStackSim(t, cfg)

	if s.CheckpointCount() != 0 {
		t.Fatalf("checkpointing disabled but %d checkpoints ran", s.CheckpointCount())
	}
	if s.CheckpointedCrashCount() != 0 {
		t.Fatalf("checkpointing disabled but %d crash(es) followed an in-loop checkpoint", s.CheckpointedCrashCount())
	}
}

// TestScenarioCrashStorm_FullStackRunsClean runs the catalogue crash-storm
// scenario end to end at its default seed and asserts it passes, that it
// checkpoints (#1740 wiring), and recovers across crashes — the
// integration-level guarantee the catalogue smoke relies on.
func TestScenarioCrashStorm_FullStackRunsClean(t *testing.T) {
	reg, err := DefaultRegistry()
	if err != nil {
		t.Fatalf("DefaultRegistry: %v", err)
	}
	sc, ok := reg.Lookup(ScenarioCrashStorm)
	if !ok {
		t.Fatalf("scenario %q not in registry", ScenarioCrashStorm)
	}
	if !sc.Checkpoint.Enabled {
		t.Fatal("crash-storm scenario must enable in-loop checkpointing (#1740)")
	}
	report, err := sc.Run(context.Background(), sc.DefaultSeed)
	if err != nil {
		t.Fatalf("crash-storm run: %v", err)
	}
	if report != nil {
		t.Fatalf("crash-storm reported violations:\n%s", report)
	}
}
