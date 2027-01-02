package cypher

// exectx.go — engine-level explicit (multi-statement) transactions.
//
// [Engine.RunInTx] is autocommit: each call is its own transaction, published at
// its own commit. An [ExplicitTx], by contrast, spans MANY statements: writes
// from every [ExplicitTx.Exec] in the handle accumulate and become visible
// together at [ExplicitTx.Commit], or unwind together at [ExplicitTx.Rollback].
// It is the engine substrate for the Bolt BEGIN / RUN / COMMIT / ROLLBACK
// protocol (bolt/server), where a single client transaction issues several
// statements and expects all-or-nothing semantics across them.
//
// # Storage
//
// The handle runs on the graph's paged engine; BeginTx over any other backend
// returns errNotPagedEngine. BeginTx opens one storage transaction (`paged.Tx`)
// for the handle and takes no writer serialisation (rmp #2306): write-write
// isolation comes from MVCC, and a genuine collision is REFUSED by per-object
// first-updater-wins detection (rmp #2300) rather than prevented.
//
//   - Commit publishes every write of the transaction together, after its COMMIT
//     record is durable in the WAL (docs/persistence.md §5.4). A graph from
//     lpg.New runs the same engine without fsync, so its commits survive no
//     crash.
//   - Rollback is honoured in full: the storage transaction's writes are undone
//     through its undo records, so neither a reader nor a later recovery
//     observes them.
//
// # What serialises an explicit transaction: NOTHING
//
// No lock is held for the transaction's lifetime (rmp #2305, rmp #2306). What an
// open transaction holds is its storage transaction: its snapshot, its
// unpublished writes and, from its first writing statement, one slot of the store's
// write admission (docs/persistence.md §5.2), which bounds concurrent writers and makes
// a writer past the bound wait, and fail only when no write transaction ends. Each
// statement takes the engine's schema gate ([Engine.schemaGate]) weakly for its own
// duration, after the admission slot, and releases it before returning, so between
// statements — across every client round-trip — no lock is held.
//
// An ABANDONED transaction therefore blocks no reader, and at first no writer of other
// objects; a writer that collides with one of its uncommitted writes is refused. But
// the history its snapshot needs cannot be purged and it keeps its admission slot, so
// one that stays open stops every write in the end (docs/persistence.md §5.5, §12).
// [server.Options.MaxTxIdleTime] reclaims it.
//
// Schema changes take the same gate strongly ([Engine.lockSchemaForDDL]) for the
// engine's catalogue change only. The store creates and validates the index or
// constraint itself (`paged.Graph.CreateIndex`, `paged.Graph.CreateConstraint`)
// before the gate is taken; the strong hold then excludes every statement while
// the catalogue changes, so no statement's plan and writes straddle a catalogue
// change.
//
// # Atomicity and rollback
//
// Every Exec runs on ONE storage transaction of the paged engine (`paged.Tx`),
// opened by the handle and shared by all of its statements; each in-place write
// appends an undo record holding the previous version. Rollback aborts that
// transaction: the engine's undo rollback pool undoes its writes through those
// records, and none of them ever becomes visible. Commit checks the constraints
// and commits the storage transaction, which publishes all of its writes
// together (docs/persistence.md §5.4).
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
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/storeerr"
)

// ErrTxFinished is returned by [ExplicitTx.Exec], [ExplicitTx.Commit], and
// [ExplicitTx.Rollback] when the transaction has already been committed or
// rolled back. The handle holds no resources after it finishes — its storage
// transaction has ended and its snapshot is released — so a stale call is
// rejected rather than acting on a released transaction. Matchable with
// [errors.Is].
var ErrTxFinished = errors.New("cypher: explicit transaction already finished")

// ErrEngineFailStopped is returned by every operation of an [Engine] whose
// secondary-index state has become undefined: a commit-time index delivery was
// cut short by a panic (see [index.ErrIndexStateUndefined], which the returned
// error also wraps). The engine refuses every later query, transaction and
// commit rather than answer from, or write into, indexes that may be wrong —
// the module's fail-stop contract. [ExplicitTx.Rollback] is still accepted, so
// an open transaction can release what it holds. Matchable with [errors.Is].
//
// The state is entered only through [index.Manager.MarkUndefined], which no
// code path in the module calls, so no operation currently returns this error.
var ErrEngineFailStopped = errors.New("cypher: engine fail-stopped")

// failStopped returns nil while the engine is usable and an error wrapping
// [ErrEngineFailStopped] once its index state is undefined. One atomic load.
func (e *Engine) failStopped() error {
	if err := e.idxMgr.Undefined(); err != nil {
		return fmt.Errorf("%w: %w", ErrEngineFailStopped, err)
	}
	return nil
}

