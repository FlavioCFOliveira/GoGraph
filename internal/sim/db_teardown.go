package sim

// db_teardown.go — the teardown variant oracles of the paged store (rmp #2475,
// re-targeted by sprint 382 task 3476): what the store's shutdown
// (paged.Graph.Close, storage format §15.8) does when the context it is handed
// is ALREADY CANCELLED, what N goroutines closing the same store
// simultaneously observe, and what a close racing a commit parked inside its
// WAL fsync does.
//
// # The contract, read from the code
//
// graph/lpg/paged.Graph.Close runs its body once under a sync.Once and returns
// the one stored result to every caller. The body first waits, bounded by ctx,
// for every reader and write transaction to end (Components.awaitQuiescent);
// when ctx ends first it still releases the store — every goroutine stopped,
// the WAL closed — and returns the context's error. The context also bounds
// the steps that wait on the log: under a cancelled context the return of the
// unused id extents and the final checkpoint stop at their first wait
// (MEASURED: "return id extents: … context canceled", "final checkpoint: count
// fold: context canceled"), so the close publishes an error wrapping
// context.Canceled. That is the contract under test: the cancellation may be
// the close's error, but every goroutine must stop, the store must refuse new
// work, and every acknowledged commit must survive.
//
// # Why the identity of the error is the assertion, not its class
//
// A class check (errors.Is) cannot tell one published value from N re-derived
// ones (rmp #2472), so the fault arm CONSTRUCTS a failing teardown (a one-shot
// fsync fault inside the close) and requires every caller to observe the SAME
// VALUE.
//
// # Acked-implies-recoverable is the invariant
//
// Every arm ends by reopening the SimDisk image through real recovery and
// requiring every commit acknowledged BEFORE the teardown to be present,
// whatever the route — a cancelled context, a racing closer, or a failed close
// fsync — classified [ViolationACIDDurability].

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
)

// The arm names, used in evidence and in the non-vacuity gate's arm-specific
// clause.
const (
	// ArmDBTeardownCancelledCtx is the cancelled-context arm: a single close
	// whose context is cancelled before the call.
	ArmDBTeardownCancelledCtx = "cancelled-ctx"
	// ArmDBTeardownConcurrentClosers is the N-goroutine arm: many callers race
	// into the same teardown.
	ArmDBTeardownConcurrentClosers = "concurrent-closers"
	// ArmDBTeardownInFlightCommit is the boundary arm: the closers run while a
	// commit is parked inside its WAL fsync.
	ArmDBTeardownInFlightCommit = "in-flight-commit"
)

// dbTeardownDiskSeedMix decorrelates this scenario's SimDisk sub-stream from
// the run seed's other consumers.
const dbTeardownDiskSeedMix uint64 = 0x0DB7_EA12_D0_C105E

// dbTeardownLabel is the node label every acknowledged key carries, so the
// recovered graph can be interrogated per key rather than by count.
const dbTeardownLabel = "DBTeardown"

// dbTeardownInFlightKey is the key of the commit the boundary arm parks inside
// its fsync, and dbTeardownPostCloseKey the key of the commit attempted after
// the teardown.
const (
	dbTeardownInFlightKey  = "inflight-0000"
	dbTeardownPostCloseKey = "post-close-0000"
)

// Bounded, short-layer sizes for the teardown arms.
const (
	// dbTeardownCommits is how many transactions are acknowledged before the
	// liveness checkpoint.
	dbTeardownCommits = 8
	// dbTeardownWALCommits is how many further transactions are acknowledged
	// AFTER that checkpoint: they live in the WAL and the dirty pages only, so
	// recovering them proves what the close secured.
	dbTeardownWALCommits = 4
	// dbTeardownClosers is the default concurrent-closer count.
	dbTeardownClosers = 16
	// dbTeardownMinClosers is the concurrency floor the non-vacuity gate holds
	// the concurrent arm to.
	dbTeardownMinClosers = 8
	// dbTeardownBlockWindow is how long the in-flight arm waits before deciding
	// the closers are genuinely parked behind the in-flight commit.
	dbTeardownBlockWindow = 50 * time.Millisecond
	// dbTeardownJoinTimeout bounds every wait on a goroutine this file owns.
	dbTeardownJoinTimeout = 30 * time.Second
)

