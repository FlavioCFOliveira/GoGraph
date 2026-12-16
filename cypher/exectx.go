package cypher

// exectx.go — engine-level explicit (multi-statement) transactions.
//
// [Engine.RunInTx] is autocommit: each call is its own transaction that becomes
// durable-then-visible at the end of its own visibility-barrier window. An
// [ExplicitTx], by contrast, spans MANY statements: writes from every
// [ExplicitTx.Exec] in the handle accumulate and become durable together at
// [ExplicitTx.Commit], or unwind together at [ExplicitTx.Rollback]. It is the
// engine substrate for the Bolt BEGIN / RUN / COMMIT / ROLLBACK protocol
// (bolt/server), where a single client transaction issues several statements
// and expects all-or-nothing semantics across them.
//
// # The two wirings
//
// The handle works on both engine wirings (see [Engine]):
//
//   - WAL-backed ([NewEngineWithStore]). BeginTx opens one [txn.Tx]; that tx is a
//     registered writer from BEGIN until COMMIT/ROLLBACK, which since rmp #2306
//     excludes no other writer — it only holds a quiesce off. On
//     Commit the WAL is fsynced ONCE for the whole transaction (Durability); on
//     Rollback the WAL transaction is discarded, so a fresh recovery observes
//     none of the rolled-back writes.
//
//   - store-less ([NewEngine]). There is no WAL, so durability does not apply
//     (nothing is persisted). BeginTx acquires NO writer serialisation at all
//     since rmp #2306: the engine's writer mutex used to be taken here and held
//     until COMMIT/ROLLBACK, which made a paused client block every other writer in
//     the process — and, because the acquire on the autocommit side was not
//     context-aware, block it with the blocked caller's deadline IGNORED (measured
//     at ten minutes against a 200 ms deadline). Write-write isolation now comes
//     from MVCC: two transactions overlap and a genuine collision is REFUSED by
//     per-object first-updater-wins detection (rmp #2300) rather than prevented.
//     Rollback is honoured in full via the in-memory undo log.
//
// # What serialises an explicit transaction: NOTHING
//
// As of rmp #2305 there is no transaction-lifetime hold of any kind. The three that
// existed are all gone: the engine's writer mutex and the store's capacity-one
// semaphore (rmp #2306 — [txn.Store.BeginCtx] now only registers the transaction as
// an admitted writer for the quiesce accounting), and the graph's visibility barrier,
// which BeginTx took EXCLUSIVELY and held to COMMIT/ROLLBACK.
//
// What an open transaction holds instead is its own unpublished COMMIT RECORD and one
// reclamation-horizon slot. Each statement takes the schema barrier SHARED for its own
// duration ([lpg.Graph.ApplyInVersionedTx]) and releases it before returning, so
// between statements — across every client round-trip — nothing is held.
//
// The consequence for an ABANDONED transaction is worth stating, because it changed
// in kind rather than degree. It used to be an outage: one paused client blocked every
// other writer in the process. It is now a memory cost: no version the transaction
// could still read is reclaimable while it lives. Both are worth reclaiming, which is
// what [server.Options.MaxTxIdleTime] does, but only the first was an availability
// failure.
//
// Schema changes are a separate matter and keep a lock of their own
// ([Engine.schemaMu]): a DDL scans, validates and only then registers, so the
// exclusive barrier — held for the registration alone — cannot make the sequence
// atomic against a second DDL.
//
// # Atomicity and the undo log
//
// Every Exec applies its mutations to the live in-memory graph EAGERLY, recording
// the inverse of each into ONE shared [undoLog] that accumulates across the whole
// transaction (the design hook documented in undo.go). Rollback replays that log
// in reverse, inside the visibility barrier, restoring the graph to its
// pre-transaction state; the secondary-index buffer and the WAL transaction roll
// back alongside it. Commit fsyncs the WAL once, commits the index buffer, and
// discards the undo log.
//
// # Isolation scope (snapshot isolation for readers)
//
// [Engine.BeginTx] opens one write transaction — a commit record — and publishes it
// exactly once at COMMIT. That single publication is the transaction's commit instant:
// every version its statements wrote becomes visible together, and a rolled-back
// transaction's versions never become visible at all. Atomicity comes from the record,
// which is what MVCC is for; until rmp #2305 it came from an exclusive lock held for
// the transaction's whole lifetime.
//
// A concurrent [Engine.Run] reader takes no lock (rmp #2290) and pins a start
// timestamp, resolving every store as of that instant, so it observes the state before
// this transaction began, in full, for its whole duration — and is neither delayed by
// it nor able to see its uncommitted work. Writes within the transaction itself
// (across multiple [ExplicitTx.Exec] calls) ARE visible to its own subsequent
// statements, because a transaction reads its own versions through the
// ts == txID branch of the visibility rule. (task #1412, isolation option b;
// strengthened by rmp #2290 and rmp #2305.)
//
// # Operational contract: a write transaction blocks NOBODY
//
// An open explicit write transaction blocks neither readers nor writers.
//
// It used to block both, and each was fixed separately. Readers were freed by MVCC
// (rmp #2274 measured the defect: a long read plus one writer collapsed short-read
// throughput 50× and gave a 4.5 µs point query a 1m36s worst-case latency, because
// Go's sync.RWMutex parks every reader arriving behind a queued writer; the same
// measurement now reads 1.89× and 3.973 ms). WRITERS were freed by rmp #2305, which
// retired the exclusive barrier hold spanning BEGIN, every RUN/PULL, COMMIT and all
// the client think-time between them. Gated end-to-end against the official driver by
// bolt/server's TestE2E_TwoExplicitWriteTransactionsOverlap and
// TestE2E_AnIdleExplicitTransactionDoesNotStallAnotherWriter.
//
// Callers should still keep write transactions SHORT, for a different reason than
// before: an open transaction pins the reclamation horizon, so no version it could
// still read is freed while it lives. The cost of an abandoned transaction is version
// memory, not other clients' progress. Prefer autocommit for single-statement writes.
// The reader tail under a held write transaction is characterised by
// BenchmarkReaderLatencyUnderHeldWriteTx.
//
// # Concurrency contract
//
// An ExplicitTx is NOT safe for concurrent use: it is owned by a single caller
// (one Bolt session, whose message loop is single-threaded per connection) and
// its methods must be called in sequence. Distinct ExplicitTx handles, and an
// ExplicitTx alongside autocommit [Engine.RunInTx] calls on the same engine, ARE
// safe to use concurrently — one handle is driven by one goroutine, and two handles
// may now be open at once AND both make progress (rmp #2305, rmp #2306). A collision
// between two open handles on the same object is refused at the conflicting statement
// with a retriable serialization error; see
// cypher.TestExplicitTx_ConflictSurfacesAtTheConflictingStatement.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// ErrTxFinished is returned by [ExplicitTx.Exec], [ExplicitTx.Commit], and
// [ExplicitTx.Rollback] when the transaction has already been committed or
// rolled back. The handle holds no resources after it finishes — the writer
// serialisation is released and any WAL transaction is closed — so a stale call
// is rejected rather than acting on a released transaction. Matchable with
// [errors.Is].
var ErrTxFinished = errors.New("cypher: explicit transaction already finished")