// refuseClosed returns an error matching [lpg.ErrClosed] once the store of the
// engine's graph began to close, and nil before. One atomic load while it is open.
// A store that stopped first is reported too ([lpg.ErrStoreUnavailable]).
func (e *Engine) refuseClosed() error {
	pg := pagedGraphOf(e.g)
	if pg == nil || !pg.Components().Closing() {
		return nil
	}
	err := pg.ReadData(context.Background(), nil, func(paged.BackendReader[string]) error { return nil })
	return fmt.Errorf("cypher: %w", err)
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

// The errors of a write tell what became of it (rmp #4147). The error of an autocommit statement
// ([Engine.RunInTx] and what leads to it) or of [ExplicitTx.Commit] that matches neither of the two
// stands for a transaction of which nothing is stored: it can be repeated.
// [InTransactionsError] says for itself how many batches stay.
var (
	// ErrCommitted is wrapped by an error met after the commit: the writes are stored, and whoever
	// repeats them writes them twice.
	ErrCommitted = lpg.ErrCommitted
	// ErrCommitUnknown is wrapped by the error of a commit that the log did not confirm: the store has
	// stopped, and only its next open finds out whether the writes are stored. Look for them before
	// you repeat them.
	ErrCommitUnknown = lpg.ErrCommitUnknown
)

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
// [Engine.BeginReadTx]. A read-only transaction opens no storage transaction,
// so a write has no transaction to record into; it is rejected BEFORE any
// execution so no state change can occur. Matchable with
// [errors.Is].
var ErrWriteInReadOnlyTx = errors.New("cypher: write or DDL statement not allowed in a read-only transaction")

// ErrStatementPipeline wraps a runtime pipeline error from [ExplicitTx.Exec].
// It signals that the query was compiled and ran but the execution pipeline
// failed (e.g. a constraint
// violation, a type error mid-pipeline, a validation error). The statement's
// partial writes remain in the handle's storage transaction, and the
// transaction is poisoned: the caller (or the Bolt server layer) rolls it
// back, or [ExplicitTx.Commit] rolls it back and returns [ErrTxPoisoned].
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
// concurrency contract. In brief: writes accumulate in one storage transaction
// and become visible together on Commit or unwind together on Rollback; the
// handle holds NO LOCK across its lifetime — each statement takes the engine's
// schema gate weakly for its own duration and nothing is held between
// statements (rmp #2305), and the engine's
// former writer serialisation (Engine.writeMu) no longer exists at all (rmp #2306).
// Write-write isolation therefore comes from per-object conflict detection against
// this transaction's snapshot (rmp #2300), not from exclusion. A concurrent reader
// takes no lock and observes snapshot isolation against the state before this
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
	// and no statement runs unbounded.
	ctx context.Context //nolint:containedctx // the connection context bounding every statement on this handle, as the four lines of comment above specify; it is supplied to BeginTx and never outlives the handle

	// began is when a transaction that writes was opened, for X.transaction() (rmp #4274). That of a
	// read-only one is in view.
	began time.Time

	// finished is set by Commit/Rollback (and by a panic during Exec) so a second
	// finishing call, or any later Exec, is rejected with [ErrTxFinished] and the
	// storage transaction is never ended twice.
	finished bool

	// failed is set when an Exec call returns an [ErrStatementPipeline] error.
	// A poisoned transaction cannot be committed: Commit rolls it back and
	// returns [ErrTxPoisoned] (task 3557).
	failed bool

	// poisonRolledBack is set when Commit rolled a poisoned transaction back:
	// the Rollback a caller may still issue is then a no-op returning nil.
	poisonRolledBack bool

	// readOnly is true when the handle was opened by [Engine.BeginReadTx]. A
	// read-only transaction opens no storage transaction (paged is nil) and
	// takes no lock. Each [ExplicitTx.Exec]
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

// BeginTx opens an explicit, multi-statement transaction bound to ctx: one
// storage transaction of the paged engine (`paged.Graph.Begin`). It takes no
// lock of any kind; concurrency control is MVCC alone. The caller MUST finish the returned handle with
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
// ctx is also passed to the opening of the storage transaction and, for a
// handle opened through a session, to the wait for the session's frontier; on
// an error no handle is returned.
//
// If ctx is already cancelled or its deadline has elapsed, BeginTx returns
// promptly without opening anything, with an error wrapping the context error
// (matchable via [errors.Is] against [context.Canceled] /
// [context.DeadlineExceeded]).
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
	start := cmetrics.Time("cypher.BeginTx")
	tx, err := e.openTx(ctx, sess)
	told := false
	defer func() {
		// The backend panicked or ended the goroutine: nobody gets the handle, and an open
		// transaction would hold Close up (rmp #4147).
		if !told && tx != nil {
			_ = tx.Rollback()
		}
	}()
	if tx != nil {
		cmetrics.IncCounter("cypher.BeginTx.opened", 1)
	}
	start.Stop()
	told = true
	return tx, err
}

