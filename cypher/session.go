package cypher

// session.go — what a statement sees of earlier commits, and the session of one caller (rmp #2329).
//
// # What everybody is promised
//
// Every statement has SNAPSHOT ISOLATION, and its snapshot holds every commit that was
// acknowledged to anybody before the statement began (rmp #4148): by whatever Engine method,
// Session, transaction or Bolt connection of the same graph. So a caller sees what it wrote, and
// also what somebody else told it is written. A commit is acknowledged only once it is visible
// ([paged.Tx.CommitTS], [paged.Graph.UpdateTS]).
//
// Until rmp #4148 an explicit transaction was acknowledged before that, and only a Session covered
// the gap, for its own commits. A DELETE over another connection then matched nothing, and said so
// with a success, although the client had been told that the nodes are there.
//
// # What a Session is for
//
// It is one logical caller, and keeps the instant of its own commits, also of one whose Commit
// ended in a panic. Its next operation makes sure that this instant is visible, which costs one
// atomic load. A program that calls the Engine alone loses nothing.
//
// # Concurrency
//
// A Session is safe for concurrent use, but a session shared between goroutines is
// one logical caller: they wait on each other's commits. Give each logical client
// its own, which is what the Bolt server does per connection.

import (
	"context"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// Session is one logical Cypher caller. A statement of it observes every commit it has made
// before, as every statement observes every commit that was acknowledged before it began.
//
// Obtain one with [Engine.NewSession]. A Session holds no resources and needs no
// close; it is a floor timestamp and a pointer to the engine.
type Session struct {
	eng *Engine
	ls  *lpg.Session[string, float64]
}

// NewSession returns a [Session] over this engine.
//
// It is cheap — no locks, no registration, no resources to release — so a server
// may mint one per connection and discard it when the connection ends.
//
// Safe for concurrent use.
func (e *Engine) NewSession() *Session {
	if e == nil || e.g == nil {
		return &Session{eng: e}
	}
	return &Session{eng: e, ls: e.g.NewSession()}
}

// Floor reports the instant of the latest commit this session has made, or 0 when it
// has made none. It is the timestamp every subsequent operation waits for.
//
// Exported for observability and for tests that need to bracket an observation
// between two known instants; ordinary callers never need it.
func (s *Session) Floor() uint64 {
	if s == nil || s.ls == nil {
		return 0
	}
	return s.ls.Floor()
}

// Run executes a read-only statement, observing every commit this session has made.
//
// It waits for the visible frontier to reach this session's floor and then runs
// exactly as [Engine.Run] does. On a session that has committed nothing the wait is
// a single atomic load and the statement is indistinguishable from [Engine.Run].
func (s *Session) Run(ctx context.Context, query string, params map[string]expr.Value) (*Result, error) {
	if err := s.awaitOwnWrites(ctx); err != nil {
		return nil, err
	}
	return s.eng.Run(ctx, query, params)
}

// RunInTx executes a writing statement as one autocommit transaction, observing
// every commit this session has made and recording its own.
//
// Recording its own is the half that makes the NEXT operation correct: without it a
// session's guarantee would cover only the writes it made before the last one.
func (s *Session) RunInTx(ctx context.Context, query string, params map[string]expr.Value) (*Result, error) {
	return s.eng.runInTxSession(ctx, s.lpgSession(), query, params)
}

// RunAny is [Engine.RunAny] bound to this session: it binds `any`-typed parameters
// and routes to [Session.RunInTx] or [Session.Run] by whether the query writes.
//
// It is the autocommit entry point a server uses, because a wire protocol hands it
// untyped parameters and does not tell it whether the statement writes.
func (s *Session) RunAny(ctx context.Context, query string, params map[string]any) (*Result, error) {
	converted, err := BindParams(params)
	if err != nil {
		return nil, err
	}
	if queryHasWritingClause(query) {
		return s.RunInTx(ctx, query, converted)
	}
	return s.Run(ctx, query, converted)
}

// BeginTx opens a multi-statement write transaction bound to this session: it
// observes every commit the session has made, and its own commit instant is recorded
// on the session when it closes.
//
// The recording happens on Commit AND on Rollback, for the reason [lpg.Session]
// documents: a rolled-back statement still publishes at the lpg layer, so its
// instant is a real published instant and a session that skipped it could start its
// next operation below a commit it made.
func (s *Session) BeginTx(ctx context.Context) (*ExplicitTx, error) {
	return s.eng.beginTxSession(ctx, s.lpgSession())
}

// BeginReadTx opens a read-only transaction bound to this session, pinned to an
// instant at or after this session's last commit.
func (s *Session) BeginReadTx(ctx context.Context) (*ExplicitTx, error) {
	return s.eng.beginReadTxSession(ctx, s.lpgSession())
}

// lpgSession returns the substrate session, or nil for a degenerate Session over an
// engine with no graph — in which case every path below falls back to the engine's
// sessionless behaviour rather than panicking.
func (s *Session) lpgSession() *lpg.Session[string, float64] {
	if s == nil {
		return nil
	}
	return s.ls
}

// awaitOwnWrites blocks until the visible frontier has reached this session's floor,
// so a snapshot taken next observes every commit the session has made.
func (s *Session) awaitOwnWrites(ctx context.Context) error {
	if s == nil || s.ls == nil {
		return nil
	}
	// Await, not BeginReadCtx: the statement below takes its own snapshot, and
	// holding a second one meanwhile would occupy a horizon slot and pin reclamation
	// for the statement's whole duration.
	return s.ls.Await(ctx)
}

// beginReadFor takes the read snapshot for an explicit read transaction, waiting for
// sess's own writes first when there is a session. Returning the session's own
// snapshot rather than taking a second one is what keeps the wait and the snapshot
// atomic: a snapshot taken after a separate wait could still be older than the floor
// if the horizon moved in between.
//
// The snapshot is REVOCABLE (rmp #3141): every statement of the transaction runs
// through [Engine.runRead], which validates it after materialising its rows, so a
// transaction the retention budget revoked fails its next statement with
// ErrSnapshotTooOld instead of retaining versions without limit.
func beginReadFor(ctx context.Context, e *Engine, sess *lpg.Session[string, float64]) *lpg.Snapshot {
	if sess == nil {
		return e.g.BeginReadRevocable()
	}
	snap, err := sess.BeginReadCtx(ctx)
	if err != nil || snap == nil {
		// The wait was interrupted. Fall back to an unwaited snapshot rather than
		// returning nil, which every caller of this would dereference; the handle is
		// then merely as weak as a sessionless one, not broken.
		return e.g.BeginReadRevocable()
	}
	e.g.MarkRevocable(snap)
	return snap
}
