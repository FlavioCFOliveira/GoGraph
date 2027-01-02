// Package memtrack accounts the heap memory that query execution retains, and
// bounds it (rmp #3378, DECISION 3942).
//
// # Responsibility
//
// memtrack owns the ACCOUNTING and the ADMISSION of retained execution memory:
// how many bytes an engine's in-flight statements hold, whether a statement may
// start, and whether a growing operator may keep growing. It does not estimate
// sizes (the caller passes byte counts), it does not free memory (the caller's
// data structures do), and it does not decide what a refusal means to a client
// (package cypher maps the two sentinels onto its public errors).
//
// # Three levels
//
//   - [Pool] is engine-wide. It holds one padded atomic counter of the bytes every
//     statement has reserved, a limit (zero tracks without refusing), and the FIFO
//     queue of statements waiting to be admitted.
//   - [Stmt] is one statement. It sums the grants its operators drew, enforces the
//     optional per-statement limit, reserves from the Pool only what exceeds its
//     current reservation, and returns everything when it closes.
//   - [Local] is one operator, or one worker of a parallel operator. It counts in
//     plain integers and draws from its Stmt in CHUNKS, so no shared atomic is
//     touched per row. Its first [LocalSlack] bytes are not reported at all, so an
//     operator that stays small (a point lookup's result, a one-group aggregation)
//     never touches the Stmt or the Pool. The first chunk is what the Local then
//     holds; every later one doubles the grant, up to 8 MiB at a time. A statement
//     of thousands of small operators is so charged for what they hold, not for a
//     chunk each (rmp #4008).
//
// The design follows Neo4j's LocalMemoryTracker / MemoryPoolImpl split (insight
// only: GPLv3) and ClickHouse's untracked-memory batching
// (src/Common/CurrentMemoryTracker.cpp, max_untracked_memory).
//
// # Budget
//
// A store with a page cache wraps its Pool in a [Budget] (sprint 382 D17a): the
// page cache's bytes are reserved once at open, and the shared remainder bounds
// the Pool, which RAM-metadata structures also draw from through their
// [Account]s. Statements see no difference. [Budget.Publish] exports the
// per-consumer usage and refusals as memtrack.budget.* metrics; refusals are
// counted with atomics on the refusal path only.
//
// # Growth never waits
//
// Only admission ([Pool.Begin]) waits, bounded by its context and a timeout.
// A refused grab during execution fails at once with [ErrPoolExhausted] or
// [ErrStatementExceeded]; the caller aborts the statement through its ordinary
// failure path. A statement that waited while holding memory could deadlock
// another statement waiting for it.
//
// # Precision
//
// The bound is approximate by design: each Local may hold up to [LocalSlack]
// unreported bytes and, as granted but unused, as much as it holds, up to MaxChunk.
// Both are bounded per Local, so the overshoot of a Pool is bounded by
// (LocalSlack + MaxChunk) per live Local.
package memtrack