// DBTeardownConfig parameterises one teardown run.
type DBTeardownConfig struct {
	// Seed is the master seed for the SimDisk sub-stream.
	Seed uint64
	// Arm names the variant under test. Empty defaults to
	// [ArmDBTeardownConcurrentClosers].
	Arm string
	// Closers is how many goroutines close the store simultaneously (< 1
	// normalises to [dbTeardownClosers]). Two further SERIAL calls always
	// follow them — an io.Closer Close and then a Close with a live context.
	Closers int
	// CancelBeforeClose cancels the context handed to the closers before any of
	// them runs, and forces every concurrent closer onto the context-taking
	// Close.
	CancelBeforeClose bool
	// FaultOnClose arms a one-shot fsync fault on the next Sync, which is the
	// close's own (its final checkpoint's), so the teardown produces a NON-NIL
	// error whose identity is a discriminating observation. It is mutually
	// exclusive with InFlightCommit (both claim the next Sync ordinal).
	FaultOnClose bool
	// InFlightCommit parks one commit inside its WAL fsync (a [SyncGate]) and
	// keeps it there while the closers run.
	InFlightCommit bool
	// Probe, when non-nil, is called after every closer has returned. It must
	// not touch the store.
	Probe func()
}

// DBTeardownEvidence is what one teardown run OBSERVED. It carries measurements
// and no verdict, so the adjudicators below are pure functions of it.
type DBTeardownEvidence struct {
	// Arm is the variant that produced this evidence.
	Arm string
	// CloseErr renders the value every caller was expected to observe (the first
	// closer's).
	CloseErr string
	// PostCloseTriggerErr is what a checkpoint request returned after the
	// teardown, and PostCloseCommitErr what a commit attempt returned.
	PostCloseTriggerErr string
	PostCloseCommitErr  string
	// InFlightCommitErr is the error of the commit that was parked inside its
	// fsync while the closers ran (empty when it was acknowledged).
	InFlightCommitErr string
	// AckedKeys are the keys of the commits acknowledged BEFORE the teardown,
	// and MissingAckedKeys those the reopen could not find.
	AckedKeys        []string
	MissingAckedKeys []string
	// Closers is the number of concurrent callers, SerialClosers the number of
	// serial calls made after them (always 2).
	Closers       int
	SerialClosers int
	// DistinctCloseErrs is how many distinct error VALUES the callers observed.
	DistinctCloseErrs int
	// WALCloseErrorMetric is "store.wal.Close.errors" over the teardown: how
	// often the WAL close failed.
	WALCloseErrorMetric uint64
	// Counters is every metric the recording sink saw across the teardown.
	Counters MetricsObservation
	// CheckpointsBefore / CheckpointsAfter bracket the teardown: the final
	// checkpoint folded when they differ.
	CheckpointsBefore uint64
	CheckpointsAfter  uint64
	// AckedCommits is how many commits were acknowledged before the teardown,
	// and AckedAfterCheckpoint how many of those landed after the liveness
	// checkpoint.
	AckedCommits         int
	AckedAfterCheckpoint int
	// CtxCancelled records that the closers' context was already cancelled.
	CtxCancelled bool
	// CloseErrNil, CloseErrIsSimFault and CloseErrIsCtx report the published
	// value's shape.
	CloseErrNil        bool
	CloseErrIsSimFault bool
	CloseErrIsCtx      bool
	// FaultArmed records that a one-shot fsync fault was armed on the close.
	FaultArmed bool
	// LoopAliveBeforeClose: a checkpoint request succeeded before the teardown.
	LoopAliveBeforeClose bool
	// LoopStoppedAfterClose: a checkpoint request after the teardown returned
	// [checkpoint.ErrPagedClosed].
	LoopStoppedAfterClose bool
	// PostCloseCommitRefused is whether a commit attempted after the teardown
	// was refused as a closed store's ([simStoreClosedErr]).
	PostCloseCommitRefused bool
	// PostCloseKeyRecovered is whether the key of that refused commit was found
	// in the reopened graph.
	PostCloseKeyRecovered bool
	// InFlightGated / GateFired record that the boundary arm parked a commit
	// inside its fsync and that the rendezvous actually happened.
	InFlightGated bool
	GateFired     bool
	// CloseBlockedOnInFlight: no closer had returned while the commit was still
	// parked.
	CloseBlockedOnInFlight bool
	// CheckpointFound is whether the reopen's recovery started at a checkpoint
	// record, and ReopenClean whether it found no genuine corruption.
	CheckpointFound bool
	ReopenClean     bool
}

