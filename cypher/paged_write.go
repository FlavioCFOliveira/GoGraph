package cypher

// paged_write.go — statement execution and transaction finalisation of the
// Cypher write surface on the paged engine (sprint 382 task 3450).
//
// # Transactions
//
// An autocommit statement runs inside [paged.Graph.Update]: the attempt is
// built, executed, materialised and checked inside the storage transaction,
// which Update commits when the attempt succeeds and rolls back otherwise.
// When the attempt was refused by a writer it may wait out
// (first-updater-wins, a UNIQUE insert decided by an in-flight transaction),
// Update waits for that writer and runs the attempt again on a fresh
// snapshot (task 3426's write loop); each attempt is a fresh adapter, so an
// abandoned attempt reports and counts nothing.
//
// An explicit transaction ([ExplicitTx]) holds one [paged.Tx] from BeginTx to
// Commit or Rollback; every statement starts a new write sequence
// ([paged.Tx.NextStatement]) so it sees the statements before it. A failed
// statement poisons the transaction ([ErrTxPoisoned]): it can only end in a
// storage-level abort — Rollback, or Commit, which rolls it back (task 3557) —
// so no statement savepoint is needed.
//
// No path here keeps a cypher-level undo log or uses the index buffer:
// the storage transaction's abort undoes every write, its UNIQUE entries
// included.
//
// # Sessions
//
// A statement or explicit transaction run through a caller's [lpg.Session]
// waits, before its storage transaction takes its snapshot, for the frontier
// to reach the session's floor ([lpg.Session.Await], which waits on
// [paged.Graph.AwaitVisible]), and records its commit timestamp on the
// session once it commits ([paged.Tx.CommitTS], [lpg.Session.Observe]), so
// read-your-own-writes holds across a session's statements under concurrent
// writers.
//
// # Constraints
//
// UNIQUE is enforced at the write by paged.Tx's index maintenance
// (graph/lpg/paged indexmaint.go: index.Constraints.InsertUnique after the
// record write), whose errors [pagedMutatorAdapter] renders; NOT NULL's null
// write is refused at the write by the adapter (CheckSet). At
// commit, every entity the transaction wrote is checked in its final state
// (CheckEntity: NOT NULL and PROPERTY TYPE — the in-memory engine checks both
// on the final state at commit too, cypher/constraint_check.go), and a UNIQUE constraint added
// since the transaction started is applied to the entities it wrote, because
// the constraint's validation could not see them (the in-memory engine's
// straddle validation). Violations are rendered by
// [exec.FromPagedConstraintError].

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/admitseam"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	pagedindex "github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// errPagedDryBatch ends the build-only batch of a CALL { … } IN TRANSACTIONS
// statement whose outer query produced no row: its transaction is rolled back,
// never committed (rmp #3201).
var errPagedDryBatch = errors.New("cypher: build-only batch")

// pagedExplicit is the paged-engine state of an [ExplicitTx]: its storage
// transaction and the state its statements share. It is owned by the handle
// and, like the handle, not safe for concurrent use.
type pagedExplicit struct {
	pg *paged.Graph[string, float64]
	tx *paged.Tx[string, float64]
	st pagedTxState
}

