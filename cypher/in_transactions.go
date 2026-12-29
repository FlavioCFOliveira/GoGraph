package cypher

// in_transactions.go — `CALL { … } IN TRANSACTIONS [OF n ROWS]` (rmp #3201).
//
// # What the statement does
//
// The outer query — every clause before the CALL — drives the body over batches
// of n outer rows, and each batch commits in a transaction of its own. A failure
// in batch k rolls batch k back and stops the statement; batches 1..k-1 stay
// committed and durable. The statement as a whole is therefore NOT atomic: that
// is the feature, and it is the semantics Neo4j defines for implicit
// transactions. docs/design-statement-lifecycle.md Part B is the approved design
// and its ACID argument.
//
// # How it runs: three builds at three instants
//
//  1. The OUTER query is built by the read builder at S0, a revocable snapshot
//     taken when the statement starts, and pulled n rows at a time. S0 is
//     validated after each batch's rows are pulled, so every outer row is exact
//     at S0. A batch reads every entity its rows hold again, in its own view
//     ([freshRows]): none of its values reads through the view of the outer query.
//  2. Each BATCH is an ordinary autocommit write — its own storage transaction
//     of the paged engine, committed or rolled back through its undo records
//     ([Engine.runInTxBatch]) — whose plan is the body over the batch's
//     buffered outer rows ([buildInTxBatch]). Batches run through one
//     [lpg.Session], so batch k starts after batch k-1's commit is visible and
//     sees it. Nothing store-level is held between batches.
//  3. The rest of the statement — the clauses after the CALL — is built by the
//     read builder over the rows every batch produced ([buildInTxRows]), at a
//     snapshot taken after the last batch committed. That is what makes an
//     entity the body created, or a property it set, readable after the CALL;
//     at S0 it would not exist yet.
//
// Each batch holds the schema gate weakly from its physical build to its commit
// checks, as every autocommit write does; nothing is held between batches, so a
// DDL statement can take effect between two of them. The gate is not held for the
// whole statement, because each batch waits for a write-admission slot and that
// wait must hold no gate ([Engine.schemaGate], rmp #4011). The outer query and the
// clauses after the CALL are reads and take no gate.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
)

// DefaultInTransactionsBatchSize is the number of outer rows a
// `CALL { … } IN TRANSACTIONS` batch holds when the clause has no OF part, the
// default Neo4j documents for the clause.
const DefaultInTransactionsBatchSize int64 = 1000

// ErrInTransactionsNotAutocommit is returned when a `CALL { … } IN TRANSACTIONS`
// statement reaches an entry point that cannot commit batches of its own:
// [Engine.Run], [Session.Run], and every statement of an explicit transaction
// ([ExplicitTx.Exec]). Such a statement runs only as an autocommit statement:
// [Engine.RunInTx], [Engine.RunAny] or their [Session] forms. Match it with
// [errors.Is]. Nothing is executed or committed when it is returned.
var ErrInTransactionsNotAutocommit = errors.New("cypher: CALL { … } IN TRANSACTIONS can only run as an autocommit statement (RunInTx or RunAny), not through Run or inside an explicit transaction")

// errInTxPlanPrefix refuses EXPLAIN and PROFILE of a batched statement, whose
// plan is built in three parts at three instants.
var errInTxPlanPrefix = errors.New("cypher: EXPLAIN and PROFILE are not supported for CALL { … } IN TRANSACTIONS")

// InTransactionsError reports that a `CALL { … } IN TRANSACTIONS` statement
// stopped before completing. The batch it names was rolled back; the
// CommittedBatches batches before it remain committed and durable, because each
// batch is a transaction of its own. Err is the cause, reachable with
// [errors.Is] and [errors.As].
//
// The value is immutable once returned and safe for concurrent reads.
type InTransactionsError struct {
	// Err is the cause: the batch's own error, a revoked outer snapshot
	// ([mvcc.ErrSnapshotTooOld]), a cancelled context, or a result cap.
	Err error
	// Batch is the 1-based number of the batch that failed, or 0 when the
	// failure lies after the last batch: in the read of the clauses that follow
	// the CALL, or behind the commit of a batch, which then counts as committed.
	// A batch whose Err matches [ErrCommitUnknown] may be committed too.
	Batch int64
	// CommittedBatches is the number of batches committed before the failure.
	CommittedBatches int64
}

