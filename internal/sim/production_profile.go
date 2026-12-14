package sim

// production_profile.go — the named production-profile scenario (rmp #2441):
// one command that simulates a realistic multi-client production environment
// over the DURABLE store and reports MVCC, concurrency, and durability
// evidence.
//
// The profile combines every role this sprint built, at production-like
// concurrency, over the checkpoint-backed SimDisk store, in CRASH CYCLES:
//
//	cycle: open the durable store → serve it over the real Bolt wire → drive a
//	mixed population (contended and disjoint transactional writers with mixed
//	transaction sizes, atomic-batch writers, during-run isolation readers,
//	same-connection RYOW probes, plain writers/readers and overload traffic) →
//	CHECKPOINT while that traffic is in flight → join every client and the
//	server → CRASH the disk (a HOST crash, [SimDisk.CrashHost]) → reopen through real recovery
//	(checkpoint + redo of the WAL tail) → adjudicate → commit post-recovery beacons.
//
// The run then forces ONE pure-checkpoint crossing: a checkpoint with nothing
// committed after it, a crash, and a reopen whose redo applies nothing.
//
// # Why the checkpoint is in the cycle (rmp #2469)
//
// Without it every recovery re-derives the MVCC clock from a complete WAL, so
// the case that matters is never entered: the commits before the checkpoint's
// redo position are no longer scanned, leaving the checkpoint record's clock
// floor as their only durable record. The checkpoint runs CONCURRENTLY with the
// MVCC traffic — a checkpoint taken over a quiesced store proves nothing about a
// production one — and the overlap is measured (the MVCC clock advances by one
// per published commit) rather than assumed.
//
// The durability oracle is TRANSACTION-GRANULAR, using the rmp #2439 ledgers
// accumulated across cycles: every acknowledged transaction marker and every
// acknowledged autocommit name must be recovered (acked ⊆ recovered); every
// refused marker and explicitly-failed name must be absent; and the recovered
// set must contain nothing the run never issued (recovered ⊆ issued). The
// contended counters carry across cycles: each cycle's recovered counter value
// must equal the accumulated acknowledged increments — zero lost updates
// across crashes. The during-run oracles (rmp #2440) run inside every cycle
// and must stay silent.

import (
	"context"
	"fmt"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
)

// ScenarioProductionProfile is the catalogue key of the production-profile
// scenario.
const ScenarioProductionProfile = "production-profile"

// productionProfileCheckpointLead is how many durable syncs the cycle waits for
// before taking its checkpoint, so the checkpoint lands INSIDE the traffic
// rather than before it starts or after it drains. It is deliberately small
// relative to the op budget: the point is a checkpoint with commits still
// arriving, not a checkpoint at a particular commit.
const productionProfileCheckpointLead = 6

// productionProfileWaitBudget bounds the wait for that durable progress. It is a
// liveness backstop, never a correctness knob: on expiry the cycle checkpoints
// anyway and the overlap gate below reports what was actually measured.
const productionProfileWaitBudget = 30 * time.Second

// productionProfileConfig sizes one profile run. The short-layer defaults keep
// the whole scenario well inside the package's 60s budget; the soak layer
// runs the full-scale configuration (see production_profile_soak_test.go).
type productionProfileConfig struct {
	connections int
	opsPerConn  int
	cycles      int
	counters    int
}

// reproCall renders the exact Go call that reproduces a run at this size.
//
// The configuration is test-local — [shortProductionProfile] and
// [soakProductionProfile] are the two values, and neither is expressible on the
// cmd/sim command line — so a report from this scenario carries the call rather
// than a command that would run a different scale and report success (rmp
// #2621).
func (c productionProfileConfig) reproCall(seed uint64) string {
	return fmt.Sprintf(
		"runProductionProfile(ctx, %#x, productionProfileConfig{connections: %d, opsPerConn: %d, "+
			"cycles: %d, counters: %d})  [Go call: the size is test-local and has no cmd/sim flag]",
		seed, c.connections, c.opsPerConn, c.cycles, c.counters)
}