// ErrEngineFailStopped is returned by every operation of an [Engine] whose
// secondary-index state has become undefined: a commit-time index delivery was
// cut short by a panic (see [index.ErrIndexStateUndefined], which the returned
// error also wraps). The engine refuses every later query, transaction and
// commit rather than answer from, or write into, indexes that may be wrong —
// the module's fail-stop contract. [ExplicitTx.Rollback] is still accepted, so
// an open transaction can release what it holds. The graph and the durable log
// are consistent with each other; reopening the database rebuilds the indexes
// from the recovered graph. Matchable with [errors.Is].
//
// The commit during which the delivery panicked returns an error of its own (the
// panic, converted). On the WAL path that commit was already durable and is
// visible, and a reopen replays it; on the in-memory path it is aborted.
var ErrEngineFailStopped = errors.New("cypher: engine fail-stopped")

// failStopped returns nil while the engine is usable and an error wrapping
// [ErrEngineFailStopped] once its index state is undefined. One atomic load.
func (e *Engine) failStopped() error {
	if err := e.idxMgr.Undefined(); err != nil {
		return fmt.Errorf("%w: %w", ErrEngineFailStopped, err)
	}
	return nil
}

// ErrSerializationConflict is the typed, RETRIABLE write-write conflict error:
// the transaction attempted to displace a version another transaction wrote
// after this one began (first-committer-wins; the node is the unit of
// conflict). It can surface from a statement or from [ExplicitTx.Commit] —
// including for a write a void primitive recorded silently, per the doomed-tx
// contract (rmp #2354) — and the failed transaction applied NOTHING: roll it
// back and retry it whole. Matchable with [errors.Is].
//
// It is the [mvcc.ErrSerializationConflict] sentinel re-exported at the
// surface clients import (rmp #2437), the same classification Neo4j gives its
// TransientError.
var ErrSerializationConflict = mvcc.ErrSerializationConflict

