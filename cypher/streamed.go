package cypher

// streamed.go — streamed read Results (rmp #3224 step 3; docs/design-statement-lifecycle.md
// Part A).
//
// A streamed Result does not drain its statement before it is returned. It keeps
// the statement's revocable MVCC snapshot and its operator tree, and produces each
// row when Next is called:
//
//   - every row is read at the statement's one instant, and is exposed only after
//     [lpg.Graph.CheckSnapshot] has proved the reads behind it exact, and the end
//     of the rows is reported only after the same check, so a revocation ends the
//     iteration with ErrSnapshotTooOld and never delivers an inexact row or a
//     result that lacks some;
//   - a plan that ends in a columnar operator is read in small batches that grow
//     (streamed_chunks.go); the check above is still made for each row as it goes out;
//   - the row and byte caps are enforced as rows are given out, so a cap trip ends
//     the iteration after the rows below the cap (design decision D5);
//   - the snapshot, the tree and the quota unit are released on exhaustion, on
//     Close, or — for a Result its caller dropped — by the finalizer;
//   - at most [EngineOptions.MaxDeferredResults] streamed Results hold a snapshot
//     at once; past the cap a streamed call materialises, as Run does.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/readfail"
)

// DefaultMaxDeferredResults is the default of [EngineOptions.MaxDeferredResults]:
// a quarter of the MVCC horizon's reader slots, leaving the rest to statements
// in flight, explicit read transactions and checkpoint captures.
const DefaultMaxDeferredResults = 256

// resolveMaxDeferredResults applies [EngineOptions.MaxDeferredResults]' encoding.
func resolveMaxDeferredResults(opt int) int64 {
	switch {
	case opt == 0:
		return DefaultMaxDeferredResults
	case opt < 0:
		return -1
	default:
		return int64(opt)
	}
}

// acquireDeferred takes one unit of the deferred-result quota and reports
// whether it got one. A unit taken is returned by the Result's lifecycle.
func (e *Engine) acquireDeferred() bool {
	if e.maxDeferred < 0 {
		return false
	}
	if e.deferred.Add(1) > e.maxDeferred {
		e.deferred.Add(-1)
		return false
	}
	return true
}

// RunStreamed is [Engine.Run] with a Result that reads as it is iterated
// instead of being drained before the call returns. It accepts exactly the
// statements Run accepts and refuses the same ones.
//
// # The contract that differs from Run
//
//   - Close is mandatory. Until the Result is exhausted or closed it holds a
//     read snapshot, which retains every version written after the statement
//     began, and an operator tree. A Result dropped without Close is released by
//     a finalizer at an unpredictable time and counted in cypher.result.leaked.
//   - Err may report an error after rows were returned: the statement's errors
//     surface as they are met, a row or byte cap ends the iteration after the
//     rows below it (the byte cap over the size of the values given so far, as data), and a snapshot revoked by the engine's undo retention
//     budget ([lpg.Graph.BeginReadRevocable]) ends it with an error matching
//     mvcc.ErrSnapshotTooOld. Every row returned before the error is exact.
//   - RowAt accepts only the current row's index.
//   - ctx governs the whole iteration, not only the call: cancelling it ends the
//     iteration with ctx's error.
//
// When [EngineOptions.MaxDeferredResults] streamed Results already hold a
// snapshot, or streaming is disabled, the statement is materialised and the
// Result behaves exactly as Run's. EXPLAIN, PROFILE, DDL and SHOW statements
// are always materialised.
//
// The returned Result is NOT safe for concurrent use.
func (e *Engine) RunStreamed(ctx context.Context, query string, params map[string]expr.Value) (res *Result, err error) {
	q := beginQuery(queryAPIRun)
	defer func() { q.end(res, err) }()
	return e.runReadMode(ctx, query, params, nil, true)
}

// RunAnyStreamed is [Session.RunAny] with a streamed Result for a reading
// statement ([Engine.RunStreamed]): it binds `any`-typed parameters, routes a
// writing statement to [Session.RunInTx], whose Result is materialised as
// always, and streams a reading one after waiting for this session's own
// commits to become visible.
//
// It is the autocommit entry point a server uses to stream a result across
// client round trips.
func (s *Session) RunAnyStreamed(ctx context.Context, query string, params map[string]any) (*Result, error) {
	converted, err := BindParams(params)
	if err != nil {
		return nil, err
	}
	if queryHasWritingClause(query) {
		return s.RunInTx(ctx, query, converted)
	}
	if err := s.awaitOwnWrites(ctx); err != nil {
		return nil, err
	}
	return s.eng.RunStreamed(ctx, query, converted)
}

