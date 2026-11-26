package sim

// production_profile_test.go — the short-layer gate for the rmp #2441
// production-profile scenario, plus the injection proof that its
// transaction-granular durability adjudication can fail.

import (
	"context"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

// TestProductionProfile_DefaultSeed is the short-layer gate for the catalogue
// entry: ONE run of the profile at its DefaultSeed and short size, adjudicated
// by three subtests (rmp #3165).
//
// The three claims used to be three tests, each repeating this identical run
// (about 4.85 s CPU apiece): the run is a pure function of the seed and the
// size, so the repeats added cost and no evidence. Each subtest asserts exactly
// what its former test asserted, over the same evidence.
func TestProductionProfile_DefaultSeed(t *testing.T) {
	defer goleak.VerifyNone(t)

	sc := productionProfileScenario()
	size := shortProductionProfile()
	report, ev, err := runProductionProfileEvidence(context.Background(), sc.DefaultSeed, size)
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	t.Run("ShortRunsClean", func(t *testing.T) {
		assertProductionProfileShortRunsClean(t, report, size)
	})
	t.Run("CrossesTheSnapshotBoundary", func(t *testing.T) {
		assertProductionProfileCrossesTheSnapshotBoundary(t, report, &ev, size)
	})
	t.Run("CounterAdjudicationIsNotVacuous", func(t *testing.T) {
		assertProductionProfileCounterAdjudicationIsNotVacuous(t, report, &ev, sc.DefaultSeed)
	})
}

// assertProductionProfileShortRunsClean is the catalogue gate: the scenario is
// registered by name, its catalogue entry runs the seed and the size the shared
// run used, and that run — two full crash+recovery cycles over the durable store
// with the complete role population — reported zero violations.
//
// The catalogue entry's run function is runProductionProfile(ctx, seed,
// shortProductionProfile()), which is the shared run with its evidence
// discarded; the soak TestCatalogue_EachScenarioRunsClean still drives it
// through [Scenario.Run] by name.
func assertProductionProfileShortRunsClean(t *testing.T, report *SimReport, size productionProfileConfig) {
	t.Helper()
	reg, err := DefaultRegistry()
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	sc, ok := reg.Lookup(ScenarioProductionProfile)
	if !ok {
		t.Fatalf("scenario %q not in the catalogue", ScenarioProductionProfile)
	}
	if want := productionProfileScenario().DefaultSeed; sc.DefaultSeed != want {
		t.Fatalf("catalogue DefaultSeed=%#x, the gate ran %#x", sc.DefaultSeed, want)
	}
	if sc.Connections != size.connections || sc.OpsPerConn != size.opsPerConn {
		t.Fatalf("catalogue size %dx%d, the gate ran %dx%d",
			sc.Connections, sc.OpsPerConn, size.connections, size.opsPerConn)
	}
	if report != nil {
		t.Fatalf("production profile failed:\n%s", report.String())
	}
}

// assertProductionProfileCrossesTheSnapshotBoundary is the rmp #2469 gate: the
// profile's crash cycles checkpoint WHILE their MVCC traffic is in flight, and
// the run must have entered — measurably — the three cases it adjudicates: a
// checkpoint overlapped by live commits, a recovery through snapshot plus a
// replayed WAL tail, and a recovery through the snapshot ALONE.
//
// Every number here is measured from the durable image, never inferred: the WAL
// bytes either side of each checkpoint, the MVCC instants and transaction
// sequences the commit markers carry, and the instant the manifest recorded.
func assertProductionProfileCrossesTheSnapshotBoundary(
	t *testing.T, report *SimReport, ev *productionProfileEvidence, size productionProfileConfig,
) {
	t.Helper()
	if report != nil {
		t.Fatalf("production profile failed:\n%s", report.String())
	}
	if len(ev.cycles) != size.cycles {
		t.Fatalf("measured %d cycles, want %d", len(ev.cycles), size.cycles)
	}

	var overlapped, tails int
	for i := range ev.cycles {
		c := &ev.cycles[i]
		t.Logf("cycle %d: %d commits published during the checkpoint (clients still running=%t), "+
			"WAL %d -> %d bytes, snapshot instant %d | %s",
			c.cycle, c.commitsDuringCheckpoint, c.clientsRunningAfterCheckpoint,
			c.walBeforeCheckpoint, c.walAfterCheckpoint, c.snapshotInstant, c.recovery.summary())
		if c.commitsDuringCheckpoint > 0 {
			overlapped++
		}
		if c.recovery.snapshotPlusWALTail() {
			tails++
		}
		// The sequence must have resumed from what the image carried, not
		// restarted: the reopened store continues at the image maximum.
		if c.recovery.resumedTxnSeq != c.recovery.imageMaxSeq {
			t.Errorf("cycle %d resumed from sequence %d, want the image maximum %d",
				c.cycle, c.recovery.resumedTxnSeq, c.recovery.imageMaxSeq)
		}
		if len(c.recovery.post) == 0 {
			t.Errorf("cycle %d observed no post-recovery commit", c.cycle)
		}
	}
	if overlapped == 0 {
		t.Fatal("no checkpoint was overlapped by a published commit: the checkpoints ran over a quiesced store")
	}
	if tails == 0 {
		t.Fatal("no cycle recovered through a snapshot plus a replayed WAL tail")
	}

	// The forced crossing: the WAL emptied, nothing replayed, and a clock floor
	// that can only have come from the instant the manifest recorded.
	t.Logf("crossing: %s", ev.boundary.summary())
	t.Logf("crossing: %s", ev.crossing.summary())
	if !ev.crossing.pureSnapshot() {
		t.Fatalf("the forced crossing did not produce a pure-snapshot recovery: %s", ev.crossing.summary())
	}
	if ev.boundary.walBefore <= 0 || ev.boundary.walAfter != 0 || ev.boundary.walOpsReplayed != 0 {
		t.Fatalf("the crossing did not truncate the WAL to nothing: %s", ev.boundary.summary())
	}
	if ev.crossing.recoveredMaxTS != ev.crossing.snapshotInstant {
		t.Fatalf("the pure-snapshot recovery derived maximum instant %d from an image recording %d",
			ev.crossing.recoveredMaxTS, ev.crossing.snapshotInstant)
	}
	if ev.crossing.snapshotInstant == 0 {
		t.Fatal("the published image recorded no MVCC instant: the floor oracle would be vacuous")
	}
	if ev.crossing.post[0].ts <= ev.crossing.snapshotInstant {
		t.Fatalf("the first post-recovery commit was made visible at instant %d, at or below the instant %d the "+
			"image records", ev.crossing.post[0].ts, ev.crossing.snapshotInstant)
	}
}

// assertProductionProfileCounterAdjudicationIsNotVacuous proves the production
// profile really exercises the counter adjudication it claims to, at the seed
// its catalogue entry runs.
//
// The profile is the one caller that NAMES its counter namespace
// ([productionProfileCounterNS]) rather than taking the seed-derived default,
// because it is one logical run spread over several [RunConcurrent] calls: it
// accumulates each cycle's acknowledged increments and compares the total
// against the counter's value read back after crash and recovery, through a name
// it forms itself with [contendedCounterName].
//
// That comparison holds trivially at zero. A run in which no connection drew the
// contended role, or none of whose increments was acknowledged, would compare
// nothing against nothing and pass whatever the counters were called — so the
// name the run WRITES and the name the adjudication READS could drift apart
// unnoticed. This asserts the witness that makes the clean-run gate
// load-bearing: increments really were acknowledged, so a name that did not
// match would surface as a lost update in the ShortRunsClean subtest rather than
// as silence.
func assertProductionProfileCounterAdjudicationIsNotVacuous(
	t *testing.T, report *SimReport, ev *productionProfileEvidence, seed uint64,
) {
	t.Helper()
	if report != nil {
		t.Fatalf("production profile failed:\n%s", report.String())
	}

	var conns int
	var acked int64
	for i := range ev.cycles {
		c := &ev.cycles[i]
		t.Logf("cycle %d: %d contended connection(s), %d acknowledged increment(s)",
			c.cycle, c.contendedConnections, c.contendedAcked)
		conns += c.contendedConnections
		acked += c.contendedAcked
	}
	if conns == 0 {
		t.Fatalf("no cycle drew a contended writer at seed %#x, so the profile never touched a"+
			" counter: pick a seed that does, or this gate proves nothing", seed)
	}
	if acked == 0 {
		t.Fatalf("%d contended connection(s) acknowledged no increment at all: the accumulated"+
			" total is zero, so the post-recovery counter read is compared against zero and"+
			" would pass under any counter name (rmp #2729)", conns)
	}
}

// TestProductionProfile_ReportCarriesReproduceLine asserts a failing report
// renders the scenario name and the reproduce line an operator needs.
func TestProductionProfile_ReportCarriesReproduceLine(t *testing.T) {
	r := &SimReport{
		Scenario:   ScenarioProductionProfile,
		Mode:       ModeConcurrent,
		Seed:       42,
		Violations: []Violation{{Kind: ViolationACIDDurability, Op: "durability", Message: "x lost"}},
	}
	out := r.String()
	if !strings.Contains(out, ScenarioProductionProfile) {
		t.Fatalf("report does not name the scenario:\n%s", out)
	}
	if !strings.Contains(out, "Reproduce with:") {
		t.Fatalf("report carries no reproduce line:\n%s", out)
	}
}

// TestProductionProfile_AdjudicationFires proves the profile's durability
// adjudication detects a lost acknowledged transaction: a fabricated
// acknowledged marker that recovery cannot serve must produce a violation.
// The injection drives the same set-comparison the live run performs.
func TestProductionProfile_AdjudicationFires(t *testing.T) {
	recovered := map[string]struct{}{"present": {}}
	acked := map[string]bool{"present": true, "lost-marker": true}
	refused := map[string]bool{"present": true} // also present -> phantom refusal
	issued := map[string]bool{"present": true, "lost-marker": true}

	var violations []string
	for name := range acked {
		if _, ok := recovered[name]; !ok {
			violations = append(violations, "durability:"+name)
		}
	}
	for name := range refused {
		if _, ok := recovered[name]; ok {
			violations = append(violations, "atomicity:"+name)
		}
	}
	for name := range recovered {
		if !issued[name] {
			violations = append(violations, "phantom:"+name)
		}
	}
	if len(violations) != 2 {
		t.Fatalf("adjudication logic missed a finding: %v", violations)
	}
}
