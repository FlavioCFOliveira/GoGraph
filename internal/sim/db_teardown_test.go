package sim

// db_teardown_test.go — the wiring and the falsifiability proofs for the
// paged store's teardown variant oracles (rmp #2475, re-targeted by sprint 382
// task 3476).
//
// None of these tests calls t.Parallel: [RunDBTeardown] installs the GLOBAL
// metrics sink, so they must not run beside other metrics-emitting work.
//
// Every gate here is proved falsifiable as well as satisfied: the armed fsync
// fault produces the failing teardown whose published error the identity
// clause pins, and the verdict and non-vacuity clauses are each fired on
// doctored evidence.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

// runDBTeardownArm drives one arm and reports the evidence, failing the test on a
// harness error and running the non-vacuity gate before any verdict is read.
func runDBTeardownArm(t *testing.T, cfg DBTeardownConfig) *DBTeardownEvidence {
	t.Helper()
	ev, err := RunDBTeardown(context.Background(), cfg)
	if err != nil {
		t.Fatalf("RunDBTeardown(%s): %v", cfg.Arm, err)
	}
	t.Log(ev.String())
	if v := checkDBTeardownNonVacuity(&ev); len(v) > 0 {
		for _, viol := range v {
			t.Errorf("non-vacuity: %s", viol)
		}
		t.Fatal("the run proved nothing about the teardown; the verdict below would be meaningless")
	}
	return &ev
}

// TestDBTeardown_CancelledContextStillJoinsAndCloses is the cancelled-context
// arm. The paged store's Close documents that ctx bounds its waits: with no
// transaction open, a cancelled context must still stop every goroutine and
// close the store, its only admissible error is the cancellation, and every
// commit acknowledged before the close must still be recoverable.
//
// Whether the final checkpoint completes under the cancelled context is
// LOGGED, not asserted (FinalCheckpointFolded).
func TestDBTeardown_CancelledContextStillJoinsAndCloses(t *testing.T) {
	defer goleak.VerifyNone(t)

	ev := runDBTeardownArm(t, DBTeardownConfig{
		Seed:              0x2475_CA_11_ED,
		Arm:               ArmDBTeardownCancelledCtx,
		Closers:           1,
		CancelBeforeClose: true,
	})
	t.Logf("witness: the final checkpoint under a cancelled context folded=%t (checkpoints %d -> %d)",
		ev.FinalCheckpointFolded(), ev.CheckpointsBefore, ev.CheckpointsAfter)

	for _, viol := range checkDBTeardown(ev) {
		t.Errorf("%s", viol)
	}
}

// TestDBTeardown_ConcurrentClosersObserveOneResult is the clean concurrent arm:
// 16 goroutines mixing the io.Closer and the context-taking Close, plus the two
// serial follow-ups. Every caller must observe the same value.
func TestDBTeardown_ConcurrentClosersObserveOneResult(t *testing.T) {
	defer goleak.VerifyNone(t)

	ev := runDBTeardownArm(t, DBTeardownConfig{
		Seed:    0x2475_C10_5E12,
		Arm:     ArmDBTeardownConcurrentClosers,
		Closers: dbTeardownClosers,
	})
	if !ev.CloseErrNil {
		t.Errorf("a clean teardown published %q; want nil", ev.CloseErr)
	}
	for _, viol := range checkDBTeardown(ev) {
		t.Errorf("%s", viol)
	}
}

// TestDBTeardown_ConcurrentClosersShareTheFailedResult is the arm that makes the
// identity clause discriminating: a one-shot fsync fault inside the close gives
// the teardown a NON-NIL result, and every caller must observe the one
// published value. The durability half matters at least as much: the close
// FAILED, and every commit acknowledged before it must still be recoverable.
func TestDBTeardown_ConcurrentClosersShareTheFailedResult(t *testing.T) {
	defer goleak.VerifyNone(t)

	ev := runDBTeardownArm(t, DBTeardownConfig{
		Seed:         0x2475_FA0_17ED,
		Arm:          ArmDBTeardownConcurrentClosers,
		Closers:      dbTeardownClosers,
		FaultOnClose: true,
	})
	if ev.CloseErrNil {
		t.Fatal("the faulted teardown published nil: this arm cannot show error-value publication")
	}
	if ev.DistinctCloseErrs != 1 {
		t.Errorf("%d distinct error values across %d callers; the close must publish exactly one",
			ev.DistinctCloseErrs, ev.Closers+ev.SerialClosers)
	}
	for _, viol := range checkDBTeardown(ev) {
		t.Errorf("%s", viol)
	}
}