// openTx is [Engine.beginTxSession] without the metrics of an open transaction.
func (e *Engine) openTx(ctx context.Context, sess *lpg.Session[string, float64]) (*ExplicitTx, error) {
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
	tx, err := e.beginPagedTx(ctx, pg, sess)
	return tx, storeerr.Map(err)
}

// BeginReadTx opens a read-only explicit transaction bound to ctx. Unlike
// [Engine.BeginTx], it opens NO storage transaction and takes no lock: a
// read-only transaction has no durability obligation and never serialises behind, or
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
//     otherwise run with no storage transaction; and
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
// transaction pins version memory until it is torn down, or until undo retention
// revokes it: its statements then fail with [mvcc.ErrSnapshotTooOld].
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
	start := cmetrics.Time("cypher.BeginReadTx")
	tx, err := e.openReadTx(ctx, sess)
	told := false
	defer func() {
		if !told && tx != nil { // as in beginTxSession
			tx.release()
		}
	}()
	start.Stop()
	told = true
	return tx, err
}

// openReadTx is [Engine.beginReadTxSession] without its latency.
func (e *Engine) openReadTx(ctx context.Context, sess *lpg.Session[string, float64]) (*ExplicitTx, error) {
	if err := checkContext(ctx); err != nil {
		cmetrics.IncCounter("cypher.BeginReadTx.errors", 1)
		return nil, err
	}
	if err := e.refuseClosed(); err != nil {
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
		view: &pinnedView{began: time.Now(), snap: beginReadFor(ctx, e, sess)},
		// paged stays nil: a read-only handle opens no storage transaction.
	}, nil
}