// shortProductionProfile is the short-layer size: enough concurrency and
// enough cycles to exercise every role, conflict, and two real crash+recovery
// boundaries.
func shortProductionProfile() productionProfileConfig {
	return productionProfileConfig{connections: 24, opsPerConn: 8, cycles: 2, counters: 2}
}

// productionProfileCounterNS is the namespace this scenario's shared contended
// counters live in (rmp #2729).
//
// It is NAMED rather than left to [RunConcurrent]'s seed-derived default because
// the scenario is ONE logical run spread over several calls: each cycle drives
// its own [RunConcurrent] against a freshly reopened store with a per-cycle
// seed, and the adjudication below accumulates every cycle's acknowledged
// increments and compares the total against the counter's value after recovery.
// A per-call namespace would give each cycle fresh counters and turn that
// accumulated total into a comparison against zero.
//
// The cycles are strictly sequential — the cycle loop opens, runs, crashes and
// reopens before the next begins — so exactly one run holds this namespace at
// any moment, which is what the namespace lease requires.
const productionProfileCounterNS = "production-profile"

// productionProfileMix is the role population: transactional writers with
// mixed sizes (contended and disjoint), atomic-batch writers, during-run
// oracle readers, RYOW probes, plain writers and readers, and overload
// traffic.
func productionProfileMix() *ConcurrentMix {
	return &ConcurrentMix{
		WriterWeight:      0.10,
		ReaderWeight:      0.10,
		OverloadWeight:    0.05,
		TxWriterWeight:    0.20,
		TxContendedWeight: 0.25,
		BatchWriterWeight: 0.15,
		IsoReaderWeight:   0.10,
		RYOWWriterWeight:  0.05,
	}
}

// productionProfileScenario builds the catalogue entry. The run override owns
// the whole multi-cycle crash protocol, so the scenario is ModeConcurrent for
// reporting purposes but never dispatches through the generic runner.
func productionProfileScenario() Scenario {
	return Scenario{
		Name: ScenarioProductionProfile,
		Description: "production profile: mixed transactional/batch/reader/overload population over the durable store, " +
			"with crash cycles, checkpoints taken inside live traffic, transaction-granular durability adjudication, " +
			"and MVCC clock recovery across the checkpoint boundary",
		Mode:        ModeConcurrent,
		DefaultSeed: 0x9600D0C5,
		Connections: shortProductionProfile().connections,
		OpsPerConn:  shortProductionProfile().opsPerConn,
		run: func(ctx context.Context, seed uint64) (*SimReport, error) {
			return runProductionProfile(ctx, seed, shortProductionProfile())
		},
	}
}

// productionProfileCycleEvidence is what one crash cycle measured about its
// checkpoint and the recovery that followed it. It is kept so the run — and a
// test — can prove the cycle entered the cases it claims rather than assuming
// it did.
type productionProfileCycleEvidence struct {
	cycle int
	// commitsDuringCheckpoint is how far the MVCC clock advanced across the
	// checkpoint call: one instant per published commit, so a positive value is
	// MEASURED evidence that MVCC traffic overlapped the checkpoint.
	commitsDuringCheckpoint uint64
	// clientsRunningAfterCheckpoint records that the client population had not
	// drained when the checkpoint returned. It is the coarser half of the same
	// question, and it holds even in the cycle where no commit happened to land
	// inside the window.
	clientsRunningAfterCheckpoint bool
	// contendedConnections is how many of this cycle's connections drew the
	// contended-writer role. The draw is seeded, so a cycle can legitimately get
	// NONE — the case that used to crash the process at the counter adjudication
	// (rmp #2552). Recording it lets a test prove a run entered that case.
	contendedConnections int
	// contendedAcked is how many read-modify-write increments this cycle
	// acknowledged, summed over the counters. It is the non-vacuity witness for
	// the counter adjudication (rmp #2729): the accumulated total is compared
	// against the value read back after recovery, and a comparison of zero
	// against zero would hold however the counters were named. A positive value
	// is what makes the post-recovery read prove that the names the run WROTE are
	// the names the adjudication LOOKS UP.
	contendedAcked int64
	// recovery is what the post-crash reopen measured (rmp #2469).
	recovery pagedClockRecovery
}