// execPagedStatement builds the physical plan of one writing statement against
// adapter a — its operators reading through a's statement seam, its writes
// going through a — runs it to a materialised [Result] and returns it with the
// statement's hint notifications. The Result carries no transaction authority:
// closing it neither commits nor rolls back. A build error is returned as
// buildErr with no Result; a pipeline error stays on the Result (its Err) and
// is classified by [pagedMutatorAdapter.statementErr].
//
// The operators are closed here, before the caller decides between commit and
// rollback, so that an error of a Close is an error of the statement (rmp #3927).
func (e *Engine) execPagedStatement(
	ctx context.Context,
	a *pagedMutatorAdapter,
	plan ir.LogicalPlan,
	queryReg expr.FunctionRegistry,
	params map[string]expr.Value,
	prof *exec.Profiler,
	hints *hintState,
	deleteNodeVars map[string]struct{},
	inTx *inTxBuild,
	maxRows, maxBytes int64,
) (r *Result, notes []Notification, buildErr error) {
	// The statement's view: the transaction's snapshot and statement cid,
	// through the adapter's seam (lpg.ReadView.Paged returns it), so every
	// paged operator and materialiser of the build reads what this
	// transaction sees.
	snap := lpg.NewBackendSnapshot(a.tx.StartTS(), a.tx.TxID(), nil)
	wv := e.g.ReadAtBackendView(snap, &a.src)
	queryReg = pagedStatementRegistry(queryReg, wv)
	walker, labelSrc := a.buildScratch.bind(wv)
	var evals writeEvalScaffold
	ctx = endAtReadFailure(ctx, &a.src, &evals.readCtx)
	evals.init(ctx, e, wv, walker, labelSrc, queryReg)
	// The constraint registry is nil: the paged store enforces its own
	// constraints through the adapter, and the in-memory registry describes
	// the in-memory engine's indexes. The index manager stays the planner's
	// catalogue; no write enqueues into it (the commit fan-out maintains the
	// paged indexes, task 3444).
	if inTx != nil {
		// The batch's rows were read before the batches that ran since (rmp #3878),
		// and may hold nodes that read through the outer query's view (rmp #4072).
		a.src.first = inTx.first
		if inTx.first != nil {
			if herr := inTx.first.life.checkHandover(); herr != nil {
				return NewErrResult(fmt.Errorf("cypher: %w", herr)), nil, nil
			}
		}
		var rowsMem memtrack.Local
		rowsMem.Bind(memtrack.FromContext(ctx))
		defer rowsMem.Close()
		fresh, ferr := freshRows(ctx, inTx.rows, &a.src, e.maxResultBytes, &rowsMem)
		if ferr != nil {
			return NewErrResult(ferr), nil, nil
		}
		outer := inTx.rows
		inTx.rows = fresh
		defer func() { inTx.rows = outer }()
	}
	op, cols, berr := buildPlanWithMutatorFull(plan, walker, labelSrc, queryReg, params, a, nil, e.idxMgr, e.maxCollectItems,
		e.procReg,
		planGates{rangeSeek: e.rangeSeekEnabled, prefixSeek: e.prefixSeekEnabled,
			minLabelScan: e.minLabelScanEnabled, bitmapIntersect: e.bitmapIntersectEnabled,
			hashJoin: e.hashJoinEnabled, indexSeek: e.indexSeekEnabled,
			trustIndexSnapshot: e.trustIndexSnapshotForTest,
			countMinLabelScan:  e.countMemoHitsForTest,
			hints:              hints,
			deleteNodeVars:     deleteNodeVars,
			inTx:               inTx,
			memStmt:            memtrack.FromContext(ctx)},
		&evals, prof)
	if berr == nil && hints != nil {
		if notes, berr = hints.outcome(e.hintsError); berr != nil {
			_ = op.Close() // the hint error is the statement's error
		}
	}
	if berr != nil {
		return nil, nil, berr
	}
	r = e.runMaterialised(ctx, op, cols, maxRows, maxBytes, memtrack.FromContext(ctx), newFreshReader(a))
	r.counters = a.counters
	attachWriteProfile(r, op, prof)
	if cerr := r.rs.Close(); cerr != nil && r.Err() == nil {
		r.matErr = cerr
	}
	return r, notes, nil
}

// statementErr returns why the statement that produced r failed, or nil. A
// conflict that doomed the transaction is reported first: the transaction's
// view is a state that will never commit, it is the retriable answer, and it
// is what [paged.Graph.Update] waits on. Then the Result's own error (a
// truncating resource guard or the pipeline's error), which gives way to a read
// failure of the statement's view or of the transaction when it is another error;
// a failure recorded by a method that could not return one; and that read failure.
func (a *pagedMutatorAdapter) statementErr(r *Result) error {
	if d := a.tx.Doomed(); d != nil {
		if r != nil {
			if rerr := r.Err(); rerr != nil && errors.Is(rerr, d) {
				return rerr
			}
		}
		return d
	}
	readErr := a.readFailure()
	if r != nil {
		// The Result's error: a tripped resource guard, the pipeline's error
		// (row or columnar drain).
		if rerr := r.Err(); rerr != nil {
			if readErr != nil && !errors.Is(rerr, readErr) {
				// The pipeline failed on what a failed read left behind, such as a
				// node that stayed an id: the read is the cause (rmp #4010).
				return fmt.Errorf("cypher: %w", readErr)
			}
			return rerr
		}
	}
	if a.werr != nil {
		return a.werr
	}
	return readErr
}

// readFailure returns the first read failure recorded on the statement's view or on its
// transaction, or nil.
func (a *pagedMutatorAdapter) readFailure() error {
	if err := a.src.Err(); err != nil {
		return err
	}
	return a.tx.ReadFailure()
}

