package sim

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
)

// ConcurrentConfig parameterises a concurrent multi-connection run. Every field
// is bounded: the harness spawns exactly Connections goroutines, each performing
// at most OpsPerConn operations, so total work is Connections×OpsPerConn and the
// connection count and per-connection work are both explicit upper bounds (the
// reliability mandate's bounded-resources rule).
type ConcurrentConfig struct {
	// Mix selects the per-connection actor behaviour. When nil, an honest
	// read/write mix is used.
	Mix *ConcurrentMix
	// Seed controls WHAT each connection sends and WHEN its faults fire. Goroutine
	// interleaving is NOT seed-controlled (see the package note on the hybrid
	// determinism model): this mode is robustness/liveness/leak-checked, not
	// bit-reproducible.
	Seed uint64
	// Connections is the number of concurrent client connections (one goroutine
	// each). Values <= 0 are normalised to 1.
	Connections int
	// OpsPerConn is the number of operations each connection performs before it
	// closes. Values <= 0 are normalised to 1. For the transactional roles one
	// operation is one whole transaction.
	OpsPerConn int
	// ContendedCounters is the size of the shared counter key space the
	// contended transactional role collides on (rmp #2439). Values <= 0
	// normalise to 2. Fewer counters means more conflicts.
	ContendedCounters int
	// ContendedNamespace separates this run's shared counters from every other
	// run's (rmp #2729). The counters are shared by every CONNECTION of this
	// run — that sharing is what the contended role exists to create — and by no
	// other run, whose acknowledged tally would otherwise be adjudicated against
	// a value another run had also incremented.
	//
	// Name it when several sequential [RunConcurrent] calls form ONE logical run
	// that must keep the same counters — [runProductionProfileEvidence] does,
	// because it accumulates each counter's total across crash cycles over one
	// durable store. Leave it empty and the namespace is derived from Seed, which
	// is already distinct per call in every caller that drives one shared server
	// concurrently.
	//
	// A namespace is leased to one run at a time per server: an overlapping run
	// that asks for a namespace already held is refused with a typed error rather
	// than left to corrupt both oracles.
	ContendedNamespace string
	// RecordHistory records every operation on the contended counters — each
	// committed or ambiguous read-modify-write and each oracle read — with
	// logical call and return timestamps, into
	// [ConcurrentResult.CounterHistory] (rmp #3034), so a caller can check the
	// history for linearizability. Off by default: a caller that does not check
	// the history pays neither its memory nor the extra counter reads.
	RecordHistory bool
	// SkipQuiescenceReads omits the quiescence reads over the server (the
	// transaction-marker verification and the node count), leaving
	// TxMissingAcked, TxPhantomRefused, ContendedFinal and EngineNodeCount zero.
	// It is for a caller that closes the store DURING the run (ST3): a closed
	// paged store refuses every read, so that caller verifies through a reopen
	// instead.
	SkipQuiescenceReads bool
}

// ConcurrentMix is the per-connection actor selection for a concurrent run. Each
// connection draws one role from its own seed-derived sub-stream and plays it
// for the whole connection, so the population is a deterministic function of the
// master seed even though interleaving is not.
type ConcurrentMix struct {
	// WriterWeight, ReaderWeight, OverloadWeight are the relative weights for the
	// three honest-ish roles. They need not sum to 1.
	WriterWeight   float64
	ReaderWeight   float64
	OverloadWeight float64
	// TxWriterWeight selects the DISJOINT transactional writer (rmp #2439):
	// explicit multi-statement transactions over the real Bolt wire (BEGIN, one
	// to three uniquely-named creates, COMMIT or a seed-chosen ROLLBACK), whose
	// keys never collide with another connection's.
	TxWriterWeight float64
	// TxContendedWeight selects the CONTENDED transactional writer: an explicit
	// read-modify-write on a small shared counter space (the lost-update shape)
	// plus a unique marker create, so serialization conflicts are an expected,
	// typed outcome the run accounts for separately from failures.
	TxContendedWeight float64
	// BatchWriterWeight selects the atomic-batch writer (rmp #2440): one
	// explicit transaction of exactly isoBatchSize tagged creates, always
	// committed, so readers can assert batch-multiple visibility.
	BatchWriterWeight float64
	// IsoReaderWeight selects the during-run oracle reader (rmp #2440):
	// per-connection monotonic reads over the shared counters and the
	// batch-multiple atomic-visibility check.
	IsoReaderWeight float64
	// RYOWWriterWeight selects the read-your-own-writes probe role
	// (rmp #2440): write then immediately read back on the same connection.
	RYOWWriterWeight float64
	// OverloadHeavyWrites lets the overload role draw the heavy-WRITE family
	// [OverloadLargeCreateTx] instead of mapping it to a read (rmp #2736). It
	// is the write half of the graceful-degradation mandate: a read-only
	// overload population cannot establish that a large legitimate WRITE is
	// either served in full or refused with a typed error.
	//
	// It is opt-in rather than the default for a measured reason, not a
	// cautious one. A heavy write is ~6-10 ms and ~1.2 MiB of engine heap
	// against ~5 us for a read family whose connection is already in the Bolt
	// FAILED state, so enabling it everywhere would multiply the cost of every
	// caller that leaves Mix nil — including bench/contention's
	// dst-concurrent-bolt, whose operation count is calibrated on a documented
	// ~2.6 ms per operation. Callers whose subject IS heavy-write saturation
	// ask for it by name; the catalogue's "overload" scenario does.
	//
	// The population stays neutral either way: an enabled run tags, adjudicates
	// and then removes each heavy write's nodes, so the node-count oracle of
	// [ConcurrentResult.Consistent] holds unchanged and nothing accumulates.
	OverloadHeavyWrites bool
}