// productionProfileEvidence is what one profile run measured, across its crash
// cycles and its forced pure-snapshot crossing.
type productionProfileEvidence struct {
	cycles []productionProfileCycleEvidence
	// boundary is the measured pure-checkpoint crossing.
	boundary checkpointBoundary
	// crossing is the MVCC clock evidence of the recovery that crossing
	// produced.
	crossing pagedClockRecovery
}

// runProductionProfile executes the profile once and returns a report (nil ==
// passed) or a harness error.
func runProductionProfile(ctx context.Context, seed uint64, size productionProfileConfig) (*SimReport, error) {
	report, _, err := runProductionProfileEvidence(ctx, seed, size)
	return report, err
}

// runProductionProfileEvidence is the body of [runProductionProfile], returning
// the measurements as well as the verdict so a test can assert the run was not
// vacuous — that a checkpoint really overlapped live MVCC traffic, that a
// recovery really went through checkpoint plus redo, and that one really went
// through the checkpoint alone.
func runProductionProfileEvidence(ctx context.Context, seed uint64, size productionProfileConfig) (*SimReport, productionProfileEvidence, error) {
	disk := NewSimDisk(NewSeed(seed^durableDiskSeedMix), 0)
	// The cycle checkpoints, so recovery starts at a checkpoint and redoes the
	// WAL tail after it (rmp #2469).
	cfg := fullStackStoreConfig()
	var ev productionProfileEvidence

	// Ledgers accumulated across every cycle (the durable store persists, so
	// the oracle must too).
	var (
		ackedSet    = make(map[string]bool)
		refusedSet  = make(map[string]bool)
		issuedSet   = make(map[string]bool)
		expectedCtr = make([]int64, size.counters)
		violations  []Violation
	)
	fail := func(op, format string, args ...any) {
		violations = append(violations, Violation{
			Kind: ViolationACIDDurability, Op: op, Message: fmt.Sprintf(format, args...),
		})
	}

	for cycle := 0; cycle < size.cycles && len(violations) == 0; cycle++ {
		st, err := OpenSimStore(disk, cfg)
		if err != nil {
			return nil, ev, fmt.Errorf("sim: production profile cycle %d open: %w", cycle, err)
		}
		srv, err := newSimServerWithLogger(st.Engine(), clock.Real(), quietSimLogger())
		if err != nil {
			_ = st.Close()
			return nil, ev, fmt.Errorf("sim: production profile cycle %d server: %w", cycle, err)
		}

		// The client population runs in the background so the checkpoint below
		// lands while transactions are in flight. RunConcurrent stops at its
		// bounded op count and joins every client goroutine before it returns.
		var (
			res            ConcurrentResult
			runErr         error
			committersDone = make(chan struct{})
		)
		go func() {
			defer close(committersDone)
			res, runErr = RunConcurrent(ctx, srv, ConcurrentConfig{
				Seed:               seed + uint64(cycle), // a fresh sub-population per cycle
				Connections:        size.connections,
				OpsPerConn:         size.opsPerConn,
				ContendedCounters:  size.counters,
				ContendedNamespace: productionProfileCounterNS,
				Mix:                productionProfileMix(),
			})
		}()

		cyc, cpErr := productionProfileCheckpoint(disk, st, cycle, committersDone)

		// Crash protocol (order load-bearing, see runDurableCommitCrash): join
		// the clients, join the server, then crash the disk without a graceful
		// close, so no acknowledged-but-unsynced frame is made durable.
		<-committersDone
		if cpErr != nil {
			_ = srv.Close()
			st.Crash()
			return nil, ev, fmt.Errorf("sim: production profile cycle %d checkpoint: %w", cycle, cpErr)
		}
		if runErr != nil {
			_ = srv.Close()
			st.Crash()
			return nil, ev, fmt.Errorf("sim: production profile cycle %d run: %w", cycle, runErr)
		}

		// Population evidence: how many connections this cycle's seeded draw gave
		// the contended-writer role (possibly none — see the field's doc).
		cyc.contendedConnections = res.ContendedConnections
		for _, v := range res.ContendedAcked {
			cyc.contendedAcked += v
		}

		// In-cycle health: no panics, no transport faults, ledger conserved,
		// during-run oracles silent, quiescence verification clean.
		if res.Panics != 0 || res.TransportErrors != 0 {
			fail("cycle health", "cycle %d: panics=%d transportErrors=%d", cycle, res.Panics, res.TransportErrors)
		}
		if !res.TxConserved() {
			fail("tx conservation", "cycle %d: issued=%d committed=%d conflicted=%d rolledBack=%d failed=%d ambiguous=%d",
				cycle, res.TxIssued, res.TxCommitted, res.TxConflicted, res.TxRolledBack, res.TxFailed, res.TxAmbiguous)
		}
		if res.TxMissingAcked != 0 || res.TxPhantomRefused != 0 {
			fail("tx quiescence", "cycle %d: missingAcked=%d phantomRefused=%d", cycle, res.TxMissingAcked, res.TxPhantomRefused)
		}
		if res.IsoMonotonicViolations != 0 || res.IsoRYOWViolations != 0 || res.IsoBatchViolations != 0 {
			fail("during-run oracle", "cycle %d: monotonic=%d ryow=%d batch=%d",
				cycle, res.IsoMonotonicViolations, res.IsoRYOWViolations, res.IsoBatchViolations)
		}

		// Accumulate the transaction-granular ledgers.
		for _, m := range res.TxMarkersAcked {
			ackedSet[m] = true
			issuedSet[m] = true
		}
		for _, m := range res.TxMarkersRefused {
			refusedSet[m] = true
			issuedSet[m] = true
		}
		for _, n := range res.AckedNames {
			ackedSet[n] = true
			issuedSet[n] = true
		}
		for _, n := range res.IssuedNames {
			issuedSet[n] = true
		}
		for _, n := range res.FailedNames {
			refusedSet[n] = true
		}
		violations = append(violations, foldContendedCounters(cycle, expectedCtr, &res)...)
		for k := range expectedCtr {
			issuedSet[contendedCounterName(productionProfileCounterNS, k)] = true
		}

		// The clients are joined; join the server, then crash the disk without a
		// graceful close.
		_ = srv.Close()
		st.Crash()

		// Reopen through real recovery — the checkpointed data files plus the
		// redo of the WAL tail after the checkpoint — and adjudicate at transaction
		// granularity: acked ⊆ recovered ⊆ issued, refused ∩ recovered = ∅.
		st2, err := OpenSimStore(disk, cfg)
		if err != nil {
			return nil, ev, fmt.Errorf("sim: production profile cycle %d recovery: %w", cycle, err)
		}
		// Measured BEFORE any post-recovery commit: the image this recovery read
		// and the clock and sequence it came up on (rmp #2469).
		cyc.recovery = measurePagedClockRecovery(st2, fmt.Sprintf("cycle %d recovery", cycle))
		recovered, partial, err := recoveredPersonNames(ctx, st2.Engine())
		if err != nil {
			_ = st2.Close()
			return nil, ev, fmt.Errorf("sim: production profile cycle %d recovered read: %w", cycle, err)
		}
		// Batch markers carry no age property by design, so the torn-CREATE
		// witness only applies to names the age-bearing templates created.
		_ = partial
		for name := range ackedSet {
			if _, ok := recovered[name]; !ok {
				fail("durability", "cycle %d: acknowledged %q did not survive recovery", cycle, name)
			}
		}
		for name := range refusedSet {
			if _, ok := recovered[name]; ok {
				fail("atomicity", "cycle %d: refused %q present after recovery", cycle, name)
			}
		}
		for name := range recovered {
			if !issuedSet[name] {
				fail("phantom", "cycle %d: recovered %q was never issued", cycle, name)
			}
		}
		// The recovered counters must hold the accumulated acknowledged
		// increments — zero lost updates ACROSS the crash boundary.
		for k := range expectedCtr {
			v, err := engineScalar(ctx, st2, tmplWireCounterRead,
				map[string]any{"name": contendedCounterName(productionProfileCounterNS, k)})
			if err != nil {
				_ = st2.Close()
				return nil, ev, fmt.Errorf("sim: production profile cycle %d counter read: %w", cycle, err)
			}
			if v != expectedCtr[k] {
				fail("lost update", "cycle %d post-recovery: counter %d recovered=%d, accumulated acked=%d",
					cycle, k, v, expectedCtr[k])
			}
		}

		// Post-recovery commits, then adjudicate the MVCC clock against the floor
		// the recovery restored (rmp #2469).
		if err := cyc.recovery.observePostRecoveryCommits(ctx, st2, pagedClockBeacons); err != nil {
			_ = st2.Close()
			return nil, ev, err
		}
		violations = append(violations, checkPagedClockRecovery(int64(cycle), &cyc.recovery)...)
		ev.cycles = append(ev.cycles, cyc)
		_ = st2.Close()
	}

	// ONE forced pure-checkpoint crossing: a checkpoint with nothing committed
	// after it, a crash, and a reopen whose redo applies nothing — so the clock
	// floor it comes up on can only have come from the checkpoint record. No
	// crash cycle can reach this state: which crash lands after which
	// checkpoint is a property of the seed.
	if len(violations) == 0 {
		if err := crossProductionProfileCheckpoint(ctx, disk, cfg, &violations, int64(size.cycles), &ev); err != nil {
			return nil, ev, err
		}
	}

	// Non-vacuity: the run must have ENTERED the three cases it adjudicates.
	// Each of these would otherwise pass by never happening.
	if len(violations) == 0 {
		var overlapped, tails int
		for i := range ev.cycles {
			c := &ev.cycles[i]
			if c.commitsDuringCheckpoint > 0 {
				overlapped++
			}
			if c.recovery.checkpointPlusRedo() {
				tails++
			}
		}
		if overlapped == 0 {
			fail("checkpoint overlap", "no cycle published a commit while its checkpoint ran: the checkpoints were"+
				" taken over a quiesced store, so nothing was proven about a concurrent one")
		}
		if tails == 0 {
			fail("checkpoint+redo recovery", "no cycle recovered through a checkpoint PLUS a redone WAL tail:"+
				" every recovery took a single path, so the two were never both exercised")
		}
		if !ev.crossing.pureCheckpoint() {
			fail("pure-checkpoint recovery", "the forced crossing did not produce a pure-checkpoint recovery (%s)",
				ev.crossing.summary())
		}
	}

	if len(violations) > 0 {
		return &SimReport{
			Scenario:   ScenarioProductionProfile,
			Mode:       ModeConcurrent,
			Seed:       seed,
			Violations: violations,
			FailedOp:   Op{Kind: OpMatch, Cypher: "<production profile adjudication>"},
			// The size is a TEST-LOCAL value with no command-line form, so the
			// synthesised `go run ./cmd/sim -scenario=… <seed>` would run this
			// scenario at the CATALOGUE's size and not at the one that failed.
			// Emit the Go call that actually reproduces it (rmp #2621).
			Repro: size.reproCall(seed),
		}, ev, nil
	}
	return nil, ev, nil
}