// pagedCheckTxnOps refuses the commit of a transaction that wrote more ops
// than the store's per-transaction cap maxOps (0: none), with an error
// wrapping [txn.ErrTransactionTooLarge], as the store refuses an over-cap
// buffer at its own commit (rmp #3532, FINDING 5769). The caller rolls the
// transaction back.
func pagedCheckTxnOps(st *pagedTxState, maxOps int) error {
	if maxOps > 0 && st.ops > maxOps {
		cmetrics.IncCounter("store.txn.appendOnly.txnTooLarge", 1)
		return fmt.Errorf("%w: %d ops > cap %d", txn.ErrTransactionTooLarge, st.ops, maxOps)
	}
	return nil
}

// pagedCommitChecks validates the final state of what transaction tx wrote,
// before it commits: a UNIQUE constraint added since the transaction started
// is applied to the entities it wrote, then every NOT NULL and PROPERTY TYPE
// constraint is checked on them ([pagedindex.Constraints.CheckEntity]). It
// returns the first violation, rendered as the engine's constraint error.
func pagedCommitChecks(ctx context.Context, pg *paged.Graph[string, float64], tx *paged.Tx[string, float64], st *pagedTxState) error {
	c := pg.Constraints()
	if !c.Any() {
		return nil
	}
	slices.Sort(st.nodes)
	st.nodes = slices.Compact(st.nodes)
	slices.Sort(st.rels)
	st.rels = slices.Compact(st.rels)
	names := pagedConstraintNames{ts: pg.Tokens()}
	s := tx.Snapshot()
	k := pg.Kernel()
	if c.Generation() != st.conGen {
		var lbl []uint32
		for _, con := range c.Since(st.conGen, nil) {
			if con.Kind != pagedindex.ConstraintUnique {
				continue
			}
			ids := st.nodes
			if con.Entity == pagedindex.EntityRel {
				ids = st.rels
			}
			for _, id := range ids {
				carries, err := pagedCarries(ctx, pg, s, con, id, &lbl)
				if err != nil {
					return err
				}
				if !carries {
					continue
				}
				v, has, err := pagedEntityProp(ctx, k, s, con.Entity, id, con.PropKey)
				if err != nil {
					return err
				}
				if !has {
					continue
				}
				if err := pagedInsertUnique(ctx, tx, con, v, id, names); err != nil {
					return err
				}
			}
		}
	}
	if !c.AnyChecked() {
		return nil
	}
	for _, id := range st.nodes {
		if err := c.CheckEntity(ctx, pagedindex.EntityNode, id, s); err != nil {
			return exec.FromPagedConstraintError(err, names)
		}
	}
	for _, id := range st.rels {
		if err := c.CheckEntity(ctx, pagedindex.EntityRel, id, s); err != nil {
			return exec.FromPagedConstraintError(err, names)
		}
	}
	return nil
}

// pagedCarries reports whether entity id carries the token of constraint con
// at s: the label of a node constraint, the type of a relationship one.
func pagedCarries(ctx context.Context, pg *paged.Graph[string, float64], s mvcc.Snapshot, con *pagedindex.Constraint, id uint64, scratch *[]uint32) (bool, error) {
	if con.Entity == pagedindex.EntityRel {
		_, _, t, ok, err := pagedRelInfo(ctx, pg.Kernel(), s, id)
		return ok && t == con.Token, err
	}
	toks, ok, err := pagedNodeLabelTokens(ctx, pg.Kernel(), s, id, (*scratch)[:0])
	*scratch = toks
	return ok && slices.Contains(toks, con.Token), err
}

// pagedAttempt is the outcome of the last attempt of an autocommit statement
// run through [paged.Graph.Update].
type pagedAttempt struct {
	r        *Result
	notes    []Notification
	buildErr error
	pipeErr  error
	counters *exec.QueryCounters
	// readFailed reports that a read of the statement failed: its rows may hold a
	// stand-in for what was not read.
	readFailed bool
}

// discard closes the attempt's Result, if any, and forgets the attempt.
func (at *pagedAttempt) discard() {
	if at.r != nil {
		_ = at.r.Close() // a discarded attempt's Result: its error is the attempt's
	}
	*at = pagedAttempt{}
}