// ErrTxPoisoned is returned by [ExplicitTx.Commit] when a prior
// [ExplicitTx.Exec] call returned an [ErrStatementPipeline] error. A poisoned
// transaction cannot be committed: Commit rolls it back and releases it
// instead, so none of its writes survive and the handle is finished (task
// 3557). A later [ExplicitTx.Rollback] is a no-op returning nil. Matchable
// with [errors.Is].
var ErrTxPoisoned = errors.New("cypher: transaction poisoned by a prior failed Exec statement; it was rolled back")

// ErrWriteInReadOnlyTx is returned by [ExplicitTx.Exec] when a writing clause
// (CREATE/MERGE/SET/REMOVE/DELETE/DETACH) or a DDL statement (CREATE/DROP INDEX
// or CONSTRAINT) is issued inside a read-only explicit transaction opened with
// [Engine.BeginReadTx]. A read-only transaction holds neither the engine's
// writer serialisation, the visibility barrier, nor a WAL transaction, so a
// write has no lock, no barrier, and no durable log to record into; it is
// rejected BEFORE any execution so no state change can occur. Matchable with
// [errors.Is].
var ErrWriteInReadOnlyTx = errors.New("cypher: write or DDL statement not allowed in a read-only transaction")

// ErrStatementPipeline wraps a runtime pipeline error from [ExplicitTx.Exec].
// It signals that the query was compiled and ran to completion inside the
// visibility barrier but the execution pipeline failed (e.g. a constraint
// violation, a type error mid-pipeline, a validation error). The partial
// in-memory writes remain in the transaction's accumulated undo log; the
// caller (or the Bolt server layer) may decide whether to roll the whole
// transaction back.
//
// Callers that need to distinguish pipeline errors from compile-time or
// build errors use [errors.As] to unwrap this type; the wrapped error is the
// original pipeline error (matchable via [errors.Is] against sentinel errors
// such as [exec.ErrConstraintViolation]).
type ErrStatementPipeline struct{ Err error }

// Error implements the error interface.
func (e *ErrStatementPipeline) Error() string { return e.Err.Error() }

// Unwrap returns the underlying pipeline error so [errors.Is] and [errors.As]
// traversal works correctly.
func (e *ErrStatementPipeline) Unwrap() error { return e.Err }