// productionProfileCheckpoint takes ONE checkpoint while the client population
// is still driving the store, and measures the overlap rather than assuming it.
//
// The wait for durable progress puts the checkpoint inside the traffic instead
// of ahead of it; the MVCC clock either side of the call counts the commits that
// were published while it ran; and the non-blocking read of committersDone
// records that the population had not drained.
func productionProfileCheckpoint(disk *SimDisk, st *SimStore, cycle int, committersDone <-chan struct{}) (productionProfileCycleEvidence, error) {
	cyc := productionProfileCycleEvidence{cycle: cycle}

	deadline := time.Now().Add(productionProfileWaitBudget)
	waitForSyncProgress(disk, disk.SyncCount()+productionProfileCheckpointLead, deadline)

	clockBefore := st.ClockNow()
	if cpErr := st.Checkpoint(); cpErr != nil {
		return cyc, cpErr
	}
	cyc.commitsDuringCheckpoint = st.ClockNow() - clockBefore
	select {
	case <-committersDone:
	default:
		cyc.clientsRunningAfterCheckpoint = true
	}
	return cyc, nil
}

// crossProductionProfileCheckpoint performs the run's single forced crossing of
// the checkpoint boundary and adjudicates both halves of it: that the recovery
// really was checkpoint-sourced ([checkCheckpointSourcedRecovery]), and that
// the MVCC clock it came up on is at or above the restored floor
// ([checkPagedClockRecovery], rmp #2469).
func crossProductionProfileCheckpoint(
	ctx context.Context,
	disk *SimDisk,
	cfg simStoreConfig,
	violations *[]Violation,
	tick int64,
	ev *productionProfileEvidence,
) error {
	st, err := OpenSimStore(disk, cfg)
	if err != nil {
		return fmt.Errorf("sim: production profile crossing open: %w", err)
	}
	// crossCheckpointBoundaryOn crashes st and returns its replacement.
	st2, boundary, err := crossCheckpointBoundaryOn(st, "production profile pure-checkpoint crossing")
	if err != nil {
		return err
	}
	defer func() { _ = st2.Close() }()
	ev.boundary = boundary
	*violations = append(*violations, checkCheckpointSourcedRecovery(tick, boundary)...)

	ev.crossing = measurePagedClockRecovery(st2, "pure-checkpoint crossing")
	if err := ev.crossing.observePostRecoveryCommits(ctx, st2, pagedClockBeacons); err != nil {
		return err
	}
	*violations = append(*violations, checkPagedClockRecovery(tick, &ev.crossing)...)
	return nil
}