// runPagedAttempts runs one autocommit statement on pg through
// [paged.Graph.Update] and returns the last attempt and Update's error. run
// builds and executes the statement on the attempt's adapter; it returns the
// statement's Result and notifications, or a build error. A panic in an
// attempt is converted to [ErrInternalPanic], which rolls the attempt back. Each
// attempt holds the schema gate weakly from its physical build to its commit
// checks. The caller must not hold the gate.
func (e *Engine) runPagedAttempts(
	ctx context.Context,
	pg *paged.Graph[string, float64],
	sess *lpg.Session[string, float64],
	stmtNow time.Time,
	entrypoint string,
	run func(a *pagedMutatorAdapter, queryReg expr.FunctionRegistry) (*Result, []Notification, error),
	before func() error,
) (*pagedAttempt, error) {
	at := &pagedAttempt{}
	// Read-your-own-writes: the first attempt's snapshot is taken after the
	// session's own commits are visible; a re-run's snapshot is newer still.
	if sess != nil {
		if err := sess.Await(ctx); err != nil {
			return at, err
		}
	}
	observed := false
	if sess != nil {
		defer func() {
			if !observed { // UpdateTS panicked; its commit may have published (D653)
				sess.Observe(pg.Components().Clock.Allocated())
			}
		}()
	}
	ts, err := pg.UpdateTS(ctx, func(tx *paged.Tx[string, float64]) (ferr error) {
		at.discard()
		defer func() {
			if p := recover(); p != nil {
				convertQueryPanic(p, &ferr, entrypoint, entrypoint+".panics")
			}
		}()
		// The shared schema hold (rmp #2306): no DDL lands between this
		// attempt's physical plan and its writes. It is taken here, once
		// Update has given the attempt its write-admission slot, and never
		// around Update, which waits for one ([Engine.schemaGate], rmp #4011).
		schemaTok, gerr := e.schemaGate.WeakLockCtxAuto(ctx)
		if gerr != nil {
			return fmt.Errorf("cypher: acquire schema gate: %w", gerr)
		}
		defer e.schemaGate.WeakUnlock(schemaTok)
		a := newPagedMutator(ctx, e, pg, tx, nil)
		queryReg := a.nowReg.bind(e.reg, stmtNow)
		r, notes, berr := run(a, queryReg)
		if berr != nil {
			at.buildErr = berr
			return berr
		}
		at.r, at.notes = r, notes
		if serr := a.statementErr(r); serr != nil {
			at.pipeErr = serr
			at.readFailed = a.readFailure() != nil
			return serr
		}
		if before != nil {
			if derr := before(); derr != nil {
				at.pipeErr = derr
				return derr
			}
		}
		if cerr := pagedCheckTxnOps(a.st, e.maxTxnOps); cerr != nil {
			return cerr
		}
		// From here the attempt runs no statement code (D651).
		if cerr := tx.MarkCommitting(); cerr != nil {
			return cerr
		}
		if cerr := pagedCommitChecks(ctx, pg, tx, a.st); cerr != nil {
			return cerr
		}
		at.counters = a.counters
		return nil
	})
	if sess != nil {
		// A published commit is recorded even when an error follows it.
		sess.Observe(ts)
	}
	observed = true
	return at, err
}

// runInTxPaged is [Engine.runInTxAttempt] on the paged engine: the statement
// in one storage transaction, committed by [paged.Graph.Update] or rolled
// back with its error. A statement whose pipeline failed is returned as a
// Result carrying the error, as on the in-memory engine; a build error, a
// failed read, a commit-time violation and a storage failure are returned as
// the error.
// sess is the caller's session, or nil.
func (e *Engine) runInTxPaged(ctx context.Context, pg *paged.Graph[string, float64], sess *lpg.Session[string, float64], entry *planCacheEntry, params map[string]expr.Value, prof *exec.Profiler, stmtNow time.Time) (*Result, error) {
	at, err := e.runPagedAttempts(ctx, pg, sess, stmtNow, "cypher.RunInTx",
		func(a *pagedMutatorAdapter, queryReg expr.FunctionRegistry) (*Result, []Notification, error) {
			return e.execPagedStatement(ctx, a, entry.plan, queryReg, params, prof,
				newHintState(entry.hints, entry.hintJoins), entry.deleteNodeVars, nil, e.maxResultRows, e.maxResultBytes)
		}, nil)
	if err != nil {
		if at.buildErr != nil && errors.Is(err, at.buildErr) {
			at.discard()
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return nil, fmt.Errorf("cypher: acquire write bracket: %w", err)
			}
			return nil, fmt.Errorf("cypher: build plan: %w", err)
		}
		if at.r != nil && at.pipeErr != nil && !at.readFailed && errors.Is(err, at.pipeErr) && at.r.Err() == at.pipeErr { //nolint:errorlint // identity: the Result must report this very error, not one that wraps it
			// The statement's own error or a tripped result cap, reported
			// through its Result; the transaction is already rolled back, so
			// the Result reports no write effect (rmp #2823). Not after a failed
			// read: the last rows may hold a stand-in for what was not read, so
			// none is handed out (rmp #4065).
			at.r.counters = nil
			return at.r, nil
		}
		at.discard()
		if errors.Is(err, ErrSerializationConflict) {
			cmetrics.IncCounter("cypher.RunInTx.serializationConflicts", 1)
		}
		return nil, err
	}
	r := at.r
	if len(at.notes) > 0 {
		r.notifications = at.notes
	}
	if entry.planMode == parser.PlanModeProfile {
		r.notifications = withHintNotes(entry.notifications, r.notifications)
	}
	return r, nil
}