import (
	"context"
	"errors"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// ErrPoolExhausted reports that the engine-wide memory pool cannot supply the
// bytes a statement needs: at admission, after the bounded wait, or during
// execution, at once. It is transient: the same statement can succeed once other
// statements release their memory.
var ErrPoolExhausted = errors.New("cypher: memory pool exhausted")

// ErrStatementExceeded reports that one statement needs more memory than the
// per-statement limit allows. It is deterministic for the same statement and
// data, so a retry fails the same way.
var ErrStatementExceeded = errors.New("cypher: statement memory limit exceeded")

const (
	// MaxChunk caps the doubling of a Local's grants.
	MaxChunk int64 = 8 << 20
	// LocalSlack is the number of bytes a Local counts without reporting them.
	LocalSlack int64 = 32 << 10
	// MaxWaiters bounds the admission queue of one Pool. A statement that would
	// be the next waiter past it is refused with [ErrPoolExhausted] at once.
	MaxWaiters = 4096
)

// Pool is the engine-wide memory account. A nil *Pool is not valid; an engine
// with tracking switched off has no Pool at all.
//
// Pool is safe for concurrent use by any number of goroutines. used is a single
// padded atomic touched only when a statement is admitted, draws a chunk beyond
// its reservation, or closes — never per row.
type Pool struct {
	used atomic.Int64
	_    [56]byte // keep used alone on its cache line

	limit int64 // > 0 enforced; <= 0 tracks without refusing

	// refused counts statement reservations refused with ErrPoolExhausted (at
	// admission or during execution); touched only on the refusal path.
	refused atomic.Uint64

	// spares are the spares of every statement that hold memory of the pool (spare.go).
	spares spareRegistry

	waiting atomic.Int64 // len(queue), read without mu on the release path
	mu      sync.Mutex
	queue   []*waiter // FIFO admission queue, guarded by mu
}

// waiter is one statement queued for admission.
type waiter struct {
	n       int64
	ready   chan struct{} // closed when granted
	granted bool          // guarded by Pool.mu
}

// NewPool returns a Pool bounded by limit bytes. A non-positive limit tracks
// usage without ever refusing a reservation and admits every statement at once.
func NewPool(limit int64) *Pool {
	if limit < 0 {
		limit = 0
	}
	return &Pool{limit: limit}
}

// Limit returns the configured limit, 0 when the Pool only tracks.
func (p *Pool) Limit() int64 { return p.limit }

// Used returns the bytes currently reserved by open statements.
func (p *Pool) Used() int64 { return p.used.Load() }

// Waiting returns the number of statements queued for admission.
func (p *Pool) Waiting() int64 { return p.waiting.Load() }

// Refused returns the number of statement reservations refused with
// [ErrPoolExhausted] since NewPool: admissions refused at once or after their
// wait, and grabs refused during execution. Metadata [Account] refusals are
// counted by their account, not here.
func (p *Pool) Refused() uint64 { return p.refused.Load() }

// tryReserve adds n to used when the result stays within the limit, or
// unconditionally when the Pool only tracks.
func (p *Pool) tryReserve(n int64) bool {
	if p.limit <= 0 {
		p.used.Add(n)
		return true
	}
	for {
		u := p.used.Load()
		if u+n > p.limit {
			return false
		}
		if p.used.CompareAndSwap(u, u+n) {
			return true
		}
	}
}

// release returns n bytes and admits queued statements that now fit.
func (p *Pool) release(n int64) {
	if n <= 0 {
		return
	}
	p.used.Add(-n)
	// Ordering argument for the missed-wakeup case: a waiter increments waiting
	// BEFORE its own dispatch reads used, and this path decrements used BEFORE
	// reading waiting. Either this load sees the waiter, or the waiter's dispatch
	// sees the decrement.
	if p.waiting.Load() > 0 {
		p.mu.Lock()
		p.dispatchLocked()
		p.mu.Unlock()
	}
}

// dispatchLocked grants queued statements in FIFO order while the head fits.
// The head that does not fit blocks those behind it: admission is strictly FIFO
// so a large statement is not starved by a stream of small ones.
func (p *Pool) dispatchLocked() {
	for len(p.queue) > 0 {
		w := p.queue[0]
		if !p.tryReserve(w.n) {
			return
		}
		w.granted = true
		close(w.ready)
		p.queue[0] = nil
		p.queue = p.queue[1:]
		p.waiting.Add(-1)
	}
}

// admit reserves n bytes for a statement, waiting in FIFO order up to wait (a
// negative wait does not wait at all) or until ctx is done.
func (p *Pool) admit(ctx context.Context, n int64, wait time.Duration) error {
	if p.waiting.Load() == 0 && p.tryReserve(n) {
		return nil
	}
	if p.spares.ever.Load() {
		// No statement waits, or is refused, for memory that another only keeps to save work. No
		// spare takes any before this statement has its bytes or its place in the queue, nor
		// while one waits.
		defer p.reclaim()()
		if p.waiting.Load() == 0 && p.tryReserve(n) {
			return nil
		}
	}
	if wait < 0 {
		return ErrPoolExhausted
	}
	p.mu.Lock()
	if len(p.queue) >= MaxWaiters {
		p.mu.Unlock()
		return ErrPoolExhausted
	}
	w := &waiter{n: n, ready: make(chan struct{})}
	p.queue = append(p.queue, w)
	p.waiting.Add(1)
	p.dispatchLocked()
	p.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	var err error
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = ErrPoolExhausted
	}

	p.mu.Lock()
	if w.granted {
		// Granted between the wake-up and the lock: give the bytes back, which
		// also admits whoever now fits.
		p.mu.Unlock()
		p.release(n)
		return err
	}
	for i, q := range p.queue {
		if q == w {
			p.queue = append(p.queue[:i], p.queue[i+1:]...)
			p.waiting.Add(-1)
			break
		}
	}
	// The departed waiter may have been the head blocking a smaller one.
	p.dispatchLocked()
	p.mu.Unlock()
	return err
}