// ExplicitTx is an open engine-level transaction spanning one or more
// statements. Obtain one from [Engine.BeginTx]; execute statements with
// [ExplicitTx.Exec] / [ExplicitTx.ExecAny]; finish with exactly one call to
// [ExplicitTx.Commit] or [ExplicitTx.Rollback].
//
// See the package file exectx.go for the full transaction, durability, and
// concurrency contract. In brief: writes accumulate and become durable together
// on Commit (WAL-backed) or unwind together on Rollback; the handle holds NO LOCK
// across its lifetime — each statement takes the schema barrier SHARED for its own
// duration and nothing is held between statements (rmp #2305), and the engine's
// former writer serialisation (Engine.writeMu) no longer exists at all (rmp #2306).
// Write-write isolation therefore comes from per-object conflict detection against
// this transaction's snapshot (rmp #2300), not from exclusion. A concurrent reader
// takes no barrier and observes snapshot isolation against the state before this
// transaction began, without waiting for it (rmp #2290); the handle itself is NOT
// safe for concurrent use by multiple goroutines.
type ExplicitTx struct {
	eng *Engine

	// sess is the caller's session when this handle was opened through one, and nil
	// otherwise (rmp #2329). It is what records this transaction's commit instant, so
	// the caller's NEXT operation waits for the frontier to reach it. A nil session
	// keeps the engine's sessionless contract: snapshot isolation with no
	// cross-transaction promise. See [Session].
	sess *lpg.Session[string, float64]

	// ctx bounds every statement run through this handle. It is the connection
	// context (optionally with a transaction timeout) supplied to BeginTx, so a
	// cancelled connection or an elapsed tx_timeout interrupts an in-flight Exec
	// and the writer mutex can never be held indefinitely.
	ctx context.Context //nolint:containedctx // the connection context bounding every statement on this handle, as the four lines of comment above specify; it is supplied to BeginTx and never outlives the handle

	// finished is set by Commit/Rollback (and by a panic during Exec) so a second
	// finishing call, or any later Exec, is rejected with [ErrTxFinished] and the
	// writer serialisation is never released twice.
	finished bool

	// failed is set when an Exec call returns an [ErrStatementPipeline] error.
	// A poisoned transaction cannot be committed: Commit rolls it back and
	// returns [ErrTxPoisoned] (task 3557).
	failed bool

	// poisonRolledBack is set when Commit rolled a poisoned transaction back:
	// the Rollback a caller may still issue is then a no-op returning nil.
	poisonRolledBack bool

	// readOnly is true when the handle was opened by [Engine.BeginReadTx]. A
	// read-only transaction acquires NONE of the writer serialisation, the
	// visibility barrier, or a WAL transaction: walTx, buf and undo are nil and
	// wtx is the zero value. Each [ExplicitTx.Exec]
	// rejects any writing/DDL statement with [ErrWriteInReadOnlyTx] before
	// execution and routes a read through the engine's concurrent read path
	// at the handle's ONE pinned snapshot (the view field, rmp #2307) — so
	// reads observe SNAPSHOT isolation for the WHOLE transaction (every
	// statement sees the same instant; a commit landing between two statements
	// is invisible to the second) and never block, or are blocked by, other
	// readers or writers. Commit and Rollback on a read-only handle are
	// teardown-only no-ops.
	readOnly bool

	// view is the read instant every statement of a READ-ONLY handle executes
	// at: one snapshot, opened by [Engine.BeginReadTx] and registered with the
	// reclamation horizon for the whole lifetime of the transaction (rmp #2307).
	// It is what makes an explicit read transaction SNAPSHOT-ISOLATED rather
	// than read-committed — without it each Exec opened a fresh instant and a
	// commit landing between two statements became visible mid-transaction.
	//
	// nil on a write handle, which needs no separate view because it must read the
	// PRESENT to see its own uncommitted writes: it resolves through its own
	// transaction id via [mvcc.Visible], not through a pinned start instant.
	//
	// This used to say the write handle holds visMu exclusively from BEGIN to
	// COMMIT so nothing else can publish a commit while it runs. THAT IS FALSE
	// since rmp #2305: no lock spans the handle, other transactions publish
	// commits freely while it is open, and what keeps this handle's own reads
	// stable is the transaction id it stamps its versions with — not exclusion.
	//
	// The horizon slot it occupies is released exactly once, in [release], so
	// every exit path — Commit, Rollback, a panic in Exec, a panic in
	// Commit/Rollback — returns it. A slot that is never returned pins the
	// watermark for the life of the process.
	view *pinnedView

	// paged is the handle's storage transaction on the paged engine and the
	// state its statements share (cypher/paged_write.go). Non-nil exactly on a
	// write handle; nil on a read-only one.
	paged *pagedExplicit
}