// defaultConcurrentMix is a write/read/overload population that keeps the graph
// growing while exercising reads and the bounded overload path.
func defaultConcurrentMix() *ConcurrentMix {
	return &ConcurrentMix{WriterWeight: 0.5, ReaderWeight: 0.4, OverloadWeight: 0.1}
}

// ConcurrentResult summarises a concurrent run for assertions and reports. It is
// the eventual-consistency oracle at quiescence: AckedCreates is the number of
// node-creating operations connections acknowledged as committed, which must
// equal the engine's live node count once every goroutine has drained (no
// committed write lost, no phantom write gained).
type ConcurrentResult struct {
	// AckedNames is the UNION, across every writer connection, of the unique
	// node names whose create was acknowledged (a SUCCESS-terminated PULL). It is
	// the durability oracle at the NAME granularity the durable-commit crash
	// scenario needs: every name here MUST survive a crash+recovery (recovered ⊇
	// acked). Each writer op uses a globally-unique name and is never retried, so
	// the union is a set with no duplicates. Populated only for the writer role;
	// nil-safe for read/overload-only runs (stays empty).
	AckedNames []string
	// IssuedNames is the UNION of every create name a writer connection SENT
	// (called RUN for), regardless of outcome. It is the phantom oracle: a
	// recovered name absent from IssuedNames would be a phantom the durable layer
	// invented (recovered ⊆ issued).
	IssuedNames []string
	// FailedNames is the UNION of every create name whose client observed an
	// explicit typed FAILURE (a [proto.Failure] at RUN or as the PULL terminal).
	// It is the atomicity oracle: a commit the client saw fail must have applied
	// nothing durable, so every FailedNames entry MUST be absent after recovery.
	// A name that received an IGNORED terminal (the connection was already in the
	// Bolt FAILED state) is deliberately NOT recorded here — its outcome is
	// ambiguous, so it is left as merely issued, never asserted-absent.
	FailedNames []string

	// TxMarkersAcked / TxMarkersRefused are the transaction-granular ledgers
	// (rmp #2439): the unique marker names created inside transactions whose
	// COMMIT the server acknowledged, and inside transactions the server
	// REFUSED (a typed conflict, an explicit rollback, or a failed commit).
	// At quiescence every acked marker must be present and every refused
	// marker absent — the all-or-nothing assertion at transaction granularity.
	TxMarkersAcked   []string
	TxMarkersRefused []string
	// ContendedAcked is, per shared counter, the number of read-modify-write
	// increments acknowledged; ContendedFinal is each counter's value read at
	// quiescence. Equality is the zero-lost-updates oracle.
	//
	// The equality holds only because the counters are private to this run's
	// namespace (rmp #2729): a counter another concurrent run also incremented
	// answers for increments this run never acknowledged, and the oracle would
	// then report a lost update that never happened — or, with a run that
	// acknowledged nothing readable, report nothing at all.
	//
	// Both are ALWAYS ConcurrentCounters long, on every path, so a caller may
	// index them by the same k without checking (rmp #2552). A counter no
	// connection touched reads 0 rather than being absent.
	ContendedAcked []int64
	ContendedFinal []int64
	// ContendedConnections is how many connections the seeded role draw gave the
	// contended-writer role. It is POPULATION evidence, not a result: a run that
	// drew none never touches a shared counter, so any counter oracle over it is
	// vacuous — and the harness must still produce well-formed counter evidence
	// for it. It is what lets a test assert it really entered that case instead
	// of replicating the draw and hoping (rmp #2552).
	ContendedConnections int

	// CounterHistory is the recorded history of the contended counters, present
	// only when [ConcurrentConfig.RecordHistory] was set (rmp #3034).
	// CounterInitial is each counter's value read before any connection spawned,
	// the state the history starts from; nil when no counter was seeded. The
	// final value of each counter is part of the history, as one read per
	// counter by connection -1 spanning the quiescence verification.
	CounterHistory []CounterOp
	CounterInitial []int64

	Seed             uint64
	Connections      int
	AckedCreates     int64 // nodes connections committed (eventual oracle)
	EngineNodeCount  int64 // engine's live node count at quiescence
	Panics           int64 // recovered panics across all connection goroutines (must be 0)
	TransportErrors  int64 // unexpected transport errors (must be 0 on a healthy run)
	BoundedRejects   int64 // typed bound errors (overload caps) — acceptable, not a fault
	BaselineRoutines int   // goroutine count captured before the run
	FinalRoutines    int   // goroutine count after teardown

	// Transaction outcome accounting (rmp #2439). TxIssued counts explicit
	// transactions BEGUN; every one ends in exactly one bucket: committed
	// (COMMIT acknowledged), conflicted (the typed retriable serialization
	// conflict, classified by its Bolt code), rolled back (a deliberate
	// client ROLLBACK), failed (any other explicit FAILURE), or ambiguous
	// (the connection stopped mid-transaction on a transport error or
	// cancellation — its outcome is unknowable client-side and is never
	// asserted). Conservation: TxIssued == the sum of the five.
	TxIssued     int64
	TxCommitted  int64
	TxConflicted int64
	TxRolledBack int64
	TxFailed     int64
	TxAmbiguous  int64
	// TxMissingAcked / TxPhantomRefused are the quiescence verification
	// outcomes: acknowledged markers absent from the engine, and refused
	// markers present in it. Both must be zero.
	TxMissingAcked   int64
	TxPhantomRefused int64

	// During-run isolation oracle tallies (rmp #2440), reconciled from the
	// per-connection state after the join and asserted zero on HEAD:
	// a monotonic-read regression (a shared counter or the batch population
	// observed going backwards on one connection), a same-connection
	// read-your-own-writes miss, and a torn atomic batch (a count that is not
	// a multiple of the batch size).
	IsoMonotonicViolations int64
	IsoRYOWViolations      int64
	IsoBatchViolations     int64
	// IsoReads counts the oracle observations actually made, so a green run
	// is provably non-vacuous.
	IsoReads int64

	// Heavy-write overload ledger (rmp #2736), populated only when the mix set
	// [ConcurrentMix.OverloadHeavyWrites]:
	//
	//   - OverloadHeavyIssued / OverloadHeavyAcked — heavy-write transactions
	//     SENT, and those whose commit the server acknowledged. Issued is the
	//     non-vacuity evidence: a run that reports zero drew the family never,
	//     so any heavy-write claim over it is empty.
	//   - OverloadHeavyIgnored — heavy writes the server DISCARDED because the
	//     connection was still in the Bolt FAILED state from an earlier bound.
	//     Nothing reached the engine, so such an attempt exercises nothing; it
	//     must be zero, and it is the tally that distinguishes a heavy write
	//     the engine refused from one that was never issued.
	//   - OverloadHeavyAdjudications — how many of them had their committed
	//     population actually counted. It is to the violations below what
	//     IsoReads is to the isolation violations: a green run with zero
	//     adjudications proved nothing.
	//   - OverloadHeavyViolations — heavy writes whose committed population did
	//     not match their acknowledgement (all of the batch on an acknowledged
	//     commit, none of it on a refusal). Must be zero, and breaks
	//     [ConcurrentResult.Consistent] when it is not.
	OverloadHeavyIssued        int64
	OverloadHeavyAcked         int64
	OverloadHeavyIgnored       int64
	OverloadHeavyAdjudications int64
	OverloadHeavyViolations    int64

	// WireParamFailures holds one description per divergence found by the Bolt
	// parameter type matrix ([probeWireParamTypes], rmp #2462): every PackStream
	// kind a driver can bind — String, Integer, Float, Boolean, Null, List, Map —
	// is sent over the real wire and verified by read-back before any connection
	// spawns. Empty on a clean run; a non-empty slice breaks [Consistent].
	WireParamFailures []string
}

