package cypher

// csr_pair_cache_flight_test.go — the waiting half of the shared-build
// contract of [csrPairCache] (rmp #3287): a cancelled waiter leaves without
// stopping the build, a failed or aborted build is shared as an error and
// never filed, and no waiter is left blocked.
//
// Layer: short.

import (
	"context"
	"errors"
	"sync"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
)

// fixedTopo is a topology bound that never moves.
type fixedTopo uint64

func (f fixedTopo) TopoCommitTS() uint64 { return uint64(f) }

// gatedBuild is a pair build that blocks until release is closed, counts its
// runs, and returns err when set.
type gatedBuild struct {
	started chan struct{}
	release chan struct{}
	key     csrPairKey
	err     error
	panics  bool
	mu      sync.Mutex
	runs    int
}

func newGatedBuild(key csrPairKey) *gatedBuild {
	return &gatedBuild{started: make(chan struct{}, 1), release: make(chan struct{}), key: key}
}

func (b *gatedBuild) build() (*csr.CSR[float64], *csr.CSR[float64], csrPairKey, error) {
	b.mu.Lock()
	b.runs++
	b.mu.Unlock()
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-b.release
	if b.panics {
		panic("gated build panics")
	}
	if b.err != nil {
		return nil, nil, csrPairKey{}, b.err
	}
	f := &csr.CSR[float64]{}
	r := f.BuildReverse()
	return f, r, b.key, nil
}

func (b *gatedBuild) runCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.runs
}

// pairOutcome is what one loadOrBuild call returned.
type pairOutcome struct {
	fwd *csr.CSR[float64]
	at  csrPairKey
	err error
}

// leadAndJoin starts a leader on b, waits until its build runs, then starts
// one waiter per context and returns once every waiter has joined the flight.
// The leader recovers a panic from the build so the test can observe it;
// recovering is the test's business, never the cache's.
func leadAndJoin(
	t *testing.T, cache *csrPairCache, key csrPairKey, b *gatedBuild, ctxs []context.Context,
) (leader <-chan pairOutcome, leaderPanic <-chan any, waiters []chan pairOutcome) {
	t.Helper()
	var joined sync.WaitGroup
	joined.Add(len(ctxs))
	cache.onFlightJoin = joined.Done

	lc := make(chan pairOutcome, 1)
	pc := make(chan any, 1)
	go func() {
		defer func() { pc <- recover() }()
		f, _, _, at, err := cache.loadOrBuild(context.Background(), key, fixedTopo(0), b.build)
		lc <- pairOutcome{f, at, err}
	}()
	<-b.started
	for _, ctx := range ctxs {
		ch := make(chan pairOutcome, 1)
		waiters = append(waiters, ch)
		go func() {
			f, _, _, at, err := cache.loadOrBuild(ctx, key, fixedTopo(0), b.build)
			ch <- pairOutcome{f, at, err}
		}()
	}
	joined.Wait()
	return lc, pc, waiters
}

var flightKey = csrPairKey{epoch: 3, startTS: 7, versioned: true}

// TestCSRPairCache_CancelledWaiterLeavesBuildRunning: a waiter whose context
// is cancelled returns its context error at once, while the build it left
// still completes and serves the leader and the remaining waiter.
func TestCSRPairCache_CancelledWaiterLeavesBuildRunning(t *testing.T) {
	defer goleak.VerifyNone(t)
	cache := newCSRPairCache()
	b := newGatedBuild(flightKey)
	cancelled, cancel := context.WithCancel(context.Background())
	leader, leaderPanic, waiters := leadAndJoin(t, cache, flightKey, b, []context.Context{cancelled, context.Background()})

	cancel()
	// The build is still gated, so this returns only if waiting honours ctx.
	if got := <-waiters[0]; !errors.Is(got.err, context.Canceled) || got.fwd != nil {
		t.Fatalf("cancelled waiter returned (%v, %v), want (nil, context.Canceled)", got.fwd, got.err)
	}

	close(b.release)
	lead := <-leader
	if p := <-leaderPanic; p != nil || lead.err != nil || lead.fwd == nil {
		t.Fatalf("leader: panic %v, err %v, fwd %v", p, lead.err, lead.fwd)
	}
	if got := <-waiters[1]; got.err != nil || got.fwd != lead.fwd || got.at != flightKey {
		t.Fatalf("remaining waiter got (%p, %+v, %v), want the leader's pair %p", got.fwd, got.at, got.err, lead.fwd)
	}
	if got := b.runCount(); got != 1 {
		t.Fatalf("build ran %d times, want 1", got)
	}
	if f, _, _, ok := cache.get(flightKey, fixedTopo(0)); !ok || f != lead.fwd {
		t.Fatalf("the completed build was not filed (ok %v)", ok)
	}
}