// runInTxBatchPaged is [Engine.runInTxBatch] on the paged engine: one batch of
// a CALL { … } IN TRANSACTIONS statement as its own storage transaction, under
// the statement's session lsess (each batch sees the batches before it).
func (e *Engine) runInTxBatchPaged(ctx context.Context, pg *paged.Graph[string, float64], lsess *lpg.Session[string, float64], cs *ir.CallSubquery, st *inTxBuild, params map[string]expr.Value, stmtNow time.Time) ([]exec.Row, *exec.QueryCounters, error) {
	var dry func() error
	if st.dry {
		dry = func() error { return errPagedDryBatch }
	}
	// Another transaction can delete a node of the rows between two batches,
	// whatever the statement itself does (rmp #4074).
	deleteVars := nodeVarsOf(cs)
	if h := e.inTxBatchOpensHookForTest; h != nil {
		h()
	}
	at, err := e.runPagedAttempts(ctx, pg, lsess, stmtNow, "cypher.RunInTx",
		func(a *pagedMutatorAdapter, queryReg expr.FunctionRegistry) (*Result, []Notification, error) {
			return e.execPagedStatement(ctx, a, cs, queryReg, params, nil, nil, deleteVars, st, st.maxRows, st.maxBytes)
		}, dry)
	defer at.discard()
	switch {
	case err == nil:
	case errors.Is(err, errPagedDryBatch) && at.r != nil:
		// Rolled back by design; the batch only recorded its output layout.
	case at.buildErr != nil && errors.Is(err, at.buildErr):
		return nil, nil, fmt.Errorf("cypher: build plan: %w", err)
	default:
		return nil, nil, err
	}
	r := at.r
	rows := make([]exec.Row, r.matRecords)
	for i := range rows {
		rows[i] = append(exec.Row(nil), r.RowAt(i)...)
	}
	return rows, r.Counters(), nil
}

// beginPagedTx is [Engine.beginTxSession] on the paged engine: an explicit
// storage transaction, refused at once by a writer it would have to wait for
// ([paged.Graph.Begin]). With a session, its snapshot is taken after the
// session's own commits are visible, and its commit is recorded on the
// session ([ExplicitTx.commitPaged]).
func (e *Engine) beginPagedTx(ctx context.Context, pg *paged.Graph[string, float64], sess *lpg.Session[string, float64]) (*ExplicitTx, error) {
	if sess != nil {
		if err := sess.Await(ctx); err != nil {
			cmetrics.IncCounter("cypher.BeginTx.errors", 1)
			return nil, err
		}
	}
	ptx, err := pg.Begin(ctx)
	if err != nil {
		cmetrics.IncCounter("cypher.BeginTx.errors", 1)
		return nil, err
	}
	tx := &ExplicitTx{eng: e, ctx: ctx, sess: sess}
	tx.paged = &pagedExplicit{pg: pg, tx: ptx}
	tx.paged.st.reset(pg.Constraints().Generation())
	cmetrics.IncCounter("cypher.BeginTx.opened", 1)
	return tx, nil
}