// CounterOp is one recorded operation on a contended counter (rmp #3034).
//
// Call and Return are logical timestamps from one atomic counter shared by the
// whole run, taken before the operation's first request and after its last
// response, so their order is the real-time order of the events. Only
// operations that can have had an effect or that observed a value are
// recorded: a committed read-modify-write, a read-modify-write whose outcome is
// ambiguous after its read (Return is then math.MaxInt64), and a successful
// read. A refused transaction is not recorded, because the claim under test is
// precisely that it had no effect.
type CounterOp struct {
	// Conn is the issuing connection's index; -1 for the harness's own reads.
	Conn int
	// Counter is the counter index within the run's key space.
	Counter int
	// RMW marks a read-modify-write transaction; false is a read.
	RMW bool
	// Read is the value observed; Write the value written (RMW only).
	Read, Write int64
	// Ambiguous marks an RMW whose commit outcome is unknown.
	Ambiguous bool
	// Call and Return order the operation's events in real time.
	Call, Return int64
}

// TxConserved reports whether every issued transaction landed in exactly one
// outcome bucket.
func (r *ConcurrentResult) TxConserved() bool {
	return r.TxIssued == r.TxCommitted+r.TxConflicted+r.TxRolledBack+r.TxFailed+r.TxAmbiguous
}

// Consistent reports whether the eventual-consistency oracle holds: the engine's
// node count equals the acknowledged creates, with no panics and no unexpected
// transport errors, every Bolt parameter kind round-tripped as specified, and
// every heavy overload write all-or-nothing (rmp #2736). Bounded rejects
// (overload caps) are expected and do not break consistency because a rejected
// write is never acknowledged and so is never counted in AckedCreates.
func (r *ConcurrentResult) Consistent() bool {
	return r.Panics == 0 &&
		r.TransportErrors == 0 &&
		r.EngineNodeCount == r.AckedCreates &&
		r.OverloadHeavyViolations == 0 &&
		len(r.WireParamFailures) == 0
}

