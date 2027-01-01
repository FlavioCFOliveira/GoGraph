package oracle

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/sourceconf"
	"github.com/FlavioCFOliveira/GoGraph/search"
)

// Refusal is one input an entry point must refuse with a sentinel.
type Refusal struct {
	Name string
	Run  func() error
	Want error
}

// Errors is the error contract of one entry point, bound to a valid input except
// where a field says otherwise. A nil field is not checked. [Errors.Check] runs
// it.
type Errors struct {
	// Name names the entry point.
	Name string
	// Ctx calls the entry point with ctx: it must succeed with a live context
	// and fail with context.Canceled under a cancelled one.
	Ctx func(ctx context.Context) error
	// Terminal calls the entry point on an input it refuses with
	// TerminalErr (a cycle, a negative cycle, …): under a cancelled context
	// the cancellation must be reported instead.
	Terminal    func(ctx context.Context) error
	TerminalErr error
	// Budget calls a budgeted entry point: a nil account must give
	// search.ErrNoBudget, and every limit too small an error wrapping
	// memtrack.ErrPoolExhausted with the account empty again afterwards.
	Budget func(ctx context.Context, budget *memtrack.Account) error
	// Projection calls a store entry point with proj: an undeclared value
	// must give search.ErrProjection.
	Projection func(ctx context.Context, proj search.Projection) error
	// Revoked calls a store or cursor entry point whose source reports a
	// revoked snapshot: it must fail with mvcc.ErrSnapshotTooOld.
	Revoked func(ctx context.Context) error
	// Refused lists invalid inputs, such as non-finite weights, and their
	// sentinels.
	Refused []Refusal
}

// Check verifies the contract. Every error is matched with errors.Is.
func (e *Errors) Check(t testing.TB) {
	t.Helper()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	want := func(what string, err, sentinel error) {
		t.Helper()
		if !errors.Is(err, sentinel) {
			t.Errorf("%s: %s: error %v, want %v", e.Name, what, err, sentinel)
		}
	}
	if e.Ctx != nil {
		if err := e.Ctx(context.Background()); err != nil {
			t.Errorf("%s: a valid input is refused: %v", e.Name, err)
		}
		want("cancelled context", e.Ctx(cancelled), context.Canceled)
	}
	if e.Terminal != nil {
		want("terminal input", e.Terminal(context.Background()), e.TerminalErr)
		want("terminal input under a cancelled context", e.Terminal(cancelled), context.Canceled)
	}
	if e.Budget != nil {
		want("nil budget", e.Budget(context.Background(), nil), search.ErrNoBudget)
		if err := checkBudget(t, e.Budget); err != nil {
			t.Errorf("%s: %v", e.Name, err)
		}
	}
	if e.Projection != nil {
		want("undeclared projection", e.Projection(context.Background(), search.Projection(math.MaxUint8)), search.ErrProjection)
	}
	if e.Revoked != nil {
		want("revoked snapshot", e.Revoked(context.Background()), mvcc.ErrSnapshotTooOld)
	}
	for _, r := range e.Refused {
		want(r.Name, r.Run(), r.Want)
	}
}

// checkBudget runs an entry point under limits doubling from one byte until it
// succeeds and then bisects to the smallest sufficient limit, so refusals occur
// at different reservations. Every refusal must wrap memtrack.ErrPoolExhausted
// and every run must leave the account empty.
func checkBudget(t testing.TB, run func(context.Context, *memtrack.Account) error) error {
	t.Helper()
	try := func(limit int64) (ok bool, err error) {
		acct := NewAccount(t, limit)
		err = run(context.Background(), acct)
		if used := acct.Used(); used != 0 {
			return false, fmt.Errorf("limit %d: %d bytes still reserved after the call (error %w)", limit, used, orNone(err))
		}
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, memtrack.ErrPoolExhausted) {
			return false, fmt.Errorf("limit %d: error %w, want memtrack.ErrPoolExhausted", limit, err)
		}
		return false, nil
	}
	low, high := int64(0), int64(1)
	for ; ; low, high = high, 2*high {
		ok, err := try(high)
		if err != nil {
			return err
		}
		if ok {
			break
		}
		if high > 1<<40 {
			return fmt.Errorf("refused even with %d bytes", high)
		}
	}
	if low == 0 {
		return errors.New("succeeds with one byte of memory: nothing is reserved")
	}
	for high-low > 1 {
		mid := low + (high-low)/2
		ok, err := try(mid)
		if err != nil {
			return err
		}
		if ok {
			high = mid
		} else {
			low = mid
		}
	}
	return nil
}