// Prefix describes the failure without its cause: the batch it hit and what
// stays committed. It is the text [InTransactionsError.Error] puts before the
// cause, so a caller that must rewrite the cause — the Bolt server, which hides
// internal detail from clients — keeps exactly the engine's wording.
func (e *InTransactionsError) Prefix() string {
	where := "after the last batch"
	if e.Batch > 0 {
		where = "in batch " + strconv.FormatInt(e.Batch, 10) + ", which was rolled back"
		if errors.Is(e.Err, ErrCommitUnknown) {
			where = "in batch " + strconv.FormatInt(e.Batch, 10) + ", of which it is not known whether it is committed"
		}
	}
	return "cypher: CALL { … } IN TRANSACTIONS failed " + where + "; " +
		strconv.FormatInt(e.CommittedBatches, 10) + " earlier batch(es) remain committed"
}

// Error describes the failure, the batch it hit, what stays committed, and the
// cause: [InTransactionsError.Prefix], ": ", then the cause's text.
func (e *InTransactionsError) Error() string {
	return fmt.Sprintf("%s: %v", e.Prefix(), e.Err)
}

// Unwrap returns the cause.
func (e *InTransactionsError) Unwrap() error { return e.Err }

// inTxBuild carries a batched statement's state between the engine and the
// CallSubquery cases of both builders. It is owned by the statement's goroutine.
type inTxBuild struct {
	// hints is the statement's one hint state, shared by its builds so that a
	// hint is judged once, against the whole statement.
	hints *hintState
	// outerPhase marks the build of the outer query (step 1), which records
	// outerSchema and outerFacts instead of building a result root.
	outerPhase bool
	// outerSchema and outerFacts describe the outer rows: their layout and the
	// scope facts the body's build starts from.
	outerSchema map[string]int
	outerFacts  scopeFacts
	// rows is the current batch's outer rows during a batch build, and every
	// row the batches produced during the final read build.
	rows []exec.Row
	// first is the outer query, for what a batch or the final build finds deleted;
	// nil when the statement begins with the CALL.
	first *firstPart
	// dry marks the build-only batch run when the outer query produced no row:
	// it is rolled back, never committed, and only records the output layout.
	dry bool
	// maxRows and maxBytes bound the current batch's output: what the earlier
	// batches left of the statement's result caps. Zero means no cap.
	maxRows, maxBytes int64
	// outSchema, outFacts and outCols describe the rows a batch produces, as the
	// batch build left them; the final read build starts from them.
	outSchema map[string]int
	outFacts  scopeFacts
	outCols   []string
}

// buildInTxOuter builds plan, the outer query of a batched statement, with the
// read builder, and records its row layout and scope facts on bopts.inTx. It
// mirrors what [buildCallSubquery] does with its outer side, without the body.
func buildInTxOuter(plan ir.LogicalPlan, walker nodeWalkerIface, labelSrc labelResolverIface, reg expr.FunctionRegistry, params map[string]expr.Value, idxMgr *index.Manager, procReg *procs.Registry, bopts *buildOpts) (exec.Operator, error) {
	schema := make(map[string]int)
	op, err := buildOperator(plan, walker, labelSrc, reg, params, schema, idxMgr, procReg, make(map[uint32]*exec.Argument), bopts)
	if err != nil {
		return nil, err
	}
	bopts.inTx.outerSchema = copySchema(schema)
	bopts.inTx.outerFacts = bopts.snapshotScopeFacts()
	// Resolve the row binders the outer build made, as the scope boundary of a
	// CALL does before its body is built ([buildOpts.restoreScopeFacts]).
	bopts.flushBindPlans()
	return op, nil
}

// planHasInTransactions reports whether query compiles to a plan with a
// `CALL { … } IN TRANSACTIONS` node. It parses through the plan cache, so it is
// for the rare path that has already seen the word TRANSACTIONS.
func (e *Engine) planHasInTransactions(query string) bool {
	entry, _, err := e.parseAndAnalyse(query)
	return err == nil && entry != nil && entry.inTx != nil
}

// inTxBatchSize evaluates the batch size of cs: its literal, its parameter, or
// [DefaultInTransactionsBatchSize].
func inTxBatchSize(ctx context.Context, cs *ir.CallSubquery, params map[string]expr.Value, reg expr.FunctionRegistry) (int64, error) {
	n := cs.BatchSize
	if cs.BatchSizeExpr != nil {
		v, err := resolveCountExpr(ctx, cs.BatchSizeExpr, params, reg, "CALL { … } IN TRANSACTIONS OF")
		if err != nil {
			return 0, err
		}
		n = v
	} else if n == 0 {
		n = DefaultInTransactionsBatchSize
	}
	if n < 1 {
		return 0, fmt.Errorf("cypher: SyntaxError.InvalidArgumentType: the batch size of CALL { … } IN TRANSACTIONS must be a positive integer, got %d", n)
	}
	return n, nil
}

