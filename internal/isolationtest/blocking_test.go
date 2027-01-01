package isolationtest_test

// blocking_test.go — acceptance criterion 2 (rmp #2340): a blocked step is
// detected and reported rather than hanging; and (task 3488, D607) "blocked"
// means the engine reports the session parked in a wait queue
// (internal/waitstate), never that a wall-clock bound elapsed.
//
// # Why Go hooks as well as Cypher statements
//
// Under MVCC-only concurrency control a DML step never blocks: a write-write
// collision is REFUSED rather than queued. The only Cypher waits are DDL ones on
// a store-backed engine (an index build or constraint validation waiting for
// older snapshots; a schema statement waiting for the schema-statement
// serialiser). TestPagedDDLParksBehindOpenWriter exercises the first through the
// real engine; the [Step.Hook] rendezvous tests exercise the harness protocol
// itself, parking through the same seam a wait point uses.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/isolationtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/waitstate"
)

// gateSpec builds a two-session spec in which s1's step blocks on a channel that
// s2's step closes, under the given explicit permutation.
func gateSpec(name string, perm []string) (*isolationtest.Spec, chan struct{}) {
	release := make(chan struct{})
	return &isolationtest.Spec{
		Name: name,
		Sessions: []*isolationtest.Session{
			{
				Name: "s1",
				Steps: []isolationtest.Step{{
					Name:  "hold",
					Label: "<block until released>",
					Hook:  func(ctx context.Context) error { return parkUntil(ctx, release) },
				}},
			},
			{
				Name: "s2",
				Steps: []isolationtest.Step{
					{Name: "poke", Label: "<release>", Hook: func(context.Context) error {
						close(release)
						return nil
					}},
					{Name: "after", Query: "RETURN 1 AS ok"},
				},
			},
		},
		Permutations: [][]string{perm},
	}, release
}

// TestBlockedStepIsReportedNotHung is the criterion proper: a step that has not
// returned within the block timeout must be REPORTED as waiting, the run must
// continue, and the step's later completion must be reported too.
//
// The test's own deadline is what proves "not hung": the whole run is given far
// less time than a hang would take, so an implementation that waited for the
// blocked step would fail here rather than time out the package.
func TestBlockedStepIsReportedNotHung(t *testing.T) {
	t.Parallel()
	spec, _ := gateSpec("blocking-detected", []string{"hold", "poke", "after"})
	r := &isolationtest.Runner{NewEngine: memEngine, PermutationTimeout: 10 * time.Second}

	done := make(chan string, 1)
	go func() { done <- runToStringNoFatal(t, spec, r) }()

	var transcript string
	select {
	case transcript = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the runner HUNG on a blocked step; blocking detection is not bounded")
	}

	if !strings.Contains(transcript, "step hold: <block until released> <waiting ...>") {
		t.Errorf("blocked step was not reported as waiting:\n%s", transcript)
	}
	if !strings.Contains(transcript, "step hold: <... completed>") {
		t.Errorf("released step's completion was not reported:\n%s", transcript)
	}
	// Ordering is the substantive claim: `waiting` must precede `poke`, and the
	// completion must follow it. Anything else would mean the harness reported a
	// block it had not actually observed.
	iWait := strings.Index(transcript, "step hold: <block until released> <waiting ...>")
	iPoke := strings.Index(transcript, "step poke:")
	iDone := strings.Index(transcript, "step hold: <... completed>")
	if iWait >= iPoke || iPoke >= iDone {
		t.Errorf("transcript order is wrong: waiting@%d poke@%d completed@%d\n%s", iWait, iPoke, iDone, transcript)
	}
}