// BeginTx opens an explicit, multi-statement transaction bound to ctx. It acquires
// NOTHING: no writer serialisation, no visibility barrier, no lock of any kind.
// Concurrency control is MVCC alone. The caller MUST finish the returned handle with
// exactly one [ExplicitTx.Commit] or [ExplicitTx.Rollback].
//
// This doc used to read "but it does take the graph's visibility barrier
// exclusively, which until rmp #2305 retires it still blocks concurrent writers for
// the transaction's lifetime". THAT IS FALSE and has been since rmp #2305 did retire
// it — the sentence outlived the change it was describing, and it contradicted both
// this file's own header ("What serialises an explicit transaction: NOTHING") and
// the [ExplicitTx.view] field doc. What keeps this handle's reads stable is the
// transaction id it stamps its versions with, not exclusion (rmp #2345).
//
// ctx bounds every statement executed through the handle. Pass the connection
// context (optionally narrowed with a transaction timeout) so that a cancelled
// connection, a server shutdown, or an elapsed timeout interrupts an in-flight
// statement. It no longer guards against a serialisation being held forever —
// there is none to hold — but it still bounds a statement queued behind a DDL.
//
// ctx also bounds the ACQUISITION, not only the statements that follow. BeginTx
// takes three things in order — the writer serialisation, the WAL transaction,
// and the visibility barrier — and every one of them honours ctx, so a caller
// whose deadline elapses while queued behind another writer or behind an
// in-flight reader gets the context error rather than a transaction it is no
// longer entitled to. When that happens NOTHING is left held and no handle is
// returned. Before rmp #2174 two of the three acquisitions ignored ctx entirely:
// the round-3 audit measured a 50 ms deadline returning after 601 ms, and after
// 11.60 s under load, both times with err=nil and a live transaction, which also
// made the Bolt tx_timeout inert at BEGIN.
//
// If ctx is already cancelled or its deadline has elapsed, BeginTx returns
// promptly without acquiring any lock, with an error wrapping the context error
// (matchable via [errors.Is] against [context.Canceled] /
// [context.DeadlineExceeded]).
//
// The error is returned within the deadline plus a small, bounded margin: the
// margin is one scheduling hop, not the holder's remaining tenure. See
// [mvcc.Gate.StrongLockCtx] for how the wait is bounded and how an abandoned
// request is withdrawn.
//
// See exectx.go for the full transaction and concurrency contract, including the
// isolation scope: concurrent readers do NOT block while this transaction is
// open, and observe the state before it began until it commits (task #1412,
// strengthened by rmp #2290).
func (e *Engine) BeginTx(ctx context.Context) (*ExplicitTx, error) {
	return e.beginTxSession(ctx, nil)
}

// beginTxSession is [Engine.BeginTx] optionally bound to a caller session; see
// [Session] and [ExplicitTx.sess].
func (e *Engine) beginTxSession(ctx context.Context, sess *lpg.Session[string, float64]) (*ExplicitTx, error) {
	defer cmetrics.Time("cypher.BeginTx").Stop()
	if err := checkContext(ctx); err != nil {
		cmetrics.IncCounter("cypher.BeginTx.errors", 1)
		return nil, err
	}
	if err := e.failStopped(); err != nil {
		cmetrics.IncCounter("cypher.BeginTx.errors", 1)
		return nil, err
	}
	// The paged engine opens one storage transaction for the handle (task 3450).
	pg := pagedGraphOf(e.g)
	if pg == nil {
		return nil, errNotPagedEngine
	}
	return e.beginPagedTx(ctx, pg, sess)
}

// BeginReadTx opens a read-only explicit transaction bound to ctx. Unlike
// [Engine.BeginTx], it acquires NO writer serialisation, opens NO WAL
// transaction, and does NOT hold the visibility barrier: a read-only
// transaction has no durability obligation and never serialises behind, or
// blocks, a concurrent writer. The caller MUST still finish the returned handle
// with exactly one [ExplicitTx.Commit] or [ExplicitTx.Rollback]; on a read-only
// handle both are teardown-only no-ops (they release nothing, since nothing was
// acquired).
//
// Every statement run through [ExplicitTx.Exec] on the handle:
//
//   - is rejected with [ErrWriteInReadOnlyTx] BEFORE execution if it contains a
//     writing clause ([QueryHasWritingClause]) or is DDL ([ir.IsDDL]) — the
//     rejection is what keeps the lock-free read path safe, since a write would
//     otherwise run with no writer lock, no barrier, and no WAL; and
//   - otherwise runs through the engine's concurrent read path at the
//     transaction's ONE pinned snapshot, taken here at BEGIN and held for the
//     handle's whole lifetime (rmp #2307). Reads therefore observe SNAPSHOT
//     isolation across the statements of the transaction — every statement
//     executes at the same instant, so a commit made by anyone else between two
//     statements is invisible to the second (stronger than Neo4j's documented
//     read-committed default; matching Memgraph's default) — and run fully in
//     parallel with other readers and writers.
//
// The pinned snapshot registers with the version-reclamation horizon for the
// transaction's lifetime, so finish the handle promptly: an abandoned read
// transaction pins version memory until it is torn down.
//
// If ctx is already cancelled or its deadline has elapsed, BeginReadTx returns
// promptly with an error wrapping the context error (matchable via [errors.Is]
// against [context.Canceled] / [context.DeadlineExceeded]).
func (e *Engine) BeginReadTx(ctx context.Context) (*ExplicitTx, error) {
	return e.beginReadTxSession(ctx, nil)
}