// String renders the evidence for a failure message or a test log.
func (e *DBTeardownEvidence) String() string {
	return fmt.Sprintf("db-teardown[%s]: closers=%d(+%d serial) distinctErrs=%d err=%q ctxCancelled=%t "+
		"faultArmed=%t errIsFault=%t loopAlive=%t loopStopped=%t postCloseTrigger=%q commitRefused=%t "+
		"acked=%d(%d post-checkpoint) missing=%d postCloseKeyRecovered=%t inFlight=%t gateFired=%t closeBlocked=%t "+
		"checkpoints=%d->%d walCloseErrMetric=%d checkpointFound=%t clean=%t",
		e.Arm, e.Closers, e.SerialClosers, e.DistinctCloseErrs, e.CloseErr, e.CtxCancelled,
		e.FaultArmed, e.CloseErrIsSimFault, e.LoopAliveBeforeClose, e.LoopStoppedAfterClose, e.PostCloseTriggerErr,
		e.PostCloseCommitRefused, e.AckedCommits, e.AckedAfterCheckpoint, len(e.MissingAckedKeys), e.PostCloseKeyRecovered,
		e.InFlightGated, e.GateFired, e.CloseBlockedOnInFlight, e.CheckpointsBefore, e.CheckpointsAfter,
		e.WALCloseErrorMetric, e.CheckpointFound, e.ReopenClean)
}

// FinalCheckpointFolded reports whether the teardown's final checkpoint ran.
// It is a WITNESS, logged and never adjudicated: under a cancelled context the
// final checkpoint may be cut short.
func (e *DBTeardownEvidence) FinalCheckpointFolded() bool {
	return e.CheckpointsAfter > e.CheckpointsBefore
}

// dbTeardownCommit commits one transaction (AddNode + SetNodeLabel) through the
// store's transaction layer, so the arm controls exactly what a commit is.
func dbTeardownCommit(ctx context.Context, st *SimStore, key string) error {
	tx, err := st.Store().BeginCtx(ctx)
	if err != nil {
		return fmt.Errorf("begin %s: %w", key, err)
	}
	if aerr := tx.AddNode(key); aerr != nil {
		_ = tx.Rollback()
		return fmt.Errorf("add node %s: %w", key, aerr)
	}
	if lerr := tx.SetNodeLabel(key, dbTeardownLabel); lerr != nil {
		_ = tx.Rollback()
		return fmt.Errorf("label node %s: %w", key, lerr)
	}
	return tx.Commit()
}