// TestBlockedSessionCannotBeHandedItsNextStep pins the invalid-permutation
// guard. PostgreSQL calls an interleaving that hands a blocked session another
// step invalid, and cancels it after a timeout; this harness reports it
// immediately and by name, which is strictly better because it is deterministic
// and it says WHICH step is stuck.
func TestBlockedSessionCannotBeHandedItsNextStep(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	defer close(release) // let the parked goroutine exit when the test ends
	spec := &isolationtest.Spec{
		Name: "blocking-invalid",
		Sessions: []*isolationtest.Session{
			{
				Name: "s1",
				Steps: []isolationtest.Step{
					{Name: "hold", Label: "<block forever>", Hook: func(ctx context.Context) error { return parkUntil(ctx, release) }},
					{Name: "next", Query: "RETURN 1 AS ok"},
				},
			},
		},
		Permutations: [][]string{{"hold", "next"}},
	}
	r := &isolationtest.Runner{NewEngine: memEngine, PermutationTimeout: 10 * time.Second}
	transcript := runToStringNoFatal(t, spec, r)
	if !strings.Contains(transcript, "INVALID PERMUTATION") {
		t.Errorf("handing a blocked session its next step was not reported as invalid:\n%s", transcript)
	}
	if !strings.Contains(transcript, "still blocked on hold") {
		t.Errorf("the invalid-permutation report does not name the stuck step:\n%s", transcript)
	}
}

// TestNoGoGraphStepBlocks records, as an executable assertion rather than as a
// comment, the engine property this file's header rests on: across every
// interleaving of every shipped spec, no Cypher step is ever observed to block.
//
// It is the counterpart of the synthetic tests above. They prove the harness can
// see a block; this proves GoGraph does not produce one — so if a future change
// introduces a wait on the write path, THIS test is what says so, and says it in
// the one place a reader would look for the claim.
func TestNoGoGraphStepBlocks(t *testing.T) {
	t.Parallel()
	for _, s := range []*isolationtest.Spec{lostUpdateSpec(), writeSkewSpec(), bankTransferSpec()} {
		t.Run(s.Name, func(t *testing.T) {
			t.Parallel()
			transcript := runToString(t, s, memRunner())
			if strings.Contains(transcript, "<waiting ...>") {
				t.Errorf("spec %s has a step that blocked; GoGraph's concurrency control is MVCC alone and "+
					"nothing on these paths should wait. Transcript:\n%s", s.Name, transcript)
			}
			if strings.Contains(transcript, "INVALID PERMUTATION") || strings.Contains(transcript, "NEVER COMPLETED") {
				t.Errorf("spec %s produced an unrunnable interleaving:\n%s", s.Name, transcript)
			}
		})
	}
}

