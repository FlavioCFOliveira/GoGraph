// Package waitstate is a test seam through which the engine reports that a
// goroutine is parked in a wait queue: waiting for something only another
// transaction or session can release, such as an older snapshot ending or the
// schema-statement serialiser being released.
//
// The isolation harness (internal/isolationtest) attaches a [Session] to the
// context of each scripted session and asks it whether that session is parked,
// as PostgreSQL's isolationtester asks pg_isolation_test_session_is_blocked
// (src/test/isolation/isolationtester.c, try_complete_step): a step is reported
// blocked because the engine says its session waits, never because a
// wall-clock bound elapsed.
//
// A wait point calls [From] on its slow path, just before it sleeps, and when
// the result is non-nil wraps the wait in [Session.Park] and [Session.Unpark].
// A wait under a deadline tighter than the session's own ends by itself when
// that deadline passes, so From returns nil for it: it is never reported
// parked, and the harness waits for it to return.
// Production contexts carry no Session: the fast path pays nothing and the
// slow path one Context.Value lookup.
//
// Responsibility: this package only carries the parked predicate from a wait
// point to the harness. It defines no wait queue and decides nothing about
// when a waiter proceeds.
package waitstate

import (
	"context"
	"sync/atomic"
	"time"
)

// Session is the wait state of one scripted session.
//
// Session is safe for concurrent use: the session's goroutine calls
// [Session.Park] and [Session.Unpark] while the harness calls
// [Session.Blocked]. A session runs one step at a time, so Park and Unpark are
// not themselves called concurrently. The zero value is ready to use and must
// not be copied after first use.
type Session struct {
	blocked atomic.Pointer[func() bool]
	// limit is the deadline of the context [NewContext] attached the Session
	// to; zero when it had none. Written before the Session is shared.
	limit time.Time
}

type ctxKey struct{}

// NewContext returns a copy of ctx that carries s, and records ctx's deadline
// as the session's own. It must be called before s is shared.
func NewContext(ctx context.Context, s *Session) context.Context {
	s.limit, _ = ctx.Deadline()
	return context.WithValue(ctx, ctxKey{}, s)
}

// From returns the Session ctx carries, or nil when it carries none or when
// ctx's deadline is tighter than the session's own (the wait then ends by
// itself).
func From(ctx context.Context) *Session {
	s, _ := ctx.Value(ctxKey{}).(*Session)
	if s == nil {
		return nil
	}
	if d, ok := ctx.Deadline(); ok && (s.limit.IsZero() || d.Before(s.limit)) {
		return nil
	}
	return s
}

// Park records that the session is about to wait, and how to tell whether it
// still has to: blocked must report true while what the session waits for is
// still held, evaluated on the state of the holder (for example "the horizon
// is still below ts"), so that a waiter already released but not yet running
// is not reported blocked. blocked is called from another goroutine and must
// be safe for that.
func (s *Session) Park(blocked func() bool) { s.blocked.Store(&blocked) }

// Unpark records that the session no longer waits.
func (s *Session) Unpark() { s.blocked.Store(nil) }

// Blocked reports whether the session is parked in a wait queue and what it
// waits for is still held.
func (s *Session) Blocked() bool {
	f := s.blocked.Load()
	return f != nil && (*f)()
}