// RunAnyReadStreamed is [Session.RunAnyStreamed] for a caller that asked to read only. A
// statement that would change data or the schema is refused with [ErrWriteInReadOnlyTx]
// before any of it runs; EXPLAIN runs nothing, and passes. The plan decides, not the
// words of the text, so a property named `set` is no write.
//
// A procedure is always taken for a reading one: none of the built-in procedures changes
// data or the schema, and [procs.Signature] does not say whether one of the host does.
func (s *Session) RunAnyReadStreamed(ctx context.Context, query string, params map[string]any) (*Result, error) {
	converted, err := BindParams(params)
	if err != nil {
		return nil, err
	}
	if ir.IsDDL(query) && !ir.IsShow(query) {
		return nil, ErrWriteInReadOnlyTx
	}
	// Only the write path runs CALL { … } IN TRANSACTIONS, also when its body reads.
	if queryHasInTransactions(query) {
		entry, _, err := s.eng.parseAndAnalyseContext(ctx, query)
		if err == nil && entry.inTx != nil {
			if entry.containsWrite && entry.planMode != parser.PlanModeExplain {
				return nil, ErrWriteInReadOnlyTx
			}
			return s.RunInTx(ctx, query, converted)
		}
	}
	if err := s.awaitOwnWrites(ctx); err != nil {
		return nil, err
	}
	res, err := s.eng.RunStreamed(ctx, query, converted)
	if errors.Is(err, ErrWriteInReadOnlyTx) {
		return nil, ErrWriteInReadOnlyTx // without the advice for a caller of Run
	}
	return res, err
}

// runReadStreamed builds plan at a fresh revocable snapshot and returns a
// streamed Result that owns the snapshot, the operator tree and the quota unit
// the caller acquired. On any failure before the Result exists, every one of
// them is released here.
func (e *Engine) runReadStreamed(ctx context.Context, entry *planCacheEntry, params map[string]expr.Value, now time.Time, memSt *memtrack.Stmt) (*Result, error) {
	// The statement's memory account (rmp #3378) belongs to the lifecycle, which
	// returns it after the operator tree closes.
	life := &stmtLife{g: e.g, quota: &e.deferred, mem: memSt, memEntry: entry}
	if e.memPool != nil {
		life.open = (*poolMemory)(e)
	}
	life.own(e.g.BeginReadRevocable())
	handedOff := false
	defer func() {
		if !handedOff {
			life.release()
		}
	}()
	var hintNotes []Notification
	op, cols, err := e.readPhysical(ctx, entry, params, now, &hintNotes, true, life, memSt)
	if err != nil {
		return nil, fmt.Errorf("cypher: build plan: %w", err)
	}
	// The tree runs under a context of its own, so releasing the Result cancels
	// whatever work its operators have in flight.
	// A kept tree has that context already ([Engine.treeFor]).
	opCtx := life.ctx
	if life.tree == nil {
		opCtx, life.cancel = readfail.WithCancel(life.ctx)
	}
	if e.treeForTest != nil {
		op = e.treeForTest(op)
	}
	rs := exec.Run(opCtx, op, cols)
	life.rs = rs
	r := newResultWithLimit(rs, cols, e.maxResultRows, e.maxResultBytes)
	r.life = life
	r.chunks = newStreamChunks(rs, life, entry)
	life.chunks = r.chunks
	r.notifications = withHintNotes(entry.notifications, hintNotes)
	r.guard(e)
	handedOff = true
	return r, nil
}

// nextStreamed finishes [Result.Next] for a streamed Result, after the operator
// tree produced a row and the row cap admitted it: the byte cap, then the
// validation that makes the row exact.
func (r *Result) nextStreamed() bool {
	r.entityBytes = 0
	if !r.direct {
		// Box the row's entity cells BEFORE the validation below, so the reads
		// behind them are covered by it (rmp #1825).
		boxEntityCells(r.curRow())
	}
	// No value leaves the statement lazy (rmp #3339): resolve before the
	// validation below, which then covers the reads behind them too.
	if err := r.resolveRowNodes(); err != nil {
		r.rowsErr = err
		r.endStream()
		return false
	}
	if r.maxBytes > 0 {
		for _, v := range r.curRow() {
			r.streamBytes += streamedValueSize(v)
		}
		if r.streamBytes > r.maxBytes {
			r.rowsErr = ErrResultBytesExceeded
			r.endStream()
			return false
		}
	}
	// Every read behind this row happened before this check: a nil result proves
	// them exact (rmp #3141).
	if err := r.life.check(); err != nil {
		r.rowsErr = fmt.Errorf("cypher: %w", err)
		r.endStream()
		return false
	}
	r.streamRows++
	return true
}

// streamedValueSize returns what v counts for the byte cap of a streamed Result: its size
// as data, [perValueOverhead] for each value and the bytes of its strings, keys, labels and
// types. The cap bounds what the consumer is given over the whole stream. The rows are gone
// by then, so what they took in memory ([expr.HeapSize], which counts for the results that
// are kept) says nothing here, and would end a stream of maps or nodes several times too
// early (rmp #4123). It allocates nothing.
func streamedValueSize(v expr.Value) int64 {
	switch x := v.(type) {
	case expr.StringValue:
		return perValueOverhead + int64(len(x))
	case expr.ListValue:
		n := perValueOverhead
		for _, e := range x {
			n += streamedValueSize(e)
		}
		return n
	case expr.MapValue:
		return streamedMapSize(x)
	case expr.NodeValue:
		return streamedNodeSize(&x)
	case expr.RelationshipValue:
		return streamedRelSize(&x)
	case expr.PathValue:
		n := perValueOverhead
		for i := range x.Nodes {
			n += streamedNodeSize(&x.Nodes[i])
		}
		for i := range x.Relationships {
			n += streamedRelSize(&x.Relationships[i])
		}
		return n
	}
	return perValueOverhead
}