// pagedClockBeacons is how many transactions a scenario commits after a reopen
// to observe the instants the recovered store publishes.
const pagedClockBeacons = 4

// tmplCreateMVCCBeacon is the post-recovery beacon write.
const tmplCreateMVCCBeacon = "CREATE (n:MVCCBeacon {name:$name})"

// pagedClockRecovery is the MVCC clock evidence of one reopen of a paged store
// (rmp #2469): what the recovery restored, the clock the store came up on, and
// the instants the first commits after it published.
type pagedClockRecovery struct {
	label string
	// recovered, checkpointFound, commits and applied are the recovery's report:
	// COMMIT records redone and op blocks applied.
	recovered       bool
	checkpointFound bool
	commits         uint64
	applied         uint64
	// floor is the restored clock floor: the highest durable commit timestamp.
	floor uint64
	// atOpen is the clock's read timestamp right after the reopen.
	atOpen uint64
	// post holds the read timestamp after each post-recovery commit.
	post []uint64
}

// measurePagedClockRecovery records what the reopen of st restored, before any
// commit.
func measurePagedClockRecovery(st *SimStore, label string) pagedClockRecovery {
	e := pagedClockRecovery{label: label, floor: st.RecoveredMaxCommitTS(), atOpen: st.ClockNow()}
	if out := st.Recovery(); out != nil {
		e.recovered, e.checkpointFound = true, out.CheckpointFound
		e.commits, e.applied = out.Stats.Commits, out.Stats.Applied
	}
	return e
}