// stmtKey is the context key of the statement tracker.
type stmtKey struct{}

// stmtCtx carries a Stmt in the context chain. The Stmt is embedded so opening
// a statement costs one allocation. background records that the parent is
// [context.Background] or [context.TODO], which can never report an error: an
// operator calls Err once per row batch, and for such a parent Err then answers
// without a second interface call. Any other parent is always asked, since a
// context may report an error while its Done channel is nil.
type stmtCtx struct {
	context.Context //nolint:containedctx // a context.Context implementation wraps its parent by definition
	background      bool
	s               Stmt
}

// Err returns the parent's error.
func (c *stmtCtx) Err() error {
	if c.background {
		return nil
	}
	return c.Context.Err()
}

// Value returns the statement tracker for its own key and defers to the parent
// for every other key.
func (c *stmtCtx) Value(key any) any {
	if _, ok := key.(stmtKey); ok {
		return &c.s
	}
	return c.Context.Value(key)
}

// Begin opens a statement: it admits reserve bytes against the Pool, waiting in
// FIFO order up to wait (zero or more; a negative wait fails fast) or until ctx
// is done, and returns ctx extended with the statement's tracker.
//
// reserve is the statement's expected peak. It is clamped to the Pool limit and
// to stmtLimit, so a statement whose expectation exceeds what could ever be
// granted is still admitted once the Pool is empty enough, and then fails only
// if it really grows past the bound. Admission is skipped when the Pool only
// tracks or reserve is not positive.
//
// stmtLimit bounds the statement's total grants; zero or negative means no
// per-statement bound. The caller must Close the returned Stmt exactly once.
func (p *Pool) Begin(ctx context.Context, reserve int64, wait time.Duration, stmtLimit int64) (context.Context, *Stmt, error) {
	if stmtLimit < 0 {
		stmtLimit = 0
	}
	var waited time.Duration
	if p.limit > 0 && reserve > 0 {
		reserve = min(reserve, p.limit)
		if stmtLimit > 0 {
			reserve = min(reserve, stmtLimit)
		}
		start := time.Now()
		if err := p.admit(ctx, reserve, wait); err != nil {
			if errors.Is(err, ErrPoolExhausted) {
				p.refused.Add(1)
			}
			return ctx, nil, err
		}
		waited = time.Since(start)
	} else {
		reserve = 0
	}
	c := &stmtCtx{Context: ctx, background: ctx == context.Background() || ctx == context.TODO()}
	c.s = Stmt{pool: p, limit: stmtLimit, reserved: reserve, floor: reserve, admitWait: waited}
	return c, &c.s, nil
}

// FromContext returns the statement tracker ctx carries, or nil.
func FromContext(ctx context.Context) *Stmt {
	if ctx == nil {
		return nil
	}
	s, _ := ctx.Value(stmtKey{}).(*Stmt)
	return s
}