// RunDBTeardown drives one teardown variant end to end: acknowledge a durable
// prefix, optionally park a commit inside its fsync, run cfg.Closers concurrent
// closers plus two serial ones, probe what the teardown left behind, and
// reopen the SimDisk image through real recovery.
//
// It installs the recording metrics backend for the duration, so it must run
// SERIALLY: the caller must not run concurrent metrics-emitting work.
func RunDBTeardown(ctx context.Context, cfg DBTeardownConfig) (DBTeardownEvidence, error) {
	if cfg.Arm == "" {
		cfg.Arm = ArmDBTeardownConcurrentClosers
	}
	if cfg.Closers < 1 {
		cfg.Closers = dbTeardownClosers
	}
	if cfg.FaultOnClose && cfg.InFlightCommit {
		return DBTeardownEvidence{}, errors.New("sim: db-teardown: FaultOnClose and InFlightCommit both claim the next Sync ordinal")
	}
	ev := DBTeardownEvidence{
		Arm:           cfg.Arm,
		Closers:       cfg.Closers,
		SerialClosers: 2,
		CtxCancelled:  cfg.CancelBeforeClose,
		FaultArmed:    cfg.FaultOnClose,
		InFlightGated: cfg.InFlightCommit,
	}

	scfg := fullStackStoreConfig()
	disk := NewSimDisk(NewSeed(cfg.Seed^dbTeardownDiskSeedMix), 0) // faultRate 0: only the armed one-shot fault fires
	st, err := OpenSimStore(disk, scfg)
	if err != nil {
		return ev, fmt.Errorf("sim: db-teardown open store: %w", err)
	}
	// Released on every exit path; Close is idempotent, so this is a no-op after
	// the teardown under test.
	defer func() { _ = st.Close() }()
	g := st.Paged()
	cp := g.Components().Checkpoint

	for i := range dbTeardownCommits {
		key := fmt.Sprintf("acked-%04d", i)
		if cerr := dbTeardownCommit(ctx, st, key); cerr != nil {
			return ev, fmt.Errorf("sim: db-teardown acked commit: %w", cerr)
		}
		ev.AckedKeys = append(ev.AckedKeys, key)
	}
	// Liveness probe: a checkpoint through the live loop proves there IS a
	// goroutine for the teardown to stop.
	ev.LoopAliveBeforeClose = cp.Trigger() == nil
	ev.CheckpointsBefore = cp.Stats().Checkpoints

	for i := range dbTeardownWALCommits {
		key := fmt.Sprintf("wal-acked-%04d", i)
		if cerr := dbTeardownCommit(ctx, st, key); cerr != nil {
			return ev, fmt.Errorf("sim: db-teardown post-checkpoint commit: %w", cerr)
		}
		ev.AckedKeys = append(ev.AckedKeys, key)
		ev.AckedAfterCheckpoint++
	}
	ev.AckedCommits = len(ev.AckedKeys)

	var (
		gate         *SyncGate
		inFlightDone chan error
	)
	if cfg.InFlightCommit {
		gate = disk.ArmSyncGateAt(1)
		inFlightDone = make(chan error, 1)
		go func() { inFlightDone <- dbTeardownCommit(ctx, st, dbTeardownInFlightKey) }()
		select {
		case <-gate.Reached():
		case <-time.After(dbTeardownJoinTimeout):
			gate.Release()
			return ev, errors.Join(
				errors.New("sim: db-teardown: the in-flight commit never reached its gated fsync"), <-inFlightDone)
		}
	}
	if cfg.FaultOnClose {
		disk.ArmSyncFaultAt(1)
	}

	rb := newRecordingBackend()
	metrics.SetBackend(rb)

	closeCtx := ctx
	if cfg.CancelBeforeClose {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		closeCtx = cancelled
	}
	closer := simPagedCloser{g: g}
	errs, blocked := runDBTeardownClosers(closeCtx, g, closer, cfg, gate)
	ev.CloseBlockedOnInFlight = blocked
	errs = append(errs, closer.Close(), g.Close(context.Background()))

	metrics.SetBackend(nil)
	ev.Counters = rb.snapshot()
	ev.WALCloseErrorMetric = rb.counter("store.wal.Close.errors")
	ev.CheckpointsAfter = cp.Stats().Checkpoints

	if gate != nil {
		ev.GateFired = gate.Fired()
		select {
		case ierr := <-inFlightDone:
			if ierr != nil {
				ev.InFlightCommitErr = ierr.Error()
			}
		case <-time.After(dbTeardownJoinTimeout):
			return ev, errors.New("sim: db-teardown: the in-flight commit never returned after the teardown")
		}
	}

	ev.DistinctCloseErrs = countDistinctErrors(errs)
	first := errs[0]
	ev.CloseErrNil = first == nil
	ev.CloseErr = errText(first)
	ev.CloseErrIsSimFault = errors.Is(first, ErrSimFault)
	ev.CloseErrIsCtx = errors.Is(first, context.Canceled)

	if cfg.Probe != nil {
		cfg.Probe()
	}

	terr := cp.Trigger()
	ev.PostCloseTriggerErr = errText(terr)
	ev.LoopStoppedAfterClose = errors.Is(terr, checkpoint.ErrPagedClosed)

	perr := dbTeardownCommit(ctx, st, dbTeardownPostCloseKey)
	ev.PostCloseCommitErr = errText(perr)
	ev.PostCloseCommitRefused = simStoreClosedErr(perr)

	re, err := OpenSimStore(disk, scfg)
	if err != nil {
		return ev, fmt.Errorf("sim: db-teardown reopen: %w", err)
	}
	defer func() { _ = re.Close() }()
	ev.ReopenClean = re.Clean()
	ev.CheckpointFound = re.Recovery() != nil && re.Recovery().CheckpointFound
	nodes, err := simLiveNodes(ctx, re.Paged())
	if err != nil {
		return ev, fmt.Errorf("sim: db-teardown read recovered graph: %w", err)
	}
	labelled := make(map[string]bool, len(nodes))
	for _, n := range nodes {
		if n.keyed && n.hasLabel(dbTeardownLabel) {
			labelled[n.key] = true
		}
	}
	for _, key := range ev.AckedKeys {
		if !labelled[key] {
			ev.MissingAckedKeys = append(ev.MissingAckedKeys, key)
		}
	}
	if gate != nil && ev.InFlightCommitErr == "" {
		// The in-flight commit was acknowledged, so recovery must find it.
		if !labelled[dbTeardownInFlightKey] {
			ev.MissingAckedKeys = append(ev.MissingAckedKeys, dbTeardownInFlightKey)
		}
		ev.AckedKeys = append(ev.AckedKeys, dbTeardownInFlightKey)
		ev.AckedCommits++
	}
	ev.PostCloseKeyRecovered = labelled[dbTeardownPostCloseKey]
	return ev, nil
}