// Exec runs one statement inside the open transaction and returns a materialised
// [Result]. The statement's writes go into the handle's storage transaction
// and accumulate there; they are NOT made visible or durable here — that happens once,
// at [ExplicitTx.Commit]. Closing the returned Result releases only its own
// iterator state; it never commits or rolls the transaction back.
//
// A DDL statement (CREATE/DROP INDEX or CONSTRAINT) is rejected: schema changes
// are not transactional in this engine and must be issued outside an explicit
// transaction (autocommit). A read-only statement is permitted and simply
// observes the transaction's current state.
//
// A statement that raises a runtime error is returned directly as the error
// return of Exec. The per-statement writes remain in the storage transaction,
// so the caller (the Bolt session) can roll the whole transaction back via
// [ExplicitTx.Rollback] after inspecting the error. A statement that panics is
// converted to an error wrapping
// [ErrInternalPanic]; the storage transaction is rolled back and the handle is
// marked finished (a subsequent Rollback then returns [ErrTxFinished]).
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
	// (no storage transaction backs this handle), and route every
	// permitted read through the engine's concurrent read path at the
	// transaction's ONE pinned snapshot (rmp #2307) — snapshot isolation for
	// the whole transaction, not per statement. This path never touches a
	// storage transaction.
	if tx.readOnly {
		if err := checkContext(tx.ctx); err != nil {
			return nil, err
		}
		// SHOW CONSTRAINTS / SHOW INDEXES are classified as DDL for dispatch but
		// are pure reads (schema introspection): permit them on a read-only
		// transaction. Every schema-WRITING DDL statement (CREATE/DROP
		// INDEX|CONSTRAINT) stays rejected, since it would run with no storage
		// transaction. SHOW then routes through Run, which
		// dispatches it to the read-only runShow* handler.
		if ir.IsDDL(query) && !ir.IsShow(query) {
			return nil, ErrWriteInReadOnlyTx
		}
		// The words of the text only say that it may write: the plan decides. A read
		// may use one as a name (MATCH (n) RETURN n.set), and an EXPLAIN of a write
		// executes nothing (rmp #4161). What is not refused here runRead refuses, from
		// the plan too: it has no storage transaction to write with.
		if queryWritesGraph(query) {
			entry, _, err := tx.eng.parseAndAnalyseContext(tx.ctx, query)
			if err != nil {
				return nil, err
			}
			// CALL { … } IN TRANSACTIONS is refused with the error its clause earns,
			// not the read-only one (rmp #3201).
			if entry.inTx != nil {
				return nil, ErrInTransactionsNotAutocommit
			}
			if entry.containsWrite && entry.planMode != parser.PlanModeExplain {
				return nil, ErrWriteInReadOnlyTx
			}
		}
		// At the TRANSACTION's instant, not a fresh one (rmp #2307). Passing
		// tx.view is the whole difference between snapshot isolation and
		// read-committed here: runRead executes at that snapshot and, because
		// the handle owns it, does not release it when the statement ends.
		return tx.eng.runRead(tx.ctx, query, params, tx.view)
	}
	// A panic anywhere in the statement is converted to ErrInternalPanic by this
	// boundary. Registered before the work below so it observes a panic raised in
	// build or drain. On a panic recoverExecPanic rolls
	// back the storage transaction, marks the handle finished so it cannot be
	// used or double-released, and sets err.
	defer tx.recoverExecPanic(&res, &err)
	if err := checkContext(tx.ctx); err != nil {
		return nil, err
	}
	// SHOW CONSTRAINTS / SHOW INDEXES are pure reads (schema introspection), so
	// they are permitted inside an explicit transaction. They read the current
	// committed schema — schema-writing DDL cannot run inside a transaction, so
	// the committed schema is exactly what this transaction observes — via the
	// engine's concurrent read path (its own snapshot); they do not touch this
	// transaction's storage transaction.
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

	queryReg := newClockRegistry(tx.eng.reg, startOf().in(tx.began))

	entry, autoParams, err := tx.eng.parseAndAnalyseContext(tx.ctx, query)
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
	// and before the statement takes the schema gate, so an EXPLAIN inside an
	// open write transaction still executes nothing.
	//
	// An EXPLAIN plans on a read snapshot of its own, as [Engine.Explain] does.
	// A PROFILE returns the rows of its statement, so it runs inside THIS transaction,
	// exactly as the statement without the prefix, with the measuring wrapper installed
	// by the write builder (rmp #2790). A reading one ran on a snapshot of its own and
	// did not see what the transaction had written (rmp #4047).
	var prof *exec.Profiler
	switch entry.planMode {
	case parser.PlanModeNone:
	case parser.PlanModeProfile:
		prof = exec.NewProfiler()
	default:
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
	// Read-only transaction: teardown only. No storage transaction was opened,
	// so there is nothing to make durable; release() returns the snapshot and
	// marks the handle finished. A second call is ErrTxFinished.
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
		return storeerr.Map(tx.commitPaged())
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
	// Read-only transaction: teardown only (see Commit). It opened no storage
	// transaction and holds no barrier, so there is nothing to unwind: this
	// just finishes the handle. A second call is ErrTxFinished.
	if tx.readOnly {
		tx.release()
		cmetrics.IncCounter("cypher.ExplicitTx.rolledBack", 1)
		return nil
	}
	// The paged engine aborts its storage transaction (task 3450).
	if tx.paged != nil {
		return storeerr.Map(tx.rollbackPaged())
	}
	return errNotPagedEngine
}

// recoverExecPanic is the deferred recover boundary for [ExplicitTx.Exec]. On
// a panic it marks the handle finished (so a subsequent Rollback returns
// [ErrTxFinished]), rolls back the storage transaction through its undo
// records, and converts the panic to an error wrapping [ErrInternalPanic].
//
// errp must be a pointer: the deferred recover writes through Exec's named error
// return on Exec's stack frame, so this is structurally required, not the style
// choice gocritic's ptrToRefParam assumes.
//
//nolint:gocritic // ptrToRefParam: errp must be the caller's named-return pointer
func (tx *ExplicitTx) recoverExecPanic(resp **Result, errp *error) {
	r := recover()
	// Every return of Exec has a Result or an error. Without both, code of the host ended the
	// goroutine (runtime.Goexit), and perhaps nobody is left to end the transaction (rmp #4147).
	if r != nil || *resp == nil && *errp == nil {
		// The storage transaction is aborted and the handle finished, so a
		// later Rollback is ErrTxFinished (task 3450).
		if tx.paged != nil && !tx.finished {
			tx.finished = true
			_ = tx.paged.tx.Rollback(context.WithoutCancel(tx.ctx)) // converting the panic; nothing further is actionable
		}
	}
	if r != nil {
		convertQueryPanic(r, errp, "cypher.ExplicitTx.Exec", "cypher.ExplicitTx.Exec.panics")
	}
	*errp = storeerr.Map(*errp) // a closed or stopped store, as in recoverQueryPanic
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