// TestDBTeardown_CloseWaitsForACommitInsideItsFsync is the boundary arm: the
// closers run while one commit is parked INSIDE its WAL fsync (a SimDisk sync
// gate). The paged store's Close waits for every transaction to end, so the
// closers must block until it finishes, the commit must be acknowledged rather
// than failed, and it must be recoverable.
func TestDBTeardown_CloseWaitsForACommitInsideItsFsync(t *testing.T) {
	defer goleak.VerifyNone(t)

	ev := runDBTeardownArm(t, DBTeardownConfig{
		Seed:           0x2475_1F_11_67,
		Arm:            ArmDBTeardownInFlightCommit,
		Closers:        dbTeardownMinClosers,
		InFlightCommit: true,
	})
	if !ev.CloseBlockedOnInFlight {
		t.Error("a closer returned while the commit was still parked inside its fsync")
	}
	for _, viol := range checkDBTeardown(ev) {
		t.Errorf("%s", viol)
	}
}

// healthyDBTeardownEvidence is the shape of a clean concurrent run, taken from
// the arm's own contract, so each sensitivity case below perturbs exactly one
// fact.
func healthyDBTeardownEvidence() DBTeardownEvidence {
	return DBTeardownEvidence{
		Arm:                    ArmDBTeardownConcurrentClosers,
		Closers:                dbTeardownClosers,
		SerialClosers:          2,
		DistinctCloseErrs:      1,
		CloseErrNil:            true,
		AckedCommits:           dbTeardownCommits + dbTeardownWALCommits,
		AckedAfterCheckpoint:   dbTeardownWALCommits,
		AckedKeys:              []string{"acked-0000"},
		CheckpointFound:        true,
		LoopAliveBeforeClose:   true,
		LoopStoppedAfterClose:  true,
		PostCloseCommitRefused: true,
		ReopenClean:            true,
	}
}