// parkUntil waits for release (or ctx's end) the way an engine wait point
// does: parked in the session's wait state, blocked while release is open.
func parkUntil(ctx context.Context, release <-chan struct{}) error {
	if ws := waitstate.From(ctx); ws != nil {
		ws.Park(func() bool {
			select {
			case <-release:
				return false
			default:
				return true
			}
		})
		defer ws.Unpark()
	}
	select {
	case <-release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestSlowStepIsNotBlocked: a step that takes longer than the 2 s after
// which a step once counted as blocked, but waits in no wait queue is reported finished at its
// launch point, not `<waiting ...>` (task 3488, D607: DD05 and AB02 flipped
// under host load). The delay is real, not simulated: it is the property.
func TestSlowStepIsNotBlocked(t *testing.T) {
	t.Parallel()
	const delay = 2100 * time.Millisecond
	spec := &isolationtest.Spec{
		Name: "slow-not-blocked",
		Sessions: []*isolationtest.Session{
			{Name: "s1", Steps: []isolationtest.Step{{Name: "slow", Label: "<sleep>", Hook: func(ctx context.Context) error {
				select {
				case <-time.After(delay):
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}}},
			{Name: "s2", Steps: []isolationtest.Step{{Name: "after", Query: "RETURN 1 AS ok"}}},
		},
		Permutations: [][]string{{"slow", "after"}},
	}
	transcript := runToString(t, spec, &isolationtest.Runner{NewEngine: memEngine})
	want := "step slow: <sleep>\nstep after: RETURN 1 AS ok\n"
	if !strings.Contains(transcript, want) || strings.Contains(transcript, "<waiting ...>") {
		t.Fatalf("a slow step that parks nowhere was not reported finished at its launch point; want %q in:\n%s", want, transcript)
	}
}

// TestUnparkedHangFailsTheRun: a step that neither finishes nor parks fails
// the run with ErrHang once the hang guard elapses, instead of being reported
// `<waiting ...>`.
func TestUnparkedHangFailsTheRun(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	defer close(release)
	spec := &isolationtest.Spec{
		Name: "hang-guard",
		Sessions: []*isolationtest.Session{{Name: "s1", Steps: []isolationtest.Step{{Name: "stuck", Label: "<unparked wait>",
			Hook: func(ctx context.Context) error {
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}}}}},
	}
	var b strings.Builder
	err := (&isolationtest.Runner{NewEngine: memEngine, HangTimeout: 50 * time.Millisecond}).Run(context.Background(), spec, &b)
	if !errors.Is(err, isolationtest.ErrHang) {
		t.Fatalf("Run = %v, want ErrHang; transcript:\n%s", err, b.String())
	}
	if strings.Contains(b.String(), "<waiting ...>") {
		t.Fatalf("an unparked step was reported waiting:\n%s", b.String())
	}
}

// TestPagedDDLParksBehindOpenWriter: on the paged engine a CREATE INDEX waits
// for the open writer's snapshot (paged awaitSnapshotsFrom, reported through
// internal/waitstate): `<waiting ...>` at its launch, completed after the
// writer commits. Without the seam the harness would neither see it parked
// nor see it finish, and would fail on the hang guard.
func TestPagedDDLParksBehindOpenWriter(t *testing.T) {
	t.Parallel()
	spec := &isolationtest.Spec{
		Name:  "paged-ddl-parks",
		Setup: []isolationtest.Step{{Name: "seed", Query: "CREATE (:L {name:'a', s:'x'})"}},
		Sessions: []*isolationtest.Session{
			{Name: "s1", Setup: []isolationtest.Step{{Name: "s1b", Ctl: isolationtest.Begin}}, Steps: []isolationtest.Step{
				{Name: "s1w", Query: "MATCH (n:L {name:'a'}) SET n.s = 'y' RETURN n.s AS s"},
				{Name: "s1c", Ctl: isolationtest.Commit},
			}},
			{Name: "s2", Steps: []isolationtest.Step{{Name: "s2ix", Query: "CREATE INDEX l_s FOR (n:L) ON (n.s)"}}},
		},
		Permutations: [][]string{{"s1w", "s2ix", "s1c"}},
	}
	transcript := runToString(t, spec, &isolationtest.Runner{NewEngine: pagedEngine, HangTimeout: 20 * time.Second})
	iWait := strings.Index(transcript, "step s2ix: CREATE INDEX l_s FOR (n:L) ON (n.s) <waiting ...>")
	iCommit := strings.Index(transcript, "step s1c: COMMIT")
	iDone := strings.Index(transcript, "step s2ix: <... completed>")
	if iWait < 0 || iCommit < iWait || iDone < iCommit {
		t.Fatalf("CREATE INDEX was not reported parked behind the open writer and completed after its commit "+
			"(waiting@%d commit@%d completed@%d):\n%s", iWait, iCommit, iDone, transcript)
	}
}

// runToStringNoFatal is [runToString] for tests that must inspect the transcript
// even when the run reported an error, and that may be called off the test
// goroutine (where t.Fatal is not allowed).
func runToStringNoFatal(t *testing.T, s *isolationtest.Spec, r *isolationtest.Runner) string {
	t.Helper()
	var b strings.Builder
	if err := r.Run(context.Background(), s, &b); err != nil {
		b.WriteString("RUN ERROR: " + err.Error() + "\n")
	}
	return b.String()
}