// RunConcurrent drives cfg.Connections concurrent client connections through the
// real Bolt server srv, one goroutine per connection, each performing cfg.OpsPerConn
// seed-derived operations, then waits for every goroutine to finish (quiescence)
// and reconciles the eventual-consistency oracle against the engine. It honours
// ctx cancellation: a cancelled context stops connections at their next op
// boundary and the harness still drains every goroutine before returning.
//
// # Determinism
//
// Per the hybrid model, this mode is NOT bit-reproducible: the SEED fixes each
// connection's role and op sequence, but goroutine interleaving is real and
// non-deterministic. Correctness is guarded by the returned [ConcurrentResult]
// (no panic, no unexpected transport error, eventual oracle==engine) plus the
// caller's goleak check — not by replay.
//
// # Concurrency contract
//
// RunConcurrent spawns exactly cfg.Connections goroutines, each with a defined
// lifecycle bounded by cfg.OpsPerConn and ctx; all are joined before return, so
// no goroutine outlives the call. Every goroutine recovers a panic (recording it
// in the result and terminating cleanly) so one connection's bug cannot crash
// the harness or mask a leak.
//
// SEVERAL CALLS MAY DRIVE ONE srv AT THE SAME TIME — bench/contention's
// dst-concurrent-bolt does exactly that — provided each is given a distinct
// Seed. Every fixture a call owns is private to it: the Bolt parameter probe's
// node (rmp #2728) and, when the population includes contended writers, the
// shared counter key space (rmp #2729). The counters are the one fixture whose
// privacy cannot be structural on its own, because a caller may legitimately
// want several sequential calls to keep the same counters; a run that asks for a
// [ConcurrentConfig.ContendedNamespace] another run is already holding against
// this server is therefore REFUSED with an error, never allowed to share it.
func RunConcurrent(ctx context.Context, srv *SimServer, cfg ConcurrentConfig) (ConcurrentResult, error) {
	if cfg.Connections <= 0 {
		cfg.Connections = 1
	}
	if cfg.OpsPerConn <= 0 {
		cfg.OpsPerConn = 1
	}
	mix := cfg.Mix
	if mix == nil {
		mix = defaultConcurrentMix()
	}

	res := ConcurrentResult{
		Seed:             cfg.Seed,
		Connections:      cfg.Connections,
		BaselineRoutines: runtime.NumGoroutine(),
	}

	// The master seed seeds a role/op-stream sub-seed PER CONNECTION up front (on
	// this single goroutine), so the population and each connection's op sequence
	// are a deterministic function of cfg.Seed even though the goroutines then run
	// concurrently. Drawing the sub-seeds here — not inside the goroutines — keeps
	// the draw order independent of the non-deterministic scheduling.
	master := NewSeed(cfg.Seed)
	connSeeds := make([]uint64, cfg.Connections)
	roles := make([]concurrentRole, cfg.Connections)
	haveContended := false
	for i := range connSeeds {
		connSeeds[i] = master.Uint64N(^uint64(0))
		roles[i] = pickRole(master, mix)
		if roles[i] == roleTxContended {
			haveContended = true
			res.ContendedConnections++
		}
	}

	// Bolt parameter type matrix (rmp #2462), before any connection spawns: every
	// PackStream kind a driver can bind is sent over the real wire and verified
	// by read-back. The probe is population-neutral (it deletes the single node
	// it creates), so it perturbs neither the node-count oracle below nor the
	// per-connection seed streams.
	//
	// Callers may run many RunConcurrent calls against ONE srv at the same time —
	// bench/contention's dst-concurrent-bolt does exactly that — so the probe's
	// fixture is private to this call (rmp #2728). Neutrality alone was never
	// enough: with a shared fixture the probes stayed neutral by deleting each
	// OTHER's nodes, which corrupted their own oracles and amplified the engine
	// work the arm was there to measure.
	res.WireParamFailures = probeWireParamTypes(ctx, srv)

	if cfg.ContendedCounters <= 0 {
		cfg.ContendedCounters = 2
	}
	// This run's shared counter key space (rmp #2729). Its namespace is the
	// caller's when the caller named one — several sequential calls may form one
	// logical run over a persistent store — and derived from the seed otherwise.
	space := counterSpace{ns: cfg.ContendedNamespace, n: cfg.ContendedCounters}
	if space.ns == "" {
		space.ns = defaultContendedNamespace(cfg.Seed)
	}

	// Seed the shared counters BEFORE any contended connection spawns, over a
	// setup connection on this goroutine, so every contended transaction finds
	// its counter committed. The seeded nodes are acknowledged creates like any
	// other, so they enter the eventual-consistency oracle (added to the tally
	// after the post-join load below).
	//
	// The key space is LEASED for the whole run: the seeding is a
	// check-then-CREATE with no cross-caller atomicity, and the oracle below
	// adjudicates each counter against THIS run's acknowledged increments alone,
	// so a second run holding the same namespace against the same server would
	// break both. Refusing is fail-stop; sharing was fail-silent.
	seededCounters := 0
	if haveContended {
		if !contendedSpaceLeases.acquire(srv, space.ns) {
			return res, fmt.Errorf(
				"sim: contended counter namespace %q is already held by another run against this "+
					"server: its increments would be adjudicated against this run's acknowledged "+
					"tally (give each concurrent run a distinct Seed, or a distinct "+
					"ContendedNamespace)", space.ns)
		}
		defer contendedSpaceLeases.release(srv, space.ns)
		for k := 0; k < cfg.ContendedCounters; k++ {
			created, err := seedContendedCounter(srv, space, k)
			if err != nil {
				return res, fmt.Errorf("sim: seed contended counter %d: %w", k, err)
			}
			if created {
				seededCounters++
			}
		}
	}

	var (
		ackedCreates    atomic.Int64
		panics          atomic.Int64
		transportErrors atomic.Int64
		boundedRejects  atomic.Int64
		histClock       *atomic.Int64
		wg              sync.WaitGroup
	)
	if cfg.RecordHistory {
		histClock = new(atomic.Int64)
		if haveContended {
			// The state the history starts from: a counter a previous call of
			// the same logical run already incremented does not start at 0.
			initial, err := readContendedCounters(srv, space)
			if err != nil {
				return res, fmt.Errorf("sim: read initial contended counters: %w", err)
			}
			res.CounterInitial = initial
		}
	}

	// Per-connection name logs: each goroutine writes ONLY to its own element,
	// so there is no sharing and no lock on the hot path (the reliability
	// mandate's no-hidden-shared-state rule). The harness unions them into the
	// result AFTER wg.Wait, where the writes are already published by the
	// wait's happens-before edge. Model: store/txn group_commit_durability_test's
	// ackedByWorker pattern.
	writerLogs := make([]writerLog, cfg.Connections)
	for i := range writerLogs {
		writerLogs[i].conn = i
	}

	for i := 0; i < cfg.Connections; i++ {
		wg.Add(1)
		go func(connSeed uint64, role concurrentRole, wl *writerLog) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					panics.Add(1)
				}
			}()
			runConnection(ctx, srv, connSeed, role, cfg.OpsPerConn, mix.OverloadHeavyWrites, space, &counters{
				ackedCreates:    &ackedCreates,
				transportErrors: &transportErrors,
				boundedRejects:  &boundedRejects,
				clock:           histClock,
			}, wl)
		}(connSeeds[i], roles[i], &writerLogs[i])
	}
	wg.Wait()

	res.AckedCreates = ackedCreates.Load() + int64(seededCounters)
	res.Panics = panics.Load()
	res.TransportErrors = transportErrors.Load()
	res.BoundedRejects = boundedRejects.Load()

	// Union the per-connection name logs now that every writer goroutine has been
	// joined (wg.Wait publishes their appends). The order is not significant — the
	// durable-commit scenario compares SETS — so a simple concatenation suffices.
	res.ContendedAcked = make([]int64, cfg.ContendedCounters)
	for i := range writerLogs {
		res.AckedNames = append(res.AckedNames, writerLogs[i].acked...)
		res.IssuedNames = append(res.IssuedNames, writerLogs[i].issued...)
		res.FailedNames = append(res.FailedNames, writerLogs[i].failed...)
		res.TxMarkersAcked = append(res.TxMarkersAcked, writerLogs[i].txMarkersAcked...)
		res.TxMarkersRefused = append(res.TxMarkersRefused, writerLogs[i].txMarkersRefused...)
		res.TxIssued += writerLogs[i].txIssued
		res.TxCommitted += writerLogs[i].txCommitted
		res.TxConflicted += writerLogs[i].txConflicted
		res.TxRolledBack += writerLogs[i].txRolledBack
		res.TxFailed += writerLogs[i].txFailed
		res.TxAmbiguous += writerLogs[i].txAmbiguous
		res.IsoMonotonicViolations += writerLogs[i].isoMonotonicViolations
		res.IsoRYOWViolations += writerLogs[i].isoRYOWViolations
		res.IsoBatchViolations += writerLogs[i].isoBatchViolations
		res.IsoReads += writerLogs[i].isoReads
		res.OverloadHeavyIssued += writerLogs[i].overloadHeavyIssued
		res.OverloadHeavyAcked += writerLogs[i].overloadHeavyAcked
		res.OverloadHeavyIgnored += writerLogs[i].overloadHeavyIgnored
		res.OverloadHeavyAdjudications += writerLogs[i].overloadHeavyAdjudications
		res.OverloadHeavyViolations += writerLogs[i].overloadHeavyViolations
		for k, v := range writerLogs[i].contendedAcked {
			res.ContendedAcked[k] += v
		}
		res.CounterHistory = append(res.CounterHistory, writerLogs[i].history...)
	}

	// Transaction-granular quiescence verification (rmp #2439): every
	// acknowledged marker present, every refused marker absent, and every
	// contended counter equal to its acknowledged increments (zero lost
	// updates). Runs over a fresh connection, like the node-count oracle.
	//
	// It reads all cfg.ContendedCounters counters UNCONDITIONALLY, so
	// ContendedFinal comes back sized exactly like ContendedAcked whatever the
	// seeded role draw produced and whether or not any transaction was issued
	// (rmp #2552). Sizing the two by different predicates — the acknowledged
	// tally by the configured counter count, the finals by whether a contended
	// writer happened to be drawn — is what let a caller indexing both by the
	// same k run off the end of one of them, killing the PROCESS rather than
	// failing the run.
	//
	// Reading a counter no connection touched costs one query and is not
	// vacuous: it has no node, so it reads 0, which is exactly its acknowledged
	// total — and a counter that nonetheless holds a value nobody acknowledged is
	// now caught instead of never being looked at.
	if cfg.SkipQuiescenceReads {
		res.FinalRoutines = runtime.NumGoroutine()
		return res, nil
	}
	var finalCall int64
	if histClock != nil {
		finalCall = histClock.Add(1)
	}
	missing, phantom, finals, err := verifyTxQuiescence(srv,
		res.TxMarkersAcked, res.TxMarkersRefused, space)
	if err != nil {
		return res, fmt.Errorf("sim: concurrent tx quiescence verification: %w", err)
	}
	if histClock != nil && haveContended {
		finalReturn := histClock.Add(1)
		for k, v := range finals {
			res.CounterHistory = append(res.CounterHistory,
				CounterOp{Conn: -1, Counter: k, Read: v, Call: finalCall, Return: finalReturn})
		}
	}
	res.TxMissingAcked = missing
	res.TxPhantomRefused = phantom
	res.ContendedFinal = finals

	// Reconcile the eventual-consistency oracle at quiescence: count the engine's
	// live nodes over a fresh connection and compare to the acknowledged creates.
	n, err := queryNodeCount(srv)
	if err != nil {
		return res, fmt.Errorf("sim: concurrent quiescence node-count: %w", err)
	}
	res.EngineNodeCount = n
	res.FinalRoutines = runtime.NumGoroutine()
	return res, nil
}