// observePostRecoveryCommits commits n beacons through st's engine and records
// the clock after each.
func (e *pagedClockRecovery) observePostRecoveryCommits(ctx context.Context, st *SimStore, n int) error {
	adapter := NewEngineAdapter(st.Engine())
	for i := range n {
		res, err := adapter.RunWrite(ctx, tmplCreateMVCCBeacon, map[string]any{"name": fmt.Sprintf("mvcc-beacon-%s-%d", e.label, i)})
		if err != nil {
			return fmt.Errorf("sim: %s: post-recovery commit %d: %w", e.label, i, err)
		}
		if err := res.Close(); err != nil {
			return fmt.Errorf("sim: %s: post-recovery commit %d close: %w", e.label, i, err)
		}
		e.post = append(e.post, st.ClockNow())
	}
	return nil
}

// checkpointPlusRedo reports a recovery that started at a checkpoint and
// redid committed work after it.
func (e *pagedClockRecovery) checkpointPlusRedo() bool {
	return e.recovered && e.checkpointFound && e.commits > 0
}

// pureCheckpoint reports a recovery that started at a checkpoint and redid
// nothing.
func (e *pagedClockRecovery) pureCheckpoint() bool {
	return e.recovered && e.checkpointFound && e.commits == 0
}

// summary renders the evidence for a failure message.
func (e *pagedClockRecovery) summary() string {
	return fmt.Sprintf("%s: recovered=%t checkpoint found=%t commits redone=%d op blocks applied=%d floor=%d clock at open=%d post=%v",
		e.label, e.recovered, e.checkpointFound, e.commits, e.applied, e.floor, e.atOpen, e.post)
}

