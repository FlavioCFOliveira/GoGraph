package memtrack

import (
	"sync"
	"sync/atomic"
)

// Spare is memory that a statement can do without: an operator keeps something in it only to
// save work (rmp #4143). It is charged to the statement and to the pool like any other memory,
// with these differences, so that nothing fails or waits because something was kept:
//
//   - a refusal is an answer, not an error, and leaves no trace on the statement;
//   - before the limit of its statement refuses memory, the spares of the statement are given up,
//     and before the pool refuses a draw, a reservation of an [Account] or an admission, or lets
//     one wait, those of EVERY statement. The draw is then tried again. A spare that was given
//     up grants nothing more;
//   - it is no part of the peak of the statement, which its next admission reserves, and it is
//     taken only while at least half of the pool is left and no statement waits for admission.
//
// # Locks
//
// In this order: the reclaim of the pool, the locks of the owner, Spare.mu, Stmt.mu, Pool.mu and
// the registry. Whoever reclaims holds none of the others, and an owner never draws needed memory
// under a lock that its function of [Spare.OnGiveUp] takes. Two statements that reclaim at once
// do it one after the other; the second finds the memory free. The registry of the pool is locked
// when a spare takes its first byte, when a statement that has one ends, and in a reclaim: never by
// a draw that succeeds.
//
// A Spare is safe for concurrent use.
type Spare struct {
	s     *Stmt // nil without an account: only limit holds then
	limit int64

	mu     sync.Mutex
	used   int64
	giveUp []func()
	listed bool // in the registry of the pool, or was
	gone   bool
}

// spareRegistry holds the spares that hold memory of a pool. Its zero value is ready.
type spareRegistry struct {
	ever    atomic.Bool  // there was one: a pool without any skips all of this
	claims  atomic.Int64 // reclaims under way: no spare takes memory
	reclaim sync.Mutex   // held by one reclaim at a time, before any other lock
	mu      sync.Mutex   // guards list
	list    map[*Spare]struct{}
}

func (r *spareRegistry) add(p *Spare) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.list == nil {
		r.list = make(map[*Spare]struct{})
	}
	r.list[p] = struct{}{}
	r.ever.Store(true)
}

func (r *spareRegistry) remove(ps []*Spare) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, p := range ps {
		delete(r.list, p)
	}
}

func (r *spareRegistry) take() map[*Spare]struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	l := r.list
	r.list = nil
	return l
}

// reclaim takes back the spare memory of every statement. No spare takes memory of the pool until the
// returned function is called, so that what was freed is there for the caller. The caller holds no lock.
//
// A spare that takes memory at the same time is either in the registry, and waits in [Spare.end] until
// it has done so, or it enters the registry later and then sees the claim ([Stmt.grabSpare]).
func (p *Pool) reclaim() (done func()) {
	r := &p.spares
	r.claims.Add(1)
	r.reclaim.Lock()
	defer r.reclaim.Unlock()
	for sp := range r.take() {
		sp.end()
	}
	return func() { r.claims.Add(-1) }
}

// reclaimOwn takes back the spare memory of s. The caller holds no lock. It waits for a reclaim of the
// pool that is under way, which may be giving up the same memory.
func (s *Stmt) reclaimOwn() {
	r := &s.pool.spares
	r.reclaim.Lock()
	defer r.reclaim.Unlock()
	s.mu.Lock()
	spares := s.spares
	s.spares = nil
	s.mu.Unlock()
	if len(spares) == 0 {
		return
	}
	r.remove(spares)
	for _, p := range spares {
		p.end()
	}
}

// NewSpare returns spare memory of s, which may be nil, of at most limit bytes and, when s has a
// limit, at most that limit divided by share.
func NewSpare(s *Stmt, limit, share int64) *Spare {
	if s != nil && s.limit > 0 {
		limit = min(limit, s.limit/share)
	}
	return &Spare{s: s, limit: limit}
}

// OnGiveUp registers f, which must let go of what its owner holds and [Spare.Release] it. It is
// called at most once, on the goroutine whose draw was refused, of this or of another statement, and
// without a lock of this package but that of the reclaim held: it must not draw memory. When the memory
// was given up already, nothing can be held and f is not called.
func (p *Spare) OnGiveUp(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.gone {
		p.giveUp = append(p.giveUp, f)
	}
}

// Grow takes n bytes and reports whether it could.
func (p *Spare) Grow(n int64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.gone || p.used+n > p.limit {
		return false
	}
	if p.s != nil {
		if !p.listed {
			if !p.s.addSpare(p) {
				return false
			}
			p.listed = true
		}
		if !p.s.grabSpare(n) {
			return false
		}
	}
	p.used += n
	return true
}

// Release gives n bytes back.
func (p *Spare) Release(n int64) {
	if n <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.used -= n
	if p.s != nil {
		p.s.releaseSpare(n)
	}
}

// Used returns the bytes held.
func (p *Spare) Used() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.used
}

// end makes every owner let go of what it holds.
func (p *Spare) end() {
	p.mu.Lock()
	fs := p.giveUp
	p.giveUp, p.gone = nil, true
	p.mu.Unlock()
	for _, f := range fs {
		f()
	}
}

// addSpare enters p in the lists of s and of its pool, and reports false when s has ended.
func (s *Stmt) addSpare(p *Spare) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.spares = append(s.spares, p)
	s.pool.spares.add(p)
	return true
}

// grabSpare takes n bytes for a [Spare] that is in the registry.
func (s *Stmt) grabSpare(n int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	nu := s.used + n
	if s.limit > 0 && nu > s.limit {
		return false
	}
	// In this order: whoever joins the admission queue does so before its claim ends.
	if s.pool.spares.claims.Load() > 0 || s.pool.waiting.Load() > 0 {
		return false
	}
	if more := nu - s.reserved; more > 0 {
		if s.pool.limit > 0 && s.pool.Used()+more > s.pool.limit/2 || !s.pool.tryReserve(more) {
			return false
		}
		s.reserved = nu
	}
	s.used, s.spare = nu, s.spare+n
	return true
}

func (s *Stmt) releaseSpare(n int64) {
	s.mu.Lock()
	if !s.closed {
		s.spare -= n
	}
	s.mu.Unlock()
	s.giveBack(n)
}