// runInTransactions runs a `CALL { … } IN TRANSACTIONS` statement; see the file
// comment. It is called by [Engine.runInTxAttempt] once the statement's
// parameters are checked. sess is the caller's session, or nil.
func (e *Engine) runInTransactions(ctx context.Context, sess *lpg.Session[string, float64], entry *planCacheEntry, params map[string]expr.Value, stmtNow time.Time) (res *Result, err error) {
	// committed counts the batches that stay whatever becomes of the statement, and at
	// is the batch it works on, 0 after the last one. A panic outside a batch, in a
	// function of the host for example, must tell the caller both, as every error does: a
	// caller that repeats the statement applies the batches again (rmp #4034). One inside
	// a batch is an error of the batch already ([Engine.runInTxBatchPaged]).
	var (
		committed int64
		at        int64 = 1
	)
	defer func() {
		if r := recover(); r != nil {
			var cause error
			convertQueryPanic(r, &cause, "cypher.RunInTx", "cypher.RunInTx.panics")
			res, err = nil, &InTransactionsError{Batch: at, CommittedBatches: committed, Err: cause}
		}
	}()
	cs := entry.inTx
	n, err := inTxBatchSize(ctx, cs, params, e.reg)
	if err != nil {
		return nil, err
	}
	// The batches commit through one session, so each one starts after the
	// previous one is visible. The caller's own session serves when there is one,
	// which also gives the caller read-your-own-writes on its next statement.
	lsess := sess
	if lsess == nil {
		lsess = e.g.NewSession()
	}
	queryReg := newNowAwareRegistry(e.reg, stmtNow)
	st := &inTxBuild{hints: newHintState(entry.hints, entry.hintJoins), outerSchema: map[string]int{}}
	// A statement that concludes with the CALL has no clause after it: its
	// body is a unit subquery (the parser admits no other), it returns no row,
	// and the batches' rows need not be kept.
	concludes := entry.plan == ir.LogicalPlan(cs)

	// Step 1: the outer query, at S0.
	outerLife := stmtLife{g: e.g, ctx: ctx}
	outerLife.own(beginReadFor(ctx, e, sess))
	defer outerLife.release()
	var outer exec.Operator = exec.NewSingleRowOperator()
	if cs.Outer != nil {
		st.outerPhase = true
		op, _, berr := e.buildReadPhysicalNotes(ctx, entry, cs.Outer, params, queryReg, nil, outerLife.snap, nil, nil, st, false, &outerLife)
		st.outerPhase = false
		if berr != nil {
			return nil, fmt.Errorf("cypher: build plan: %w", berr)
		}
		outer = op
		st.first = &firstPart{life: &outerLife}
	}
	outerClosed := false
	defer closeUnlessEnded(outer, &outerClosed)
	if ierr := outer.Init(outerLife.ctx); ierr != nil {
		return nil, &InTransactionsError{Batch: 1, Err: ierr}
	}

	// Step 2: the batches.
	var (
		out        []exec.Row
		outBytes   int64
		counters   exec.QueryCounters
		pull       exec.Row
		outerDone  bool
		firstBatch = true
	)
	fail := func(batch int64, cause error) error {
		return &InTransactionsError{Batch: batch, CommittedBatches: committed, Err: cause}
	}
	for !outerDone {
		k := committed + 1
		at = k
		batch := make([]exec.Row, 0, min(n, 1024))
		var inBytes int64
		for int64(len(batch)) < n {
			ok, nerr := outer.Next(&pull)
			if nerr != nil {
				if verr := outerLife.viewErr(); verr != nil && !errors.Is(nerr, verr) {
					nerr = verr // the outer query failed on what a failed read left behind
				}
				return nil, fail(k, nerr)
			}
			if !ok {
				outerDone = true
				break
			}
			row := append(exec.Row(nil), pull...)
			if e.maxResultBytes > 0 {
				// The batch's outer rows are bounded by the result byte budget
				// (design decision D10).
				if inBytes += estimateRowSize(row); inBytes > e.maxResultBytes {
					return nil, fail(k, ErrResultBytesExceeded)
				}
			}
			batch = append(batch, row)
		}
		// Every row of this batch was read at S0 before this check: a nil result
		// proves them exact (rmp #3141).
		if serr := outerLife.check(); serr != nil {
			return nil, fail(k, fmt.Errorf("cypher: %w", serr))
		}
		if len(batch) == 0 && (!firstBatch || concludes) {
			break
		}
		if cerr := ctx.Err(); cerr != nil {
			return nil, fail(k, fmt.Errorf("cypher: %w", cerr))
		}
		st.rows, st.dry = batch, len(batch) == 0
		st.maxRows, st.maxBytes = 0, 0
		if e.maxResultRows > 0 {
			if st.maxRows = e.maxResultRows - int64(len(out)); st.maxRows <= 0 {
				return nil, fail(k, ErrResultRowsExceeded)
			}
		}
		if e.maxResultBytes > 0 {
			if st.maxBytes = e.maxResultBytes - outBytes; st.maxBytes <= 0 {
				return nil, fail(k, ErrResultBytesExceeded)
			}
		}
		rows, bc, berr := e.runInTxBatch(ctx, lsess, cs, st, params, stmtNow)
		if errors.Is(berr, ErrCommitted) {
			committed++
			return nil, fail(0, berr)
		}
		if berr != nil {
			return nil, fail(k, berr)
		}
		firstBatch = false
		if st.dry {
			break
		}
		committed++
		if !concludes {
			for _, r := range rows {
				outBytes += estimateRowSize(r)
			}
			out = append(out, rows...)
		}
		if bc != nil {
			counters.Add(bc)
		}
		// Batch k is committed and visible; batch k+1 has not opened. A crash
		// here leaves batches 1..k (crash point 6 of the design).
		crashpoint.Breakpoint("cypher.intx.batch-committed")
		if h := e.inTxBatchCommittedHookForTest; h != nil {
			h(committed)
		}
	}
	at = 0
	outerClosed = true
	if cerr := outer.Close(); cerr != nil {
		return nil, fail(0, cerr)
	}
	// Its snapshot stays open: the clauses after the CALL may ask it for a
	// relationship that is gone since ([firstPart]).

	if concludes {
		hintNotes, herr := st.hints.outcome(e.hintsError)
		if herr != nil {
			return nil, fail(0, herr)
		}
		// Every batch is committed and there is no row: the end of ctx must not turn that into a
		// failure (rmp #4147).
		r := newResultWithLimit(exec.Run(context.WithoutCancel(ctx), exec.NewStaticRows(nil), nil), nil, 0, 0)
		r.notifications = withHintNotes(entry.notifications, hintNotes)
		r.counters = &counters
		return r, nil
	}

	// Step 3: the clauses after the CALL, over the batches' rows, at an instant
	// that observes every batch.
	endLife := stmtLife{g: e.g}
	endLife.own(beginReadFor(ctx, e, lsess))
	defer endLife.release()
	if serr := outerLife.checkHandover(); serr != nil {
		return nil, fail(0, fmt.Errorf("cypher: %w", serr))
	}
	var rowsMem memtrack.Local
	rowsMem.Bind(memtrack.FromContext(ctx))
	defer rowsMem.Close()
	endRows, ferr := freshRows(ctx, out, pagedOf(e.g.ReadAt(endLife.snap)), e.maxResultBytes, &rowsMem)
	if ferr != nil {
		return nil, fail(0, fmt.Errorf("cypher: %w", ferr))
	}
	st.rows = endRows
	var hintNotes []Notification
	op, cols, berr := e.buildReadPhysicalNotes(ctx, entry, entry.plan, params, queryReg, nil, endLife.snap, nil, &hintNotes, st, false, &endLife)
	if berr != nil {
		return nil, fail(0, fmt.Errorf("cypher: build plan: %w", berr))
	}
	r := e.runMaterialised(endLife.ctx, op, cols, e.maxResultRows, e.maxResultBytes, nil, nil)
	r.notifications = withHintNotes(entry.notifications, hintNotes)
	r.counters = &counters
	if serr := endLife.check(); serr != nil {
		_ = r.Close()
		return nil, fail(0, fmt.Errorf("cypher: %w", serr))
	}
	if rerr := r.Err(); rerr != nil {
		_ = r.Close()
		return nil, fail(0, rerr)
	}
	return r, nil
}

// runInTxBatch runs one batch of a batched statement as an autocommit write
// transaction and returns the rows it produced and its counters. The rows are
// positional and laid out as st.outSchema records. On any failure the batch is
// rolled back before runInTxBatch returns.
func (e *Engine) runInTxBatch(ctx context.Context, lsess *lpg.Session[string, float64], cs *ir.CallSubquery, st *inTxBuild, params map[string]expr.Value, stmtNow time.Time) (rows []exec.Row, counters *exec.QueryCounters, err error) {
	// The paged engine runs the batch in its own storage transaction (task 3450).
	pg := pagedGraphOf(e.g)
	if pg == nil {
		return nil, nil, errNotPagedEngine
	}
	return e.runInTxBatchPaged(ctx, pg, lsess, cs, st, params, stmtNow)
}