// concurrentRole is the behaviour a single connection plays for its whole
// lifetime.
type concurrentRole int

const (
	roleWriter concurrentRole = iota
	roleReader
	roleOverload
	roleTxWriter
	roleTxContended
	roleBatchWriter
	roleIsoReader
	roleRYOWWriter
)

// pickRole draws a role from the weighted mix using one float64 from seed.
func pickRole(seed *Seed, mix *ConcurrentMix) concurrentRole {
	weights := [...]struct {
		w    float64
		role concurrentRole
	}{
		{mix.WriterWeight, roleWriter},
		{mix.ReaderWeight, roleReader},
		{mix.OverloadWeight, roleOverload},
		{mix.TxWriterWeight, roleTxWriter},
		{mix.TxContendedWeight, roleTxContended},
		{mix.BatchWriterWeight, roleBatchWriter},
		{mix.IsoReaderWeight, roleIsoReader},
		{mix.RYOWWriterWeight, roleRYOWWriter},
	}
	total := 0.0
	for _, e := range weights {
		total += e.w
	}
	if total <= 0 {
		_ = seed.Float64()
		return roleWriter
	}
	t := seed.Float64() * total
	acc := 0.0
	for _, e := range weights {
		acc += e.w
		if t < acc {
			return e.role
		}
	}
	return roleRYOWWriter
}