// beginReadTxSession is [Engine.BeginReadTx] optionally bound to a caller session.
// The session's only role on a read handle is the WAIT before the snapshot is taken:
// a read transaction publishes no instant, so there is nothing to record.
func (e *Engine) beginReadTxSession(ctx context.Context, sess *lpg.Session[string, float64]) (*ExplicitTx, error) {
	defer cmetrics.Time("cypher.BeginReadTx").Stop()
	if err := checkContext(ctx); err != nil {
		cmetrics.IncCounter("cypher.BeginReadTx.errors", 1)
		return nil, err
	}
	cmetrics.IncCounter("cypher.BeginReadTx.opened", 1)
	return &ExplicitTx{
		eng:      e,
		ctx:      ctx,
		readOnly: true,
		// One read instant for the whole transaction, registered with the
		// reclamation horizon here and released exactly once in release()
		// (rmp #2307). Taken LAST, after every failure return above, so a
		// BeginReadTx that returns an error never leaves a slot pinned.
		view: &pinnedView{snap: beginReadFor(ctx, e, sess)},
		// buf, undo, walTx remain nil; wtx stays the zero value.
	}, nil
}

// Exec runs one statement inside the open transaction and returns a materialised
// [Result]. The statement's writes are applied eagerly and accumulate in the
// transaction; they are NOT made durable or finalised here — that happens once,
// at [ExplicitTx.Commit]. Closing the returned Result releases only its own
// iterator state; it never commits or rolls the transaction back.
//
// A DDL statement (CREATE/DROP INDEX or CONSTRAINT) is rejected: schema changes
// are not transactional in this engine and must be issued outside an explicit
// transaction (autocommit). A read-only statement is permitted and simply
// observes the transaction's current state.
//
// A statement that raises a runtime error is returned directly as the error
// return of Exec. The per-statement writes remain in the accumulated undo log,
// so the caller (the Bolt session) can roll the whole transaction back via
// [ExplicitTx.Rollback] after inspecting the error. A statement that panics is
// converted to an error wrapping
// [ErrInternalPanic]; the in-memory writes of the whole transaction are rolled
// back inside the visibility barrier, the writer serialisation is released, and
// the handle is marked finished (a subsequent Rollback is then a no-op).
//
// Exec returns [ErrTxFinished] if the transaction has already been committed or
// rolled back, or if ctx (the BeginTx context) is already done.
func (tx *ExplicitTx) Exec(query string, params map[string]expr.Value) (res *Result, err error) {
	defer cmetrics.Time("cypher.ExplicitTx.Exec").Stop()
	// Registered before the panic boundary below, so it runs after it on unwind
	// and observes the error a recovered panic sets.
	q := beginQuery(queryAPIExplicitTx)
	defer func() { q.end(res, err) }()
	if tx.finished {
		return nil, ErrTxFinished
	}
	// Read-only transaction: reject any writing/DDL statement BEFORE execution
	// (no writer lock, no barrier, no WAL backs this handle), and route every
	// permitted read through the engine's concurrent read path at the
	// transaction's ONE pinned snapshot (rmp #2307) — snapshot isolation for
	// the whole transaction, not per statement. This path never touches
	// buf/undo/walTx (all nil) or the visibility barrier.
	if tx.readOnly {
		if err := checkContext(tx.ctx); err != nil {
			return nil, err
		}
		// SHOW CONSTRAINTS / SHOW INDEXES are classified as DDL for dispatch but
		// are pure reads (schema introspection): permit them on a read-only
		// transaction. Every schema-WRITING DDL statement (CREATE/DROP
		// INDEX|CONSTRAINT) stays rejected, since it would run with no writer
		// lock, no barrier, and no WAL. SHOW then routes through Run, which
		// dispatches it to the read-only runShow* handler.
		if queryWritesGraph(query) || (ir.IsDDL(query) && !ir.IsShow(query)) {
			// A writing CALL { … } IN TRANSACTIONS body is refused with the error
			// its clause earns, not the read-only one (rmp #3201); a read-only
			// body reaches runRead, which refuses it from the plan.
			if queryHasInTransactions(query) && tx.eng.planHasInTransactions(query) {
				return nil, ErrInTransactionsNotAutocommit
			}
			return nil, ErrWriteInReadOnlyTx
		}
		// At the TRANSACTION's instant, not a fresh one (rmp #2307). Passing
		// tx.view is the whole difference between snapshot isolation and
		// read-committed here: runRead executes at that snapshot and, because
		// the handle owns it, does not release it when the statement ends.
		return tx.eng.runRead(tx.ctx, query, params, tx.view)
	}
	// A panic anywhere in the statement is converted to ErrInternalPanic by this
	// boundary. Registered before the work below so it observes a panic raised in
	// build, drain, or commit-under-barrier. On a panic the in-memory undo was
	// already replayed inside the barrier (replayUndoOnPanic); here we release the
	// writer serialisation, roll back the WAL transaction, and mark the handle
	// finished so it cannot be used or double-released. recoverExecPanic does all
	// of that and sets err.
	defer tx.recoverExecPanic(&err)
	if err := checkContext(tx.ctx); err != nil {
		return nil, err
	}
	// SHOW CONSTRAINTS / SHOW INDEXES are pure reads (schema introspection), so
	// they are permitted inside an explicit transaction. They read the current
	// committed schema — schema-writing DDL cannot run inside a transaction, so
	// the committed schema is exactly what this transaction observes — via the
	// engine's concurrent read path (its own snapshot); they touch neither this
	// transaction's writer lock, WAL, nor undo log.
	if ir.IsShow(query) {
		// runRead with a nil view IS Engine.Run; calling it directly keeps the
		// statement counted once, as this Exec, in the query-level series.
		return tx.eng.runRead(tx.ctx, query, params, nil)
	}
	// Other DDL is not transactional: reject it inside an explicit transaction
	// rather than silently autocommitting a schema change in the middle of a tx.
	if ir.IsDDL(query) {
		return nil, fmt.Errorf("cypher: DDL statement %q is not allowed inside an explicit transaction", query)
	}

	queryReg := newNowAwareRegistry(tx.eng.reg, time.Now())

	entry, autoParams, err := tx.eng.parseAndAnalyse(query)
	params = mergeAutoParams(params, autoParams)
	if err != nil {
		return nil, err
	}
	if entry.semaErr != nil {
		return nil, entry.semaErr
	}
	if entry.hintErr != nil {
		return nil, entry.hintErr
	}
	// Each batch of CALL { … } IN TRANSACTIONS commits on its own, which an
	// explicit transaction, committed as a whole, cannot allow (rmp #3201).
	if entry.inTx != nil {
		return nil, ErrInTransactionsNotAutocommit
	}

	// EXPLAIN / PROFILE prefix (rmp #2721). Diverted before the mutator is built
	// and before the statement takes the schema barrier, so an EXPLAIN inside an
	// open write transaction still executes nothing.
	//
	// The plan is built — and, for PROFILE, executed — against its OWN read
	// snapshot rather than this transaction's uncommitted state, exactly as
	// [Engine.Explain] and [Engine.Profile] do when called on the same engine. A
	// prefixed statement therefore does not observe writes this transaction has
	// not committed. That is a diagnostic reading the committed graph, not a
	// statement of the transaction.
	// A PROFILE of a WRITING statement executes inside THIS transaction, exactly
	// as the unprefixed statement would, with the measuring wrapper installed by
	// the write builder (rmp #2790); every other prefixed statement is diverted.
	var prof *exec.Profiler
	if entry.planMode == parser.PlanModeProfile && entry.containsWrite {
		prof = exec.NewProfiler()
	} else if entry.planMode != parser.PlanModeNone {
		return tx.eng.runPlanPrefixed(tx.ctx, entry, params, nil)
	}

	if err := checkParamPresence(entry.paramRefs, params); err != nil {
		return nil, err
	}
	if err := checkParamTypesCached(entry, params); err != nil {
		return nil, err
	}

	// The paged engine runs the statement on the handle's storage transaction
	// (task 3450).
	if tx.paged != nil {
		return tx.execPaged(entry, queryReg, params, prof)
	}
	return nil, errNotPagedEngine
}