// execPaged is the write path of [ExplicitTx.Exec] on the paged engine: the
// statement runs as the next statement of the handle's storage transaction. A
// failed statement poisons the handle (only Rollback is then allowed).
func (tx *ExplicitTx) execPaged(entry *planCacheEntry, queryReg expr.FunctionRegistry, params map[string]expr.Value, prof *exec.Profiler) (*Result, error) {
	e := tx.eng
	memCtx, memSt, err := e.beginStmtMemory(tx.ctx, entry)
	if err != nil {
		return nil, err
	}
	defer endStmtMemory(entry, memSt)
	// The write admission comes before the schema gate ([Engine.schemaGate]).
	if err := admitseam.Admit(memCtx, tx.paged.tx); err != nil {
		return nil, fmt.Errorf("cypher: write admission: %w", err)
	}
	// The shared schema hold of a statement (rmp #2306): no DDL lands between
	// this statement's plan and its writes.
	schemaTok, err := e.schemaGate.WeakLockCtxAuto(memCtx)
	if err != nil {
		return nil, fmt.Errorf("cypher: acquire schema gate: %w", err)
	}
	defer e.schemaGate.WeakUnlock(schemaTok)
	p := tx.paged
	p.tx.NextStatement()
	a := newPagedMutator(memCtx, e, p.pg, p.tx, &p.st)
	r, notes, berr := e.execPagedStatement(memCtx, a, entry.plan, queryReg, params, prof,
		newHintState(entry.hints, entry.hintJoins), entry.deleteNodeVars, nil, e.maxResultRows, e.maxResultBytes)
	if berr != nil {
		return nil, fmt.Errorf("cypher: build plan: %w", berr)
	}
	if serr := a.statementErr(r); serr != nil {
		_ = r.Close() // the statement error is what is returned
		tx.failed = true
		return nil, &ErrStatementPipeline{Err: serr}
	}
	if len(notes) > 0 {
		r.notifications = notes
	}
	if prof != nil {
		r.notifications = withHintNotes(entry.notifications, r.notifications)
	}
	return r, nil
}

// commitPaged is [ExplicitTx.Commit] on the paged engine: the commit-time
// constraint checks, then the storage commit (format §15.4). A violation rolls
// the transaction back and is returned; the handle is finished either way.
func (tx *ExplicitTx) commitPaged() (err error) {
	p := tx.paged
	tx.finished = true
	ctx := context.WithoutCancel(tx.ctx)
	ended := false
	defer func() {
		if r := recover(); r != nil {
			if !ended {
				_ = p.tx.Rollback(ctx) // converting the panic; the transaction must not stay open
			} else if tx.sess != nil {
				// The storage commit panicked and returned no timestamp; it
				// may have published (D653). Every commit allocated so far
				// covers it, so the session keeps read-your-own-writes.
				tx.sess.Observe(p.pg.Components().Clock.Allocated())
			}
			convertQueryPanic(r, &err, "cypher.ExplicitTx.finish", "cypher.ExplicitTx.finish.panics")
		}
	}()
	cerr := pagedCheckTxnOps(&p.st, tx.eng.maxTxnOps)
	if cerr == nil {
		// The client asked to commit: no statement runs any more, so a
		// UNIQUE insert this transaction blocks may wait for it (D651).
		cerr = p.tx.MarkCommitting()
	}
	if cerr == nil {
		cerr = pagedCommitChecks(ctx, p.pg, p.tx, &p.st)
	}
	if cerr != nil {
		ended = true
		if rerr := p.tx.Rollback(ctx); rerr != nil {
			return errors.Join(cerr, rerr)
		}
		return cerr
	}
	ended = true
	ts, cerr := p.tx.CommitTS(ctx)
	if tx.sess != nil {
		// A published commit is recorded even when an error follows it.
		tx.sess.Observe(ts)
	}
	if cerr != nil {
		if errors.Is(cerr, ErrSerializationConflict) {
			cmetrics.IncCounter("cypher.ExplicitTx.serializationConflicts", 1)
		}
		return cerr
	}
	cmetrics.IncCounter("cypher.ExplicitTx.committed", 1)
	return nil
}

// rollbackPaged is [ExplicitTx.Rollback] on the paged engine: the storage
// abort (format §15.5). The handle is finished whatever it returns.
func (tx *ExplicitTx) rollbackPaged() error {
	tx.finished = true
	err := tx.paged.tx.Rollback(context.WithoutCancel(tx.ctx))
	cmetrics.IncCounter("cypher.ExplicitTx.rolledBack", 1)
	if err != nil {
		return fmt.Errorf("cypher: roll back: %w", err)
	}
	return nil
}

// pagedTokenKind is the token kind of a constraint's entity token.
func pagedTokenKind(e pagedindex.Entity) record.TokenKind {
	if e == pagedindex.EntityRel {
		return record.TokenRelType
	}
	return record.TokenLabel
}