// Stmt is the memory account of one statement.
//
// Stmt is safe for concurrent use: the Locals of a parallel operator's workers
// draw from the same Stmt. Its mutex is taken only when a Local draws or returns
// a chunk, never per row.
type Stmt struct {
	pool      *Pool
	limit     int64 // per-statement bound; 0 means none
	admitWait time.Duration

	mu       sync.Mutex
	used     int64 // sum of the grants held by this statement's Locals
	reserved int64 // bytes reserved from the Pool; >= max(used, floor)
	floor    int64 // the admission reservation, kept until Close
	peak     int64 // highest used, without the spare memory
	spare    int64 // the part of used that is held by spares
	spares   []*Spare
	refused  error // first refusal, for the caller's metrics
	closed   bool
}

// grab grants a Local need bytes, preferring chunk bytes when they fit, and
// returns the amount granted.
func (s *Stmt) grab(need, chunk int64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	got, err := s.grabOrReclaim(need, chunk)
	if err != nil {
		if errors.Is(err, ErrPoolExhausted) {
			s.pool.refused.Add(1)
		}
		if s.refused == nil {
			s.refused = err
		}
	}
	return got, err
}

// tryGrab grants need bytes and reports whether it did. A refusal leaves no trace: it is of
// memory that the statement goes on without.
func (s *Stmt) tryGrab(need int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.grabOrReclaim(need, need)
	return err == nil
}

// grabOrReclaim is grabLocked that takes back spare memory before it refuses: that of the statement
// when its own limit is in the way, that of every statement when the pool is short. The caller holds
// s.mu, which is let go meanwhile.
func (s *Stmt) grabOrReclaim(need, chunk int64) (int64, error) {
	got, err := s.grabLocked(need, chunk)
	if err == nil || !s.pool.spares.ever.Load() {
		return got, err
	}
	if errors.Is(err, ErrStatementExceeded) {
		s.mu.Unlock()
		s.reclaimOwn()
		s.mu.Lock()
		got, err = s.grabLocked(need, chunk)
	}
	if errors.Is(err, ErrPoolExhausted) {
		s.mu.Unlock()
		done := s.pool.reclaim()
		s.mu.Lock()
		got, err = s.grabLocked(need, chunk)
		done()
	}
	return got, err
}

// grabLocked is grab without the record of a refusal. The caller holds s.mu.
func (s *Stmt) grabLocked(need, chunk int64) (int64, error) {
	if s.closed {
		// A statement that has finished no longer accounts; nothing is reserved
		// on its behalf, so nothing can leak.
		return need, nil
	}
	// Try the whole chunk first, then only what is needed, so a chunk that
	// would cross a bound never refuses a draw the bound still admits.
	amts := [2]int64{chunk, need}
	tries := amts[:]
	if chunk <= need {
		tries = amts[1:]
	}
	poolShort := false
	for _, amt := range tries {
		nu := s.used + amt
		if s.limit > 0 && nu > s.limit {
			continue
		}
		if nu > s.reserved {
			if !s.pool.tryReserve(nu - s.reserved) {
				poolShort = true
				continue
			}
			s.reserved = nu
		}
		s.used = nu
		s.peak = max(s.peak, nu-s.spare)
		return amt, nil
	}
	if poolShort && (s.limit <= 0 || s.used+need <= s.limit) {
		return 0, ErrPoolExhausted
	}
	return 0, ErrStatementExceeded
}

// giveBack returns n granted bytes, and to the Pool whatever the statement no
// longer needs above its admission reservation.
func (s *Stmt) giveBack(n int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || n <= 0 {
		return
	}
	s.used -= n
	keep := max(s.used, s.floor)
	if s.reserved > keep {
		s.pool.release(s.reserved - keep)
		s.reserved = keep
	}
}

// Close returns every byte the statement reserved. It is idempotent; grabs after
// Close succeed without accounting.
func (s *Stmt) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closeLocked()
}

// closeLocked returns every byte of s and forgets its spares. The caller holds s.mu.
func (s *Stmt) closeLocked() {
	s.closed = true
	s.pool.release(s.reserved)
	s.reserved, s.used, s.spare = 0, 0, 0
	if len(s.spares) > 0 {
		s.pool.spares.remove(s.spares)
		s.spares = nil
	}
}