// ExecAny is the [ExplicitTx.Exec] variant taking params as map[string]any,
// converting Go native values to [expr.Value] via [BindParams].
func (tx *ExplicitTx) ExecAny(query string, params map[string]any) (*Result, error) {
	converted, err := BindParams(params)
	if err != nil {
		return nil, err
	}
	return tx.Exec(query, converted)
}

// Commit validates the transaction's final state against the constraints,
// then commits its storage transaction: every statement's writes become durable
// and visible together. A violation or a storage failure rolls the transaction
// back and is returned. After Commit the handle is finished.
//
// Commit returns [ErrTxFinished] if the transaction was already committed or
// rolled back. If a prior [ExplicitTx.Exec] call returned an
// [ErrStatementPipeline] error the transaction is poisoned: Commit rolls it
// back and releases it, then returns [ErrTxPoisoned] (joined with the
// rollback's error, if any), so a caller that only checks the error leaks
// nothing; a later [ExplicitTx.Rollback] is a no-op returning nil (task 3557).
func (tx *ExplicitTx) Commit() (err error) {
	defer cmetrics.Time("cypher.ExplicitTx.Commit").Stop()
	if tx.finished {
		return ErrTxFinished
	}
	// Read-only transaction: teardown only. No writer lock, no barrier, and no
	// WAL transaction were acquired, so there is nothing to make durable or
	// release beyond marking the handle finished (release() guards on
	// wtx is the zero value here). A second call is ErrTxFinished.
	if tx.readOnly {
		tx.release()
		cmetrics.IncCounter("cypher.ExplicitTx.committed", 1)
		return nil
	}
	if tx.failed {
		rerr := tx.Rollback()
		tx.poisonRolledBack = true
		if rerr != nil {
			return errors.Join(ErrTxPoisoned, rerr)
		}
		return ErrTxPoisoned
	}
	// The paged engine commits its storage transaction (task 3450).
	if tx.paged != nil {
		return tx.commitPaged()
	}
	return errNotPagedEngine
}