// TestDBTeardown_ClausesFire proves every verdict clause is falsifiable. The
// adjudicator is a pure function of the evidence, so each failure it exists to
// catch is injected directly rather than hoped for.
func TestDBTeardown_ClausesFire(t *testing.T) {
	healthy := healthyDBTeardownEvidence()
	if v := checkDBTeardown(&healthy); len(v) != 0 {
		t.Fatalf("the adjudicator rejected a healthy run, so its clauses do not describe the contract:\n%v", v)
	}

	cases := []struct {
		name   string
		mutate func(*DBTeardownEvidence)
		kind   ViolationKind
		want   string
	}{
		{
			name: "the callers observed different error values",
			mutate: func(e *DBTeardownEvidence) {
				e.DistinctCloseErrs = 2
				e.CloseErrNil = false
				e.FaultArmed = true
				e.CloseErrIsSimFault = true
			},
			kind: ViolationOracleDeviation,
			want: "distinct error VALUES",
		},
		{
			name:   "the checkpoint loop was not stopped",
			mutate: func(e *DBTeardownEvidence) { e.LoopStoppedAfterClose = false },
			kind:   ViolationOracleDeviation,
			want:   "answered after the teardown returned",
		},
		{
			name:   "the store was left open",
			mutate: func(e *DBTeardownEvidence) { e.PostCloseCommitRefused = false },
			kind:   ViolationACIDDurability,
			want:   "did not close the store",
		},
		{
			name: "a cancelled close failed for another reason",
			mutate: func(e *DBTeardownEvidence) {
				e.CtxCancelled = true
				e.CloseErrNil = false
				e.CloseErr = "some other failure"
			},
			kind: ViolationOracleDeviation,
			want: "fault-free teardown returned",
		},
		{
			name: "a fault-free teardown failed",
			mutate: func(e *DBTeardownEvidence) {
				e.CloseErrNil = false
				e.CloseErr = "some other failure"
			},
			kind: ViolationOracleDeviation,
			want: "fault-free teardown returned",
		},
		{
			name: "the failure was not the injected one",
			mutate: func(e *DBTeardownEvidence) {
				e.FaultArmed = true
				e.CloseErrNil = false
				e.CloseErr = "something else"
			},
			kind: ViolationOracleDeviation,
			want: "does not carry the injected fsync fault",
		},
		{
			name: "the close did not wait for the in-flight commit",
			mutate: func(e *DBTeardownEvidence) {
				e.InFlightGated = true
				e.GateFired = true
				e.CloseBlockedOnInFlight = false
			},
			kind: ViolationACIDDurability,
			want: "parked inside its WAL fsync",
		},
		{
			name: "the in-flight commit was failed by the teardown",
			mutate: func(e *DBTeardownEvidence) {
				e.InFlightGated = true
				e.GateFired = true
				e.CloseBlockedOnInFlight = true
				e.InFlightCommitErr = "paged: store is closed"
			},
			kind: ViolationACIDDurability,
			want: "must let it finish",
		},
		{
			name:   "an acknowledged commit was lost",
			mutate: func(e *DBTeardownEvidence) { e.MissingAckedKeys = []string{"acked-0003"} },
			kind:   ViolationACIDDurability,
			want:   "did not survive the teardown",
		},
		{
			name:   "the refused commit was resurrected",
			mutate: func(e *DBTeardownEvidence) { e.PostCloseKeyRecovered = true },
			kind:   ViolationACIDAtomicity,
			want:   "nobody was told had committed",
		},
		{
			name:   "the reopen found corruption",
			mutate: func(e *DBTeardownEvidence) { e.ReopenClean = false },
			kind:   ViolationACIDDurability,
			want:   "genuine corruption",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			broken := healthyDBTeardownEvidence()
			tc.mutate(&broken)
			v := checkDBTeardown(&broken)
			if len(v) == 0 {
				t.Fatalf("%q passed the adjudicator: the clause cannot fail and proves nothing", tc.name)
			}
			if !hasViolationKind(v, tc.kind) {
				t.Errorf("%q was not reported as %s:\n%v", tc.name, tc.kind, v)
			}
			found := false
			for _, viol := range v {
				if strings.Contains(viol.Message, tc.want) {
					found = true
				}
			}
			if !found {
				t.Errorf("no violation explains %q (want a message containing %q):\n%v", tc.name, tc.want, v)
			}
		})
	}
}