// counters bundles the atomic tallies a connection goroutine updates. The
// tallies are SHARED across every connection (they aggregate the whole run), so
// they are atomics; the per-connection name log is separate and unshared (see
// [writerLog]).
type counters struct {
	ackedCreates    *atomic.Int64
	transportErrors *atomic.Int64
	boundedRejects  *atomic.Int64
	// clock is the run's logical history clock (rmp #3034); nil when the run
	// records no history, which is what every recording site tests.
	clock *atomic.Int64
}

// tick returns the next logical timestamp. Only called when clock is non-nil.
func (c *counters) tick() int64 { return c.clock.Add(1) }

// writerLog records the create names a single writer connection issued, had
// acknowledged, and saw explicitly failed. It is owned by exactly one goroutine
// (never shared), so it needs no synchronisation; the harness reads it only
// after joining that goroutine. A reader connection leaves it empty, and an
// overload connection populates only the heavy-write tallies below, and only
// when its mix enabled that family (rmp #2736).
type writerLog struct {
	issued []string // every create name sent (RUN issued), any outcome
	acked  []string // create names with a SUCCESS-terminated PULL
	failed []string // create names with an explicit proto.Failure (never IGNORED)

	// Transaction-granular ledger (rmp #2439), used by the transactional
	// roles and empty for the others. Same ownership rule: one goroutine,
	// no synchronisation, read only after the join.
	txMarkersAcked   []string
	txMarkersRefused []string
	txIssued         int64
	txCommitted      int64
	txConflicted     int64
	txRolledBack     int64
	txFailed         int64
	txAmbiguous      int64
	// contendedAcked is the per-shared-counter tally of acknowledged
	// read-modify-write increments this connection made (len = the run's
	// contended counter count; nil for other roles).
	contendedAcked []int64

	// Heavy-write overload tallies (rmp #2736), goroutine-owned like the rest
	// and reconciled into [ConcurrentResult] after the join. Zero for every
	// role but the overload one, and for an overload connection whose mix did
	// not enable the family.
	overloadHeavyIssued        int64
	overloadHeavyAcked         int64
	overloadHeavyIgnored       int64
	overloadHeavyAdjudications int64
	overloadHeavyViolations    int64

	// During-run isolation oracle state (rmp #2440), goroutine-owned like the
	// rest: last-observed floors, violation tallies, and the observation count
	// that proves a green run non-vacuous.
	isoLastCounter         []int64
	isoLastBatchCount      int64
	isoMonotonicViolations int64
	isoRYOWViolations      int64
	isoBatchViolations     int64
	isoReads               int64

	// conn and history are the connection's index and its recorded counter
	// operations (rmp #3034), goroutine-owned like the rest. history stays nil
	// unless the run records one.
	conn    int
	history []CounterOp
}

// record appends a counter operation to the connection's history.
func (wl *writerLog) record(op CounterOp) {
	op.Conn = wl.conn
	wl.history = append(wl.history, op)
}

// runConnection opens one client connection, plays its role for up to opsPerConn
// operations (stopping early on ctx cancellation), and closes the connection. It
// never panics out: a transport error stops the connection cleanly (recorded in
// the counters), so a connection reset by the server does not crash the harness.
func runConnection(ctx context.Context, srv *SimServer, connSeed uint64, role concurrentRole, opsPerConn int, heavyWrites bool, space counterSpace, c *counters, wl *writerLog) {
	client, err := srv.Dial()
	if err != nil {
		c.transportErrors.Add(1)
		return
	}
	defer func() { _ = client.Close() }()

	if err := client.Connect(ctx); err != nil {
		// A connect failure during shutdown (listener closing) is not a fault if
		// the context is already cancelled; otherwise it is a transport error.
		if ctx.Err() == nil {
			c.transportErrors.Add(1)
		}
		return
	}

	if role == roleTxContended {
		wl.contendedAcked = make([]int64, space.n)
	}
	if role == roleIsoReader {
		wl.isoLastCounter = make([]int64, space.n)
	}
	seed := NewSeed(connSeed)
	uniq := connSeed // per-connection namespace so writers never collide on names
	for op := 0; op < opsPerConn; op++ {
		if ctx.Err() != nil {
			return
		}
		if stop := playOneOp(client, role, seed, uniq, op, heavyWrites, space, c, wl); stop {
			return
		}
	}
}

// playOneOp performs one operation for the connection's role and returns true if
// the connection should stop (a transport error indicating the server closed it).
func playOneOp(client *WireClient, role concurrentRole, seed *Seed, uniq uint64, op int, heavyWrites bool, space counterSpace, c *counters, wl *writerLog) (stop bool) {
	switch role {
	case roleWriter:
		return writerOp(client, seed, uniq, op, c, wl)
	case roleReader:
		return readerOp(client, seed, c)
	case roleOverload:
		return overloadOp(client, seed, uniq, op, heavyWrites, c, wl)
	case roleTxWriter:
		return txWriterOp(client, seed, uniq, op, false, space, c, wl)
	case roleTxContended:
		return txWriterOp(client, seed, uniq, op, true, space, c, wl)
	case roleBatchWriter:
		return batchWriterOp(client, seed, uniq, op, c, wl)
	case roleIsoReader:
		return isoReaderOp(client, seed, space, c, wl)
	case roleRYOWWriter:
		return ryowWriterOp(client, seed, uniq, op, c, wl)
	default:
		return false
	}
}