// Rollback ends the transaction: a read-only handle releases its snapshot; a
// write handle rolls back its storage transaction, leaving nothing of it, and
// returns the rollback's error wrapped. After Rollback the handle is finished.
// It returns [ErrTxFinished] if the transaction was already committed or rolled
// back, except after a Commit that rolled a poisoned transaction back
// ([ErrTxPoisoned]): that Rollback is a no-op returning nil (task 3557).
func (tx *ExplicitTx) Rollback() (err error) {
	defer cmetrics.Time("cypher.ExplicitTx.Rollback").Stop()
	if tx.finished {
		if tx.poisonRolledBack {
			return nil
		}
		return ErrTxFinished
	}
	// Read-only transaction: teardown only (see Commit). Nothing to unwind —
	// no undo log, index buffer, WAL transaction, or held barrier — so this
	// just finishes the handle. A second call is ErrTxFinished.
	if tx.readOnly {
		tx.release()
		cmetrics.IncCounter("cypher.ExplicitTx.rolledBack", 1)
		return nil
	}
	// The paged engine aborts its storage transaction (task 3450).
	if tx.paged != nil {
		return tx.rollbackPaged()
	}
	return errNotPagedEngine
}

// recoverExecPanic is the deferred recover boundary for [ExplicitTx.Exec]. The
// in-memory undo for the whole transaction was already replayed inside the
// barrier by replayUndoOnPanic before the panic reached here; this handler then
// rolls back the WAL transaction, releases the writer serialisation, marks the
// handle finished (so a subsequent Rollback is a no-op against the now-empty
// undo log), and converts the panic to an error wrapping [ErrInternalPanic].
//
// errp must be a pointer: the deferred recover writes through Exec's named error
// return on Exec's stack frame, so this is structurally required, not the style
// choice gocritic's ptrToRefParam assumes.
//
//nolint:gocritic // ptrToRefParam: errp must be the caller's named-return pointer
func (tx *ExplicitTx) recoverExecPanic(errp *error) {
	if r := recover(); r != nil {
		// The storage transaction is aborted and the handle finished, so a
		// later Rollback is ErrTxFinished (task 3450).
		if tx.paged != nil && !tx.finished {
			tx.finished = true
			_ = tx.paged.tx.Rollback(context.WithoutCancel(tx.ctx)) // converting the panic; nothing further is actionable
		}
		convertQueryPanic(r, errp, "cypher.ExplicitTx.Exec", "cypher.ExplicitTx.Exec.panics")
	}
}

// release finishes a read-only handle exactly once: it returns the handle's
// horizon slot (rmp #2307). Idempotent via the finished flag; clearing view
// makes a double release unrepresentable, since EndRead on an already-returned
// slot would corrupt the watermark for every other reader.
func (tx *ExplicitTx) release() {
	if tx.finished {
		return
	}
	tx.finished = true
	if tx.view != nil {
		tx.eng.g.EndRead(tx.view.snap)
		tx.view = nil
	}
}