// runDBTeardownClosers launches cfg.Closers goroutines that all close the
// store at once, released from a barrier so they genuinely race the
// sync.Once, and reports their errors in call order plus — for the boundary
// arm — whether none of them had returned while a commit was still parked
// inside its fsync. Odd callers use the io.Closer entry point unless the arm
// cancels the context.
func runDBTeardownClosers(
	closeCtx context.Context, g interface{ Close(context.Context) error }, closer simPagedCloser,
	cfg DBTeardownConfig, gate *SyncGate,
) (errs []error, blockedOnInFlight bool) {
	var ready, done sync.WaitGroup
	start := make(chan struct{})
	out := make([]error, cfg.Closers)
	var returned atomic.Int64

	ready.Add(cfg.Closers)
	done.Add(cfg.Closers)
	for i := range cfg.Closers {
		go func(i int) {
			defer done.Done()
			ready.Done()
			<-start
			if cfg.CancelBeforeClose || i%2 == 1 {
				out[i] = g.Close(closeCtx)
			} else {
				out[i] = closer.Close()
			}
			returned.Add(1)
		}(i)
	}
	ready.Wait()
	close(start)

	if gate != nil {
		// The commit is parked inside its fsync and holds its horizon slot, so a
		// close that waits for transactions must still be waiting. Give the
		// closers a bounded window to (wrongly) return before releasing it.
		time.Sleep(dbTeardownBlockWindow)
		blockedOnInFlight = returned.Load() == 0
		gate.Release()
	}
	done.Wait()
	return out, blockedOnInFlight
}

// errText renders an error for the evidence, mapping nil to the empty string.
func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// countDistinctErrors returns how many distinct error VALUES appear in errs,
// comparing by identity rather than by class or by message.
func countDistinctErrors(errs []error) int {
	var representatives []error
	for _, err := range errs {
		known := false
		for _, rep := range representatives {
			if identicalError(rep, err) {
				known = true
				break
			}
		}
		if !known {
			representatives = append(representatives, err)
		}
	}
	return len(representatives)
}

// identicalError reports whether a and b are the SAME error value. A
// non-comparable dynamic type is reported as distinct, which fails the identity
// clause loudly rather than crashing the run.
func identicalError(a, b error) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	//nolint:errorlint // identity is the property under test; errors.Is would defeat it.
	return a == b
}

// checkDBTeardownNonVacuity is the SEPARATE coverage precondition (rmp #2470):
// an uninformative run must not read as a faulty one. A violation here means
// the RUN proved nothing, not that the teardown is broken.
func checkDBTeardownNonVacuity(e *DBTeardownEvidence) []Violation {
	var v []Violation
	add := func(msg string) {
		v = append(v, Violation{Kind: ViolationVacuousRun, Op: "<db-teardown non-vacuity>", Message: msg + " — " + e.String()})
	}
	if e.AckedCommits == 0 {
		add("no commit was acknowledged before the teardown: acked-implies-recoverable is satisfied by the empty set")
	}
	if e.AckedAfterCheckpoint == 0 {
		add("no commit was acknowledged after the liveness checkpoint: the whole acked set was already flushed to the data files before the teardown began, so recovering it says nothing about the teardown")
	}
	if !e.LoopAliveBeforeClose {
		add("the checkpoint loop was not running before the teardown: \"the goroutine was stopped\" is satisfied by there being no goroutine to stop")
	}
	if e.Arm == ArmDBTeardownConcurrentClosers && e.Closers < dbTeardownMinClosers {
		add(fmt.Sprintf("only %d concurrent closer(s), need >= %d for a statement about racing callers", e.Closers, dbTeardownMinClosers))
	}
	if e.FaultArmed && e.CloseErrNil {
		add("the armed fault never reached the close: every caller observed nil, so the error-identity clause is satisfied by the zero value and proves nothing")
	}
	if e.InFlightGated && !e.GateFired {
		add("the fsync rendezvous never fired: no commit was in flight when the closers ran")
	}
	return v
}