// writerOp creates one uniquely-named node and counts it as an acknowledged
// create only when the server confirms the commit (SUCCESS-terminated PULL). It
// also records the name into the connection's own [writerLog]: as issued on
// every attempt, as acked on a SUCCESS terminal, and as failed only on an
// EXPLICIT [proto.Failure] (never on IGNORED, whose outcome is ambiguous). The
// name embeds the per-connection seed and the op index, so it is globally unique
// and never reused, which is what lets the durable-commit scenario compare
// recovered/acked/issued/failed as sets.
func writerOp(client *WireClient, seed *Seed, uniq uint64, op int, c *counters, wl *writerLog) (stop bool) {
	name := fmt.Sprintf("c%d-n%d-%d", uniq, op, seed.Uint64N(1<<32))
	wl.issued = append(wl.issued, name)
	resp, err := client.Run(tmplCreatePerson, map[string]any{"name": name, "age": int64(seed.IntN(100))})
	if err != nil {
		c.transportErrors.Add(1)
		return true
	}
	if _, ok := resp.(*proto.Failure); ok {
		// A typed failure at RUN: the statement never streamed, so nothing was
		// committed. Record it as a bounded reject (visible without being a
		// transport fault) and as an explicit failure (asserted absent after a
		// crash). The connection continues; the Bolt server will IGNORE its later
		// messages until RESET, which the durable-commit scenario tolerates.
		c.boundedRejects.Add(1)
		wl.failed = append(wl.failed, name)
		return false
	}
	_, term, err := client.PullAll()
	if err != nil {
		c.transportErrors.Add(1)
		return true
	}
	switch term.(type) {
	case *proto.Success:
		c.ackedCreates.Add(1)
		wl.acked = append(wl.acked, name)
	case *proto.Failure:
		// The commit reached the durability point and failed there (e.g. a WAL
		// fsync fault poisoned the writer, or a subsequent commit hit the sticky
		// error): the transaction rolled back, so this name applied nothing.
		c.boundedRejects.Add(1)
		wl.failed = append(wl.failed, name)
	default:
		// IGNORED (connection already FAILED) or any other terminal: ambiguous
		// outcome, counted as a bounded reject but NOT asserted absent.
		c.boundedRejects.Add(1)
	}
	return false
}

// readerOp runs a bounded read; a typed failure is a bounded reject, a transport
// error stops the connection.
func readerOp(client *WireClient, seed *Seed, c *counters) (stop bool) {
	q := readTemplates[seed.IntN(len(readTemplates))]
	var params map[string]any
	if q.needsAge {
		params = map[string]any{"age": int64(seed.IntN(100))}
	}
	if _, err := client.Run(q.cypher, params); err != nil {
		c.transportErrors.Add(1)
		return true
	}
	if _, term, err := client.PullAll(); err != nil {
		c.transportErrors.Add(1)
		return true
	} else if _, ok := term.(*proto.Failure); ok {
		c.boundedRejects.Add(1)
	}
	return false
}

// overloadOp issues one bounded overload operation; the engine's cap (a typed
// bound error) is the expected, acceptable outcome and is counted as a bounded
// reject, not a fault.
//
// # Why the heavy WRITE family is conditional (rmp #2736)
//
// [OverloadLargeCreateTx] is the only write-shaped family, and it is drawn only
// when the caller's mix set [ConcurrentMix.OverloadHeavyWrites]. Otherwise it is
// mapped to the large-result READ, exactly as it was before #2736.
//
// The reason the mapping exists is the run's own node-count oracle:
// [ConcurrentResult.Consistent] compares the engine's WHOLE live population
// against the acknowledged creates, and queryNodeCount counts every label. A
// heavy write commits [overloadCreateBatch] nodes that no tally acknowledged, so
// an unaccounted one would break that oracle on every run it was drawn in — and
// the count cannot simply be scoped to the writers' label, because a
// label-scoped count would stop seeing a phantom of any other label. So the
// mapping was never accidental; what was wrong is that it applied
// unconditionally, which left the only heavy-write family issued by no
// production path at all.
//
// An enabled run keeps the oracle intact the way probeWireParamTypes keeps its
// own fixture harmless — by leaving the population as it found it. Each heavy
// write is tagged, adjudicated against its acknowledgement, and then deleted;
// see [overloadHeavyWriteOp].
//
// A typed bound also leaves the connection in the Bolt FAILED state, which makes
// the server IGNORE every later message on it. An enabled connection therefore
// RESETs after a bound, or the heavy family would be drawn and then discarded
// unissued. Measured on the "overload" scenario's own shape and seed (12
// connections x 8 operations, seed 0x07E410AD), which draws 13 heavy writes:
// without this RESET the engine acknowledged 3 of them and IGNORED 10; with it,
// 13 of 13 were acknowledged and none IGNORED. That is what
// [ConcurrentResult.OverloadHeavyIgnored] exists to keep visible.
func overloadOp(client *WireClient, seed *Seed, uniq uint64, op int, heavyWrites bool, c *counters, wl *writerLog) (stop bool) {
	fam := OverloadFamily(seed.IntN(overloadFamilyCount))
	if fam == OverloadLargeCreateTx && heavyWrites {
		// The tag mirrors writerOp's unique-name scheme: the connection seed, the
		// op index, and a draw from the connection's own stream, so no two heavy
		// writes — in this run or any other against the same server — can be
		// adjudicated against each other's nodes.
		tag := fmt.Sprintf("bulk-c%d-o%d-%d", uniq, op, seed.Uint64N(1<<32))
		return overloadHeavyWriteOp(client, tag, c, wl)
	}
	if fam == OverloadLargeCreateTx {
		fam = OverloadLargeResultSet
	}
	out, err := (OverloadActor{}).Run(client, fam)
	if err != nil {
		c.transportErrors.Add(1)
		return true
	}
	if out.BoundedError {
		c.boundedRejects.Add(1)
		if heavyWrites {
			// Clear the FAILED state so this connection's remaining operations —
			// one of which may be a heavy write — are issued instead of IGNOREd.
			return txReset(client, c)
		}
	}
	return false
}