// errNone stands for a nil error in a message that wraps one.
var errNone = errors.New("none")

func orNone(err error) error {
	if err == nil {
		return errNone
	}
	return err
}

// ---------------------------------------------------------------------------
// Bounded work after a cancellation.

// Granularity is how much work an algorithm may still do after its context is
// cancelled: Steps units of Unit.
type Granularity struct {
	Unit  string
	Steps int
}

// Bound returns the largest number of node expansions after a cancellation when
// one unit expands at most perUnit nodes.
func (g Granularity) Bound(perUnit int) int { return g.Steps * perUnit }

// GranularityOf returns the documented cancellation granularity of an algorithm
// family. It panics on an unknown name; the names are those of the cases below.
func GranularityOf(family string) Granularity {
	switch family {
	case "bfs", "extern-bfs":
		return Granularity{"level", 1}
	case "bfs-do": // one direction-switch step, or 4096 ids of a bottom-up scan
		return Granularity{"level", 1}
	case "bibfs":
		return Granularity{"frontier alternation", 1}
	case "dfs", "dijkstra", "astar", "bidijkstra", "prim", "bellman-ford", "johnson-potentials",
		"hierholzer", "kcore", "ppr-push", "kshortest-loopless", "triangles", "push-relabel",
		"tarjan", "kruskal":
		return Granularity{"pop or step", 4096}
	case "dinic": // per phase, and every 4096 steps of its depth-first search
		return Granularity{"pop or step", 4096}
	case "floyd-warshall", "transitive-closure":
		return Granularity{"pivot", 1}
	case "dijkstra-apsp", "johnson", "brandes", "weighted-brandes":
		return Granularity{"source", 1}
	case "closeness", "harmonic":
		return Granularity{"source", 1024}
	case "leiden":
		return Granularity{"pass", 1}
	case "pagerank", "extern-pagerank", "eigenvector", "katz", "label-propagation":
		return Granularity{"iteration", 1}
	case "hopcroft-karp", "stoer-wagner":
		return Granularity{"phase", 1}
	default:
		panic(fmt.Sprintf("oracle: GranularityOf: unknown family %q", family))
	}
}

// CheckSourceCancel cancels a ...Source algorithm from inside its source after
// arcs arcs and verifies that it fails with context.Canceled having started at
// most bound more iterations (one per node expanded). open returns a fresh
// source for each of the two runs: the first, not cancelled, must start more
// than bound iterations after the same point, otherwise the check would prove
// nothing and fails the test: use a larger graph.
func CheckSourceCancel[W any](t testing.TB, open func() search.AdjacencySource[W], arcs, bound int,
	run func(ctx context.Context, src search.AdjacencySource[W]) error,
) {
	t.Helper()
	measure := func(ctx context.Context, cancel context.CancelFunc) (after int, err error) {
		src := sourceconf.Asserting(open())
		at := -1
		calls := func() int { out, in, _, _ := src.Counts(); return out + in }
		src.CancelAfter(arcs, func() { at = calls(); cancel() })
		err = run(ctx, src)
		if at < 0 {
			t.Fatalf("the run read fewer than %d arcs", arcs)
		}
		return calls() - at, err
	}
	full, err := measure(context.Background(), func() {})
	if err != nil {
		t.Fatalf("the run without cancellation failed: %v", err)
	}
	if full <= bound {
		t.Fatalf("vacuous: only %d iterations follow arc %d, the bound is %d; use a larger graph", full, arcs, bound)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	extra, err := measure(ctx, cancel)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled after arc %d: error %v, want context.Canceled", arcs, err)
	}
	if extra > bound {
		t.Errorf("%d iterations after the cancellation, at most %d allowed", extra, bound)
	}
}

