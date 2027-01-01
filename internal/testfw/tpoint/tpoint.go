//go:build gograph_testpoint

package tpoint

import (
	"fmt"
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/crashpoint"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// Action is one behaviour run at every test point hit while installed by
// [Install]. The set of actions is closed: build them with [Yield],
// [FailAt], [Barrier], [Record] and [Last].
type Action interface {
	// validate reports a construction error; Install fails the test on it.
	validate() error
	// bind runs once on the test goroutine, before the hook is installed.
	bind(env *testfw.Env)
	// hit runs at every test point, possibly on many goroutines at once.
	hit(name string)
	// done runs at test end, after the hook is uninstalled.
	done()
}

// Install installs a test-point hook that runs actions, in the given order,
// at every [crashpoint.Breakpoint] hit until the test ends; it then
// uninstalls the hook and releases every [Barrier].
//
// Only one hook may be installed per process: Install panics (from
// [crashpoint.SetHook]) when another is installed, so a test that calls
// Install must not run in parallel with another such test. Install fails the
// test when an action is nil or was built with invalid arguments. Call it on
// the test goroutine.
func Install(t testing.TB, env *testfw.Env, actions ...Action) {
	t.Helper()
	for i, a := range actions {
		if a == nil {
			t.Fatalf("tpoint.Install: action %d is nil", i)
		}
		if err := a.validate(); err != nil {
			t.Fatalf("tpoint.Install: action %d: %v", i, err)
		}
	}
	acts := slices.Clone(actions)
	for _, a := range acts {
		a.bind(env)
	}
	restore := crashpoint.SetHook(func(name string) {
		for _, a := range acts {
			a.hit(name)
		}
	})
	t.Cleanup(func() {
		restore()
		for _, a := range acts {
			a.done()
		}
	})
}

// yield is the [Yield] action.
type yield struct {
	p  float64
	mu sync.Mutex
	r  *rand.Rand // from env.Fork in bind; guarded by mu
}

// Yield returns an action that calls runtime.Gosched at a test point with
// probability p, drawn from a generator derived from the test's Env by
// [testfw.Env.Fork] when installed. The sequence of decisions is
// reproducible for a given seed and a given order of hits; the order of hits
// across goroutines is up to the scheduler. p must be in [0, 1].
func Yield(p float64) Action { return &yield{p: p} }

func (y *yield) validate() error {
	if math.IsNaN(y.p) || y.p < 0 || y.p > 1 {
		return fmt.Errorf("Yield probability %v outside [0, 1]", y.p)
	}
	return nil
}

func (y *yield) bind(env *testfw.Env) { y.r = env.Fork() }

func (y *yield) hit(string) {
	if y.decide() {
		runtime.Gosched()
	}
}

// decide draws the next yield decision.
func (y *yield) decide() bool {
	y.mu.Lock()
	defer y.mu.Unlock()
	return y.r.Float64() < y.p
}

func (y *yield) done() {}

// failAt is the [FailAt] action.
type failAt struct {
	name string
	n    int64
	fn   func()
	hits atomic.Int64
}

// FailAt returns an action that calls fn on the n-th hit of the test point
// name (n counts from 1) and on no other hit. fn runs on the goroutine that
// reached the point, inside the production code path; a fault-injecting
// wrapper uses it to arm the failure of its next I/O operation.
func FailAt(name string, n int, fn func()) Action {
	return &failAt{name: name, n: int64(n), fn: fn}
}

func (f *failAt) validate() error {
	switch {
	case f.name == "":
		return fmt.Errorf("FailAt: empty test point name")
	case f.n < 1:
		return fmt.Errorf("FailAt %q: hit number %d below 1", f.name, f.n)
	case f.fn == nil:
		return fmt.Errorf("FailAt %q: nil function", f.name)
	}
	return nil
}

func (f *failAt) bind(*testfw.Env) {}

func (f *failAt) hit(name string) {
	if name == f.name && f.hits.Add(1) == f.n {
		f.fn()
	}
}

func (f *failAt) done() {}

// BarrierPoint is the action returned by [Barrier]. It is safe for
// concurrent use.
type BarrierPoint struct {
	name        string
	reached     chan struct{}
	reachedOnce sync.Once
	release     chan struct{}
	releaseOnce sync.Once
}

// Barrier returns an action that blocks every goroutine reaching the test
// point name until [BarrierPoint.Release] is called; later hits pass. The
// test end releases it too, so a failing test leaves no goroutine blocked.
// The goroutine that calls Release must not be one that reaches the point.
func Barrier(name string) *BarrierPoint {
	return &BarrierPoint{name: name, reached: make(chan struct{}), release: make(chan struct{})}
}

// Reached returns a channel closed when the first goroutine reaches the
// point.
func (b *BarrierPoint) Reached() <-chan struct{} { return b.reached }

// Release unblocks every goroutine held at the point and lets later hits
// pass. It is idempotent.
func (b *BarrierPoint) Release() { b.releaseOnce.Do(func() { close(b.release) }) }

func (b *BarrierPoint) validate() error {
	if b.name == "" {
		return fmt.Errorf("Barrier: empty test point name")
	}
	return nil
}

func (b *BarrierPoint) bind(*testfw.Env) {}

func (b *BarrierPoint) hit(name string) {
	if name != b.name {
		return
	}
	b.reachedOnce.Do(func() { close(b.reached) })
	<-b.release
}

func (b *BarrierPoint) done() { b.Release() }

// Recorder is the action returned by [Record]. It is safe for concurrent
// use.
type Recorder struct {
	mu    sync.Mutex
	names []string // guarded by mu
}

// Record returns an action that appends the name of every test point hit,
// in the order the hits took the recorder's lock. It keeps every hit for the
// test's duration.
func Record() *Recorder { return &Recorder{} }

// Names returns a copy of the names recorded so far, oldest first.
func (r *Recorder) Names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.names)
}

func (r *Recorder) validate() error { return nil }

func (r *Recorder) bind(*testfw.Env) {}

func (r *Recorder) hit(name string) {
	r.mu.Lock()
	r.names = append(r.names, name)
	r.mu.Unlock()
}

func (r *Recorder) done() {}

// LastHit is the action returned by [Last]. It is safe for concurrent use.
type LastHit struct {
	mu   sync.Mutex
	name string // guarded by mu
}

// Last returns an action that keeps the name of the most recent test point
// hit. The hook is process-wide, so "most recent" spans every goroutine: the
// value is deterministic only for a single-writer flow, where one goroutine
// reaches the points of interest.
func Last() *LastHit { return &LastHit{} }

// Name returns the most recently hit test point, or "" before the first
// hit.
func (l *LastHit) Name() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.name
}

func (l *LastHit) validate() error { return nil }

func (l *LastHit) bind(*testfw.Env) {}

func (l *LastHit) hit(name string) {
	l.mu.Lock()
	l.name = name
	l.mu.Unlock()
}

func (l *LastHit) done() {}