// TestDBTeardownNonVacuity_ClausesFire proves the coverage preconditions are
// independent of the verdict (rmp #2470): a run that proved nothing must be
// reported by the NON-VACUITY gate and must not be dressed up as a broken
// teardown by the verdict gate.
//
// The first case is the trap #2472 and #2474 both found in this sprint — a clause
// satisfied by definition. A teardown that acknowledged nothing satisfies
// "every acknowledged commit was recovered" over the empty set, and a durable
// image that does not exist satisfies every assertion about its contents.
func TestDBTeardownNonVacuity_ClausesFire(t *testing.T) {
	healthy := healthyDBTeardownEvidence()
	if v := checkDBTeardownNonVacuity(&healthy); len(v) != 0 {
		t.Fatalf("the non-vacuity gate fired on an ample run:\n%v", v)
	}

	// Vacuous in every general respect at once, yet a perfectly clean teardown:
	// nothing acknowledged and no loop to stop.
	vacuous := healthyDBTeardownEvidence()
	vacuous.AckedCommits = 0
	vacuous.AckedAfterCheckpoint = 0
	vacuous.AckedKeys = nil
	vacuous.LoopAliveBeforeClose = false
	v := checkDBTeardownNonVacuity(&vacuous)
	if len(v) != 3 {
		t.Fatalf("non-vacuity reported %d violation(s); want 3 (acked, post-checkpoint acked, live loop):\n%v", len(v), v)
	}
	for _, want := range []string{"empty set", "already flushed", "no goroutine to stop"} {
		found := false
		for _, viol := range v {
			if strings.Contains(viol.Message, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("no non-vacuity violation mentions %q:\n%v", want, v)
		}
	}
	// The separation that matters: a merely-uninformative run is NOT reported as
	// a faulty teardown. The verdict gate sees a clean close and says nothing.
	if cv := checkDBTeardown(&vacuous); len(cv) != 0 {
		t.Errorf("the verdict gate also fired on a merely-uninformative run, so an uninformative run reads as a faulty one:\n%v", cv)
	}

	// The converse: an ample population whose teardown is broken is NOT a
	// non-vacuity problem — it is exactly what the verdict gate owns.
	broken := healthyDBTeardownEvidence()
	broken.MissingAckedKeys = []string{"acked-0001"}
	if nv := checkDBTeardownNonVacuity(&broken); len(nv) != 0 {
		t.Errorf("non-vacuity fired on an ample run whose only problem is a lost commit:\n%v", nv)
	}
	if cv := checkDBTeardown(&broken); !hasViolationKind(cv, ViolationACIDDurability) {
		t.Errorf("a lost acknowledged commit was not reported as a DURABILITY violation:\n%v", cv)
	}

	// The arm-specific floors.
	thin := healthyDBTeardownEvidence()
	thin.Closers = 2
	if nv := checkDBTeardownNonVacuity(&thin); !violationsMention(nv, "concurrent closer") {
		t.Errorf("a 2-closer concurrent arm passed the concurrency floor:\n%v", nv)
	}

	faultless := healthyDBTeardownEvidence()
	faultless.FaultArmed = true
	if nv := checkDBTeardownNonVacuity(&faultless); !violationsMention(nv, "satisfied by the zero value") {
		t.Errorf("an armed fault that produced no error passed the identity-arm floor:\n%v", nv)
	}

	ungated := healthyDBTeardownEvidence()
	ungated.InFlightGated = true
	if nv := checkDBTeardownNonVacuity(&ungated); !violationsMention(nv, "rendezvous never fired") {
		t.Errorf("an in-flight arm whose gate never fired passed the floor:\n%v", nv)
	}
}

// TestDBTeardown_IdentityIsNotClassEquality pins the distinction rmp #2472
// established, on the helper the identity clause is built from: two errors that
// wrap the same sentinel with the same text are the same CLASS and different
// VALUES, and only the value comparison can tell one publication from N
// re-derivations.
func TestDBTeardown_IdentityIsNotClassEquality(t *testing.T) {
	a := fmt.Errorf("sim: db-teardown close: %w", ErrSimFault)
	b := fmt.Errorf("sim: db-teardown close: %w", ErrSimFault)
	if a.Error() != b.Error() {
		t.Fatalf("the two probes do not render identically (%q vs %q), so this test does not pin what it claims", a, b)
	}
	if !errors.Is(a, ErrSimFault) || !errors.Is(b, ErrSimFault) {
		t.Fatal("both probes must carry the same sentinel for the class/value distinction to be the one under test")
	}
	if identicalError(a, b) {
		t.Error("identicalError conflated two distinct values that merely share a class and a message")
	}
	if !identicalError(a, a) {
		t.Error("identicalError failed to recognise a value as itself")
	}
	if !identicalError(nil, nil) {
		t.Error("identicalError treats two nil results as different")
	}
	if identicalError(a, nil) {
		t.Error("identicalError treats a failure and a success as the same result")
	}
	if got := countDistinctErrors([]error{a, b, a, nil}); got != 3 {
		t.Errorf("countDistinctErrors = %d; want 3 (a, b, nil)", got)
	}
	if got := countDistinctErrors([]error{a, a, a}); got != 1 {
		t.Errorf("countDistinctErrors over one repeated value = %d; want 1", got)
	}
}

// violationsMention reports whether any violation's message contains want.
func violationsMention(vs []Violation, want string) bool {
	for _, v := range vs {
		if strings.Contains(v.Message, want) {
			return true
		}
	}
	return false
}