func streamedMapSize(m expr.MapValue) int64 {
	n := perValueOverhead
	for k, e := range m {
		n += int64(len(k)) + streamedValueSize(e)
	}
	return n
}

func streamedNodeSize(v *expr.NodeValue) int64 {
	n := perValueOverhead + streamedMapSize(v.Properties)
	for _, l := range v.Labels {
		n += int64(len(l))
	}
	return n
}

func streamedRelSize(v *expr.RelationshipValue) int64 {
	return perValueOverhead + int64(len(v.Type)) + streamedMapSize(v.Properties)
}

// checkEnd validates the end of a streamed Result that its operator tree reports without an
// error. The check of each row says nothing of the rows that did not come: a revoked snapshot no
// longer holds what was deleted since, so the tree finds the end too early, and a read that failed
// can make a filter drop the last rows. Such an end is an error, not a complete result (rmp #4078).
func (r *Result) checkEnd() {
	if r.life == nil || r.life.released || r.rowsErr != nil || r.err() != nil {
		return
	}
	if err := r.life.check(); err != nil {
		r.rowsErr = fmt.Errorf("cypher: %w", err)
		return
	}
	r.life.ended = true
}

// endStream releases a streamed Result's lifecycle once its iteration has
// ended; it does nothing for a materialised Result. The ResultSet keeps the
// error that ended it, so Err still reports it.
func (r *Result) endStream() {
	if r.life != nil {
		r.life.release()
	}
}

// rsNext advances the ResultSet. For a streamed Result the operator tree runs
// here, after the call that built it returned, so the panic boundary that call
// installed ([recoverQueryPanic]) no longer covers it: a panic raised by an
// operator is converted here instead, to an error wrapping [ErrInternalPanic]
// that ends the iteration, exactly as it would have ended the call.
func (r *Result) rsNext() (ok bool) {
	if r.life == nil {
		return r.rs.Next()
	}
	defer func() {
		if p := recover(); p != nil {
			var err error
			convertQueryPanic(p, &err, "cypher.Result.Next", "cypher.Run.panics")
			r.rowsErr = err
			ok = false
		}
	}()
	if r.chunks != nil {
		return r.nextChunked()
	}
	return r.rs.Next()
}

// boxEntityCells replaces every entity cell in row with the value it stands for.
func boxEntityCells(row []expr.Value) {
	for i, v := range row {
		if c, ok := v.(*entityCell); ok {
			row[i] = c.box()
		}
	}
}

// ReadEntitiesDirectly switches a streamed Result to direct entity reads (rmp
// #1825) and reports whether it did; a materialised Result is left unchanged
// and reports false. From then on Next leaves the nodes and relationships of
// the current row unboxed: [Result.EntityAt] reads them from the statement's
// snapshot, and the caller MUST call [Result.CheckRow] after reading a row and
// before using anything read from it, since those reads come after the
// validation Next performs. ValueAt, Record and RowAt still return boxed
// values. Call it before the first Next.
func (r *Result) ReadEntitiesDirectly() bool {
	if r.life == nil {
		return false
	}
	r.direct = true
	return true
}

// EntityAt returns the node or relationship in column col of the current row
// of a Result switched to direct entity reads, and false for any other column,
// row or Result. The Entity is valid until the next Next.
func (r *Result) EntityAt(col int) (Entity, bool) {
	if !r.direct || r.life == nil {
		return Entity{}, false
	}
	row := r.curRow()
	if col < 0 || col >= len(row) {
		return Entity{}, false
	}
	c, ok := row[col].(*entityCell)
	if !ok {
		return Entity{}, false
	}
	c.bytes = &r.entityBytes
	return Entity{c}, true
}

// CheckRow validates the current row of a Result switched to direct entity
// reads, after its entities were read: the byte cap over what was read, then
// the snapshot. A nil result proves every read behind the row exact. On error
// the iteration has ended, Err reports the error, and nothing read from the row
// may be used. It returns nil for a Result not switched to direct reads.
func (r *Result) CheckRow() error {
	if !r.direct || r.life == nil {
		return nil
	}
	if r.rowsErr != nil {
		return r.rowsErr
	}
	if r.maxBytes > 0 {
		// Next counted each cell as one value; the boxed form also counts its property
		// map and, for a relationship, its type.
		for _, v := range r.curRow() {
			if c, ok := v.(*entityCell); ok {
				r.streamBytes += perValueOverhead
				if c.rel {
					r.streamBytes += int64(len(c.typ))
				}
			}
		}
		r.streamBytes += r.entityBytes
		r.entityBytes = 0
		if r.streamBytes > r.maxBytes {
			r.rowsErr = ErrResultBytesExceeded
			r.endStream()
			return r.rowsErr
		}
	}
	if err := r.life.check(); err != nil {
		r.rowsErr = fmt.Errorf("cypher: %w", err)
		r.endStream()
		return r.rowsErr
	}
	return nil
}