// TestCSRPairCache_FailedBuildSharedAndNotCached: a build error reaches the
// leader and every waiter, nothing is filed, and the next miss builds again.
func TestCSRPairCache_FailedBuildSharedAndNotCached(t *testing.T) {
	defer goleak.VerifyNone(t)
	cache := newCSRPairCache()
	errBoom := errors.New("boom")
	b := newGatedBuild(flightKey)
	b.err = errBoom
	leader, leaderPanic, waiters := leadAndJoin(t, cache, flightKey, b,
		[]context.Context{context.Background(), context.Background()})
	close(b.release)

	if got := <-leader; !errors.Is(got.err, errBoom) || got.fwd != nil {
		t.Fatalf("leader returned (%v, %v), want (nil, boom)", got.fwd, got.err)
	}
	if p := <-leaderPanic; p != nil {
		t.Fatalf("leader panicked: %v", p)
	}
	for i, w := range waiters {
		if got := <-w; !errors.Is(got.err, errBoom) || got.fwd != nil {
			t.Fatalf("waiter %d returned (%v, %v), want (nil, boom)", i, got.fwd, got.err)
		}
	}
	if got := b.runCount(); got != 1 {
		t.Fatalf("failed build ran %d times, want 1 (waiters must share the failure)", got)
	}
	if _, _, _, ok := cache.get(flightKey, fixedTopo(0)); ok {
		t.Fatal("a failed build was cached")
	}

	retry := newGatedBuild(flightKey)
	close(retry.release)
	f, _, _, _, err := cache.loadOrBuild(context.Background(), flightKey, fixedTopo(0), retry.build)
	if err != nil || f == nil || retry.runCount() != 1 {
		t.Fatalf("the miss after a failure did not build: fwd %v err %v runs %d", f, err, retry.runCount())
	}
}

// TestCSRPairCache_PanickingBuildWakesWaiters: a build that panics wakes its
// waiters with errCSRPairBuildAborted, the panic still reaches the leader's
// goroutine, and the slot is free for the next miss.
func TestCSRPairCache_PanickingBuildWakesWaiters(t *testing.T) {
	defer goleak.VerifyNone(t)
	cache := newCSRPairCache()
	b := newGatedBuild(flightKey)
	b.panics = true
	_, leaderPanic, waiters := leadAndJoin(t, cache, flightKey, b, []context.Context{context.Background()})
	close(b.release)

	if p := <-leaderPanic; p == nil {
		t.Fatal("the build's panic did not reach the leader")
	}
	if got := <-waiters[0]; !errors.Is(got.err, errCSRPairBuildAborted) {
		t.Fatalf("waiter returned %v, want errCSRPairBuildAborted", got.err)
	}
	cache.mu.Lock()
	fl, valid := cache.flight, cache.valid
	cache.mu.Unlock()
	if fl != nil || valid {
		t.Fatalf("aborted build left flight %v / valid entry %v", fl, valid)
	}
}

// TestCSRPairCache_ColumnBuildSharedErrorNotFiled: concurrent column requests
// for one pair share one build, and a failed column build is shared as an
// error and not filed.
func TestCSRPairCache_ColumnBuildSharedErrorNotFiled(t *testing.T) {
	defer goleak.VerifyNone(t)
	cache := newCSRPairCache()
	f := &csr.CSR[float64]{}
	cache.put(flightKey, f, f.BuildReverse())

	errBoom := errors.New("boom")
	const waiters = 3
	var joined sync.WaitGroup
	joined.Add(waiters)
	cache.onFlightJoin = joined.Done
	started, release := make(chan struct{}), make(chan struct{})
	var runs int
	build := func() (*exec.RelTypeColumn, error) {
		runs++ // only the leader runs it, so no lock is needed; -race checks that claim
		close(started)
		<-release
		return nil, errBoom
	}
	errs := make(chan error, waiters+1)
	go func() { _, _, err := cache.columnFor(context.Background(), flightKey, build); errs <- err }()
	<-started
	for i := 0; i < waiters; i++ {
		go func() { _, _, err := cache.columnFor(context.Background(), flightKey, build); errs <- err }()
	}
	joined.Wait()
	close(release)
	for i := 0; i < waiters+1; i++ {
		if err := <-errs; !errors.Is(err, errBoom) {
			t.Fatalf("column request %d returned %v, want boom", i, err)
		}
	}
	if runs != 1 {
		t.Fatalf("column build ran %d times, want 1", runs)
	}
	if _, _, col, _, ok := cache.getWithColumn(flightKey, fixedTopo(0)); !ok || col != nil {
		t.Fatalf("a failed column build was filed (ok %v, col %v)", ok, col)
	}
}