// checkDBTeardown adjudicates the teardown contract over one run. It is a PURE
// function of the observed evidence.
//
// The clauses, in the order a failure is most usefully read:
//
//   - every caller observed the same error VALUE;
//   - the checkpoint loop was stopped and the store refuses new transactions;
//   - a close under a cancelled context still stops the loop and closes the
//     store; its only admissible error is the cancellation;
//   - the published error matches what the arm injected (nothing, or the armed
//     fsync fault);
//   - a close racing an in-flight commit waited for it, and that commit was
//     acknowledged rather than failed by the teardown;
//   - and, above everything, recovery found every acknowledged commit and none
//     of the refused one.
func checkDBTeardown(e *DBTeardownEvidence) []Violation {
	var v []Violation
	add := func(kind ViolationKind, msg string) {
		v = append(v, Violation{Kind: kind, Op: "<db-teardown>", Message: msg + " — " + e.String()})
	}
	if e.DistinctCloseErrs != 1 {
		add(ViolationOracleDeviation, fmt.Sprintf(
			"%d distinct error VALUES across %d caller(s); every caller must observe the one value the teardown published, not an equal-looking one re-derived per call",
			e.DistinctCloseErrs, e.Closers+e.SerialClosers))
	}
	if !e.LoopStoppedAfterClose {
		add(ViolationOracleDeviation, fmt.Sprintf(
			"the checkpoint loop answered after the teardown returned (post-close trigger = %q): the close did not stop it",
			e.PostCloseTriggerErr))
	}
	if !e.PostCloseCommitRefused {
		add(ViolationACIDDurability, fmt.Sprintf(
			"a commit attempted after the teardown was not refused as a closed store's (got %q): the close did not close the store",
			e.PostCloseCommitErr))
	}
	if !e.FaultArmed && !e.CloseErrNil && (!e.CtxCancelled || !e.CloseErrIsCtx) {
		add(ViolationOracleDeviation, fmt.Sprintf(
			"a fault-free teardown returned %q; with no transaction open, nothing in this arm can legitimately fail the close but the cancellation of its own context",
			e.CloseErr))
	}
	if e.FaultArmed && !e.CloseErrNil && !e.CloseErrIsSimFault {
		add(ViolationOracleDeviation, fmt.Sprintf(
			"the published error %q does not carry the injected fsync fault: the failure came from somewhere other than the close this arm faulted", e.CloseErr))
	}
	if e.InFlightGated && !e.CloseBlockedOnInFlight {
		add(ViolationACIDDurability,
			"a closer returned while a commit was parked inside its WAL fsync: the teardown did not wait for in-flight writers")
	}
	if e.InFlightGated && e.InFlightCommitErr != "" {
		add(ViolationACIDDurability, fmt.Sprintf(
			"the commit that was in flight at the teardown failed with %q: a waiting close must let it finish, not fail it", e.InFlightCommitErr))
	}
	if len(e.MissingAckedKeys) > 0 {
		add(ViolationACIDDurability, fmt.Sprintf(
			"%d acknowledged commit(s) did not survive the teardown and reopen (%v): a commit acknowledged before a close is durable whatever the close then did",
			len(e.MissingAckedKeys), e.MissingAckedKeys))
	}
	if e.PostCloseKeyRecovered {
		add(ViolationACIDAtomicity,
			"the transaction refused after the teardown was found in the recovered graph: a write nobody was told had committed became durable")
	}
	if !e.ReopenClean {
		add(ViolationACIDDurability,
			"the reopen's recovery reported genuine corruption: the teardown left an image recovery cannot trust")
	}
	return v
}