// Finish closes the statement, like [Stmt.Close], and returns its peak and first
// refusal under the same lock.
func (s *Stmt) Finish() (peak int64, refused error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closeLocked()
	}
	return s.peak, s.refused
}

// Peak returns the highest total of grants the statement held.
func (s *Stmt) Peak() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peak
}

// Used returns the total of grants the statement currently holds.
func (s *Stmt) Used() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}

// Refused returns the first refusal the statement met, or nil.
func (s *Stmt) Refused() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refused
}

// AdmissionWait returns how long [Pool.Begin] waited to admit the statement.
func (s *Stmt) AdmissionWait() time.Duration { return s.admitWait }

// Local is the memory account of one operator, or of one worker of a parallel
// operator. Its zero value is unbound: it counts but reports nothing.
//
// Local is NOT safe for concurrent use; each one belongs to the single goroutine
// that drives its operator.
type Local struct {
	s       *Stmt
	used    int64 // bytes the owner currently holds
	granted int64 // bytes drawn from s
	limit   int64 // used may grow to limit without a draw
}

// Bind returns any grant the Local holds and attaches it to s. A nil s leaves the
// Local unbound.
func (l *Local) Bind(s *Stmt) {
	l.Close()
	*l = Local{s: s, limit: math.MaxInt64}
	if s != nil {
		l.limit = LocalSlack
	}
}

// Active reports whether the Local is bound to a statement.
func (l *Local) Active() bool { return l.s != nil }

// Used returns the bytes the owner currently holds.
func (l *Local) Used() int64 { return l.used }

// Grow records n more bytes held by the owner. It draws a chunk from the
// statement when the Local's grant is exhausted and returns the statement's
// refusal when the draw fails; the owner then aborts. Grow on an unbound Local
// never fails.
func (l *Local) Grow(n int64) error {
	l.used += n
	if l.used <= l.limit {
		return nil
	}
	return l.draw()
}

// draw is Grow's slow path, taken once per chunk.
func (l *Local) draw() error {
	if l.s == nil {
		return nil
	}
	need := l.used - l.granted
	// The first chunk is need, more than LocalSlack; each later one is the grant so
	// far, up to MaxChunk. The draws grow with the logarithm of the bytes, then with
	// their number divided by MaxChunk.
	chunk := max(min(l.granted, MaxChunk), need)
	got, err := l.s.grab(need, chunk)
	if err != nil {
		return err
	}
	l.granted += got
	l.limit = l.granted
	return nil
}

// TryGrow is [Local.Grow] for memory that the owner can do without: a refusal reports false,
// charges nothing, and is no refusal of the statement.
func (l *Local) TryGrow(n int64) bool {
	if l.used+n > l.limit && l.s != nil {
		need := l.used + n - l.granted
		if !l.s.tryGrab(need) {
			return false
		}
		l.granted += need
		l.limit = l.granted
	}
	l.used += n
	return true
}

// StatementLimit returns the limit of the statement the Local is bound to, 0 for none.
func (l *Local) StatementLimit() int64 {
	if l.s == nil {
		return 0
	}
	return l.s.limit
}

// Shrink records that the owner released n bytes. The grant is kept for reuse
// until [Local.Close].
func (l *Local) Shrink(n int64) { l.used -= n }

// Trim returns to the statement what the Local was granted and does not use.
func (l *Local) Trim() {
	if n := l.granted - max(l.used, 0); l.s != nil && n > 0 {
		l.s.giveBack(n)
		l.granted -= n
		l.limit = max(l.granted, LocalSlack)
	}
}

// Close returns the Local's grant to its statement and zeroes its count. The
// Local stays bound and may grow again.
func (l *Local) Close() {
	if l.s != nil && l.granted > 0 {
		l.s.giveBack(l.granted)
	}
	l.used, l.granted = 0, 0
	if l.s != nil {
		l.limit = LocalSlack
	}
}