// overloadHeavyWriteOp issues one tagged heavy write, adjudicates the population
// it committed against its acknowledgement, and removes it again (rmp #2736).
// The three steps are one unit on purpose:
//
//   - ISSUE — one autocommit statement creating [overloadCreateBatch] nodes,
//     every one carrying tag in its run property.
//   - ADJUDICATE — count the nodes carrying THIS tag. An acknowledged commit
//     must have committed all of the batch; a refused one must have committed
//     none of it. Anything else is [adjudicateHeavyWrite]'s violation, tallied
//     in [ConcurrentResult.OverloadHeavyViolations] and asserted zero by
//     [ConcurrentResult.Consistent]. The tag is what makes the count answerable
//     at all, since sibling connections are writing the same label concurrently.
//   - REMOVE — delete the tagged nodes, so the heavy write leaves the run's
//     population as it found it and the node-count oracle stays valid. A cleanup
//     the engine refuses leaves residue, which that same oracle then reports.
//
// A bound at any step is a bounded reject followed by a RESET, so the later
// steps still run on this connection rather than being IGNOREd.
func overloadHeavyWriteOp(client *WireClient, tag string, c *counters, wl *writerLog) (stop bool) {
	query, params := OverloadActor{Tag: tag}.statement(OverloadLargeCreateTx)

	wl.overloadHeavyIssued++
	outcome, stop := runHeavyCreate(client, query, params, c)
	if stop {
		return true
	}
	switch outcome {
	case heavyCreateAcked:
		wl.overloadHeavyAcked++
	case heavyCreateIgnored:
		wl.overloadHeavyIgnored++
	case heavyCreateRefused:
	}
	acked := outcome == heavyCreateAcked

	got, ok, stop := wireScalar(client, overloadBulkCountStmt, params, c)
	if stop {
		return true
	}
	if ok {
		wl.overloadHeavyAdjudications++
		if adjudicateHeavyWrite(acked, got) {
			wl.overloadHeavyViolations++
		}
	}

	return overloadBulkCleanup(client, params, c)
}

// heavyCreateOutcome is how the server answered one heavy create.
type heavyCreateOutcome int

const (
	// heavyCreateAcked — the commit was acknowledged (a SUCCESS terminal).
	heavyCreateAcked heavyCreateOutcome = iota
	// heavyCreateRefused — a typed FAILURE: the engine declared a bound and
	// applied nothing. An acceptable, graceful outcome.
	heavyCreateRefused
	// heavyCreateIgnored — an IGNORED reply: the connection was still in the
	// Bolt FAILED state from an earlier bound, so the statement never reached
	// the engine. NOT an outcome of the write, but the absence of one.
	heavyCreateIgnored
)

// runHeavyCreate issues one heavy create and classifies the server's answer.
//
// A typed refusal is the engine's declared bound: it is counted as a bounded
// reject and cleared with a RESET, so the caller can still adjudicate the
// (necessarily empty) population it left behind.
//
// An IGNORED reply is kept SEPARATE from that refusal on purpose. Both leave the
// engine untouched, so the population adjudication cannot tell them apart, and
// classifyResponse maps them to the same bucket — but a refusal is the engine
// answering and an IGNORED is the harness having lost the exercise, and counting
// the second as the first is how the read-only path measured graceful
// degradation it had never provoked.
func runHeavyCreate(client *WireClient, query string, params map[string]any, c *counters) (heavyCreateOutcome, bool) {
	resp, err := client.Run(query, params)
	if err != nil {
		c.transportErrors.Add(1)
		return heavyCreateIgnored, true
	}
	if outcome, refused := classifyHeavyResponse(resp, c); refused {
		return outcome, txReset(client, c)
	}
	_, term, err := client.PullAll()
	if err != nil {
		c.transportErrors.Add(1)
		return heavyCreateIgnored, true
	}
	if outcome, refused := classifyHeavyResponse(term, c); refused {
		return outcome, txReset(client, c)
	}
	return heavyCreateAcked, false
}

// classifyHeavyResponse splits a non-acknowledging reply into the engine's own
// typed refusal (a bounded reject, tallied) and a discarded message (nothing
// tallied, because nothing happened).
func classifyHeavyResponse(resp any, c *counters) (heavyCreateOutcome, bool) {
	switch resp.(type) {
	case *proto.Ignored:
		return heavyCreateIgnored, true
	case *proto.Failure:
		c.boundedRejects.Add(1)
		return heavyCreateRefused, true
	}
	return heavyCreateAcked, false
}

// overloadBulkCleanup removes the nodes carrying one heavy write's tag, so the
// heavy write is population-neutral and the run's node-count oracle is unchanged
// by it.
func overloadBulkCleanup(client *WireClient, params map[string]any, c *counters) (stop bool) {
	resp, err := client.Run(overloadBulkDeleteStmt, params)
	if err != nil {
		c.transportErrors.Add(1)
		return true
	}
	if _, refused := classifyResponse(resp); refused {
		c.boundedRejects.Add(1)
		return txReset(client, c)
	}
	_, term, err := client.PullAll()
	if err != nil {
		c.transportErrors.Add(1)
		return true
	}
	if _, refused := classifyResponse(term); refused {
		c.boundedRejects.Add(1)
		return txReset(client, c)
	}
	return false
}

// queryNodeCount counts the engine's live nodes over a fresh connection at
// quiescence.
func queryNodeCount(srv *SimServer) (int64, error) {
	c, err := srv.Dial()
	if err != nil {
		return 0, err
	}
	defer func() { _ = c.Close() }()
	if err := c.Connect(context.Background()); err != nil {
		return 0, err
	}
	if _, err := c.Run("MATCH (n) RETURN count(n)", nil); err != nil {
		return 0, err
	}
	records, _, err := c.PullAll()
	if err != nil {
		return 0, err
	}
	if len(records) != 1 || len(records[0].Data) != 1 {
		return 0, fmt.Errorf("sim: node-count query shape unexpected: %d record(s) %v", len(records), records)
	}
	n, ok := records[0].Data[0].(int64)
	if !ok {
		return 0, fmt.Errorf("sim: node-count not an int64: %T", records[0].Data[0])
	}
	return n, nil
}