// checkPagedClockRecovery adjudicates the recovered MVCC clock: a store must
// come up reading at or above every durable commit timestamp (a lower clock
// would let a new snapshot miss a recovered commit, or a new commit reuse a
// durable instant), and every post-recovery commit must publish an instant
// strictly above the floor and above the previous one.
func checkPagedClockRecovery(tick int64, e *pagedClockRecovery) []Violation {
	var vs []Violation
	fail := func(format string, args ...any) {
		vs = append(vs, Violation{
			Kind: ViolationACIDDurability, Tick: tick, Op: "MVCC clock recovery",
			Message: fmt.Sprintf(format, args...) + " (" + e.summary() + ")",
		})
	}
	if e.atOpen < e.floor {
		fail("the recovered clock reads %d, below the durable floor %d", e.atOpen, e.floor)
	}
	if len(e.post) == 0 {
		fail("no post-recovery commit was observed")
	}
	prev := e.floor
	for i, ts := range e.post {
		if ts <= prev {
			fail("post-recovery commit %d published at %d, not above %d", i, ts, prev)
		}
		prev = ts
	}
	return vs
}

// foldContendedCounters folds one cycle's acknowledged contended increments
// into the run-wide expected tally and adjudicates the zero-lost-updates
// oracle against the values that cycle's quiescence verification read.
//
// expected is indexed by counter and accumulates ACROSS cycles, because the
// durable store persists across the crash boundary: counter k's value at the
// end of cycle n must equal every increment acknowledged in cycles 0..n.
//
// expected and the result's two counter slices are sized by different code — the
// former by the profile's configured counter count, the latter by
// [RunConcurrent] — so this never indexes one by the other's bound. A slice too
// short to answer for a counter is reported as MISSING EVIDENCE, a typed
// violation that fails the run: the comparison is never quietly dropped, and it
// is never a panic that takes the whole process (and, in a swarm, its siblings'
// remaining work) with it (rmp #2552).
func foldContendedCounters(cycle int, expected []int64, res *ConcurrentResult) []Violation {
	var out []Violation
	evidence := func(format string, args ...any) {
		out = append(out, Violation{
			Kind: ViolationACIDDurability, Op: "contended counter evidence",
			Message: fmt.Sprintf("cycle %d: ", cycle) + fmt.Sprintf(format, args...),
		})
	}
	if n := len(res.ContendedAcked); n != len(expected) {
		evidence("the run reported %d acknowledged counter tallies, the profile tracks %d:"+
			" the acknowledged increments and the accumulated total are not the same counters", n, len(expected))
	}
	for k, v := range res.ContendedAcked {
		if k >= len(expected) {
			break
		}
		expected[k] += v
	}
	for k := range expected {
		if k >= len(res.ContendedFinal) {
			evidence("counter %d was never read at quiescence (the run reported %d of %d counter values),"+
				" so its accumulated acked=%d could not be adjudicated", k, len(res.ContendedFinal),
				len(expected), expected[k])
			continue
		}
		if res.ContendedFinal[k] != expected[k] {
			out = append(out, Violation{
				Kind: ViolationACIDDurability, Op: "lost update",
				Message: fmt.Sprintf("cycle %d: counter %d final=%d, accumulated acked=%d",
					cycle, k, res.ContendedFinal[k], expected[k]),
			})
		}
	}
	return out
}

// engineScalar reads one single-scalar value through an engine (autocommit).
func engineScalar(ctx context.Context, st *SimStore, query string, params map[string]any) (int64, error) {
	adapter := NewEngineAdapter(st.Engine())
	res, err := adapter.Run(ctx, query, params)
	if err != nil {
		return 0, err
	}
	defer func() { _ = res.Close() }()
	var v int64
	if res.Next() {
		if n, ok := res.IntAt(0); ok {
			v = n
		}
	}
	return v, res.Err()
}