// CheckVisitCancel is [CheckSourceCancel] for an algorithm with a visit callback:
// run must call onVisit from inside it. The context is cancelled during visit
// number at, and at most bound visits may follow.
func CheckVisitCancel(t testing.TB, at, bound int, run func(ctx context.Context, onVisit func()) error) {
	t.Helper()
	measure := func(ctx context.Context, cancel context.CancelFunc) (after int, err error) {
		visits := 0
		err = run(ctx, func() {
			visits++
			if visits == at {
				cancel()
			}
		})
		if visits < at {
			t.Fatalf("the run made %d visits, fewer than %d", visits, at)
		}
		return visits - at, err
	}
	full, err := measure(context.Background(), func() {})
	if err != nil {
		t.Fatalf("the run without cancellation failed: %v", err)
	}
	if full <= bound {
		t.Fatalf("vacuous: only %d visits follow visit %d, the bound is %d; use a larger graph", full, at, bound)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	extra, err := measure(ctx, cancel)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled at visit %d: error %v, want context.Canceled", at, err)
	}
	if extra > bound {
		t.Errorf("%d visits after the cancellation, at most %d allowed", extra, bound)
	}
}

// PollContext is a context that counts the calls of its Err method and is
// cancelled by one of them. It measures how often an algorithm without a source
// or a callback polls its context. It is safe for concurrent use, but an
// algorithm that derives a child context polls the child, not this one: use it
// for serial entry points.
type PollContext struct {
	context.Context //nolint:containedctx // the type is itself a context, which embeds its parent
	at              int64
	polls           atomic.Int64
	once            sync.Once
	done            chan struct{}
}

// NewPollContext returns a context whose at-th Err call, and every later one,
// reports context.Canceled; at ≤ 0 never cancels.
func NewPollContext(at int) *PollContext {
	return &PollContext{Context: context.Background(), at: int64(at), done: make(chan struct{})}
}

// Polls returns the number of Err calls so far.
func (c *PollContext) Polls() int { return int(c.polls.Load()) }

// Done returns a channel closed by the cancelling Err call.
func (c *PollContext) Done() <-chan struct{} { return c.done }

// Err counts the call and reports context.Canceled from the at-th on.
func (c *PollContext) Err() error {
	if n := c.polls.Add(1); c.at <= 0 || n < c.at {
		return nil
	}
	c.once.Do(func() { close(c.done) })
	return context.Canceled
}

// CheckPolls verifies the cancellation granularity of a serial entry point by
// counting polls of its context: a full run must poll at least minPolls times
// (its units of work divided by [Granularity] Steps), and a run cancelled at the
// first, a middle or the last of those polls must fail with context.Canceled
// without polling again.
func CheckPolls(t testing.TB, minPolls int, run func(ctx context.Context) error) {
	t.Helper()
	full := NewPollContext(0)
	if err := run(full); err != nil {
		t.Fatalf("the run without cancellation failed: %v", err)
	}
	n := full.Polls()
	if n < max(1, minPolls) {
		t.Errorf("the context was polled %d times, want at least %d", n, max(1, minPolls))
	}
	if n == 0 {
		return
	}
	for _, at := range []int{1, (n + 1) / 2, n} {
		ctx := NewPollContext(at)
		if err := run(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled at poll %d of %d: error %v, want context.Canceled", at, n, err)
		}
		if got := ctx.Polls(); got != at {
			t.Errorf("cancelled at poll %d of %d: polled %d times", at, n, got)
		}
	}
}
