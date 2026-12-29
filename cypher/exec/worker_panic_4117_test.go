package exec

// worker_panic_4117_test.go: a panic in any worker of a parallel leaf reaches the goroutine
// that reads the leaf, and Close neither hangs nor panics (rmp #4117).

import (
	"context"
	"errors"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/readfail"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// faultyView counts how often the workers of a leaf look at their context, which they do for
// each morsel, and calls fault at look number at.
type faultyView struct {
	looks atomic.Int64
	at    int64
	fault func()
	hit   atomic.Bool
}

func (v *faultyView) Err() error {
	if onWorker() && v.looks.Add(1) == v.at {
		v.hit.Store(true)
		v.fault()
	}
	return nil
}

// onWorker reports whether it runs on a worker of a parallel leaf.
func onWorker() bool {
	pc := make([]uintptr, 64)
	frames := runtime.CallersFrames(pc[:runtime.Callers(1, pc)])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, "(*panicTrap).run") {
			return true
		}
		if !more {
			return false
		}
	}
}

// rangedSource is a node source that is scanned by id ranges.
type rangedSource struct {
	nodeWalker
	ps PagedSource
}

func (s rangedSource) PagedNodeRanges(context.Context) (*PagedNodeRanges, error) {
	return NewPagedNodeRanges(s.ps), nil
}

// faultyWalker panics in the walk of a worker, which is the feeder's, at node at.
type faultyWalker struct {
	*budgetIDWalker
	at graph.NodeID
}

func (w faultyWalker) WalkNodeIDs(fn func(graph.NodeID) bool) {
	w.budgetIDWalker.WalkNodeIDs(func(id graph.NodeID) bool {
		if id == w.at && onWorker() {
			panic("in the feeder")
		}
		return fn(id)
	})
}

// readAll reads op to its end and closes it twice. It returns what left Next as a panic.
func readAll(ctx context.Context, t *testing.T, op Operator) (rows int, caught any, err error) {
	t.Helper()
	defer func() {
		if cerr := errors.Join(op.Close(), op.Close()); cerr != nil {
			t.Errorf("Close: %v", cerr)
		}
	}()
	defer func() { caught = recover() }()
	if err := op.Init(ctx); err != nil {
		return 0, nil, err
	}
	var row Row
	for {
		ok, err := op.Next(&row)
		if !ok || err != nil {
			return rows, nil, err
		}
		rows++
	}
}

func TestWorkerPanicReachesTheReader_4117(t *testing.T) {
	env := testfw.Begin(t)
	env.SetGOMAXPROCS(4)
	const nodes, morsel = 3000, 64
	tree := newTreeGraph(t, nodes, nil, nil)
	ids := make([]graph.NodeID, len(tree.ids))
	for i, id := range tree.ids {
		ids[i] = graph.NodeID(id)
	}
	collected := &budgetIDWalker{ids: ids}
	project := func(m []graph.NodeID) (Operator, error) {
		return NewAllNodesScan(&budgetIDWalker{ids: m}), nil
	}
	aggInput := func(m []graph.NodeID) (Operator, error) {
		rows := make([]Row, len(m))
		for i, id := range m {
			rows[i] = Row{expr.IntegerValue(int64(id) % 10), expr.IntegerValue(int64(id))}
		}
		return &aggRowSlice{rows: rows}, nil
	}
	leaves := map[string]struct {
		rows int
		make func(src nodeWalker) Operator
	}{
		"projection": {nodes, func(src nodeWalker) Operator { return NewParallelScanProject(src, project, morsel, nil) }},
		"window": {nodes, func(src nodeWalker) Operator {
			return NewParallelScanProject(src, project, morsel, nil).WithStreamWindow()
		}},
		"count": {1, func(src nodeWalker) Operator { return NewParallelCountScan(src, morsel, nil) }},
		"aggregate": {10, func(src nodeWalker) Operator {
			return NewParallelAggregateScan(src, aggInput, 1, []AggReducerKind{ReduceMin}, morsel, nil)
		}},
	}
	sources := map[string]nodeWalker{"collected": collected, "ranges": rangedSource{collected, tree.ps}}
	run := func(t *testing.T, op Operator, v *faultyView) (int, any, error) {
		t.Helper()
		ctx := new(readfail.Statement).Bind(t.Context(), v)
		return readAll(ctx, t, op)
	}
	for leaf, l := range leaves {
		for from, src := range sources {
			whole := &faultyView{}
			if rows, caught, err := run(t, l.make(src), whole); rows != l.rows || caught != nil || err != nil {
				t.Fatalf("%s, %s: %d rows, panic %v, error %v", leaf, from, rows, caught, err)
			}
			looks := whole.looks.Load()
			if looks < 10 {
				t.Fatalf("%s, %s: the workers looked at their context %d times", leaf, from, looks)
			}
			for _, at := range []int64{1, looks / 2, looks} {
				v := &faultyView{at: at, fault: func() { panic("in a worker") }}
				rows, caught, err := run(t, l.make(src), v)
				p, ok := caught.(*WorkerPanic)
				if !v.hit.Load() || !ok || p.Value != "in a worker" || p.String() != "in a worker" {
					t.Errorf("%s, %s, look %d of %d: %d rows, panic %v, error %v", leaf, from, at, looks, rows, caught, err)
				} else if !strings.Contains(string(p.Stack), "(*faultyView).Err") {
					t.Errorf("%s, %s: not the stack of the worker:\n%s", leaf, from, p.Stack)
				}
			}
			if _, caught, err := run(t, l.make(src), &faultyView{at: looks / 2, fault: runtime.Goexit}); caught == nil {
				t.Errorf("%s, %s: a worker that ended early went unseen, error %v", leaf, from, err)
			}

			// Nobody reads the leaf after the panic.
			v := &faultyView{at: 1, fault: func() { panic("in a worker") }}
			op := l.make(src)
			if err := op.Init(new(readfail.Statement).Bind(t.Context(), v)); err != nil {
				t.Fatal(err)
			}
			for !v.hit.Load() {
				runtime.Gosched()
			}
			if err := op.Close(); err != nil {
				t.Errorf("%s, %s: Close after an unread panic: %v", leaf, from, err)
			}
		}
	}
	for _, at := range []graph.NodeID{ids[0], ids[nodes/2], ids[nodes-1]} {
		op := leaves["window"].make(faultyWalker{collected, at})
		rows, caught, err := readAll(t.Context(), t, op)
		if p, ok := caught.(*WorkerPanic); !ok || p.Value != "in the feeder" {
			t.Errorf("feeder at node %d: %d rows, panic %v, error %v", at, rows, caught, err)
		}
	}
}

// TestWorkerPanicBeforeTheErrorOfAStoppedSibling_4117: the worker of the first morsel is stopped
// because the one of the second panicked. The reader gets the panic, not the cancellation.
func TestWorkerPanicBeforeTheErrorOfAStoppedSibling_4117(t *testing.T) {
	env := testfw.Begin(t)
	env.SetGOMAXPROCS(4)
	const morsel = 16
	for range 12 { // the reader finds both, and select takes either
		died := make(chan struct{})
		op := NewParallelScanProject(newBudgetIDWalker(20*morsel), func(m []graph.NodeID) (Operator, error) {
			switch m[0] {
			case 0:
				<-died
				time.Sleep(time.Millisecond) // until the stop
			case morsel:
				defer close(died)
				panic("in a worker")
			}
			return NewAllNodesScan(&budgetIDWalker{ids: m}), nil
		}, morsel, nil).WithStreamWindow()
		late := &lateReader{Operator: op, wait: func() { <-died; time.Sleep(3 * time.Millisecond) }}
		if rows, caught, err := readAll(t.Context(), t, late); caught == nil {
			t.Fatalf("%d rows, error %v; want the panic", rows, err)
		}
	}
}

// lateReader waits before each row it reads.
type lateReader struct {
	Operator
	wait func()
}

func (l *lateReader) Next(out *Row) (bool, error) {
	l.wait()
	return l.Operator.Next(out)
}

// failingWalker is a walk that ends at node at because a read failed: the failure is only
// recorded, as in the store.
type failingWalker struct {
	*budgetIDWalker
	at     graph.NodeID
	failed atomic.Bool
}

func (w *failingWalker) WalkNodeIDs(fn func(graph.NodeID) bool) {
	w.budgetIDWalker.WalkNodeIDs(func(id graph.NodeID) bool {
		if id == w.at {
			time.Sleep(time.Millisecond) // the reader has all the rows before
			w.failed.Store(true)
			return false
		}
		return fn(id)
	})
}

var errRead = errors.New("read failed")

func (w *failingWalker) Err() error {
	if w.failed.Load() {
		return errRead
	}
	return nil
}

// TestStoppedLeafIsNotComplete_4117: what the workers had when the context ended is not reported
// as the result.
func TestStoppedLeafIsNotComplete_4117(t *testing.T) {
	env := testfw.Begin(t)
	env.SetGOMAXPROCS(4)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	v := &faultyView{at: 40, fault: cancel}
	count := NewParallelCountScan(newBudgetIDWalker(3000), 16, nil)
	if rows, caught, err := readAll(new(readfail.Statement).Bind(ctx, v), t, count); rows != 0 || caught != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("count: %d rows, panic %v, error %v", rows, caught, err)
	}
	w := &failingWalker{budgetIDWalker: newBudgetIDWalker(3000), at: 160}
	window := NewParallelScanProject(w, func(m []graph.NodeID) (Operator, error) {
		return NewAllNodesScan(&budgetIDWalker{ids: m}), nil
	}, 16, nil).WithStreamWindow()
	if rows, caught, err := readAll(new(readfail.Statement).Bind(t.Context(), w), t, window); caught != nil || !errors.Is(err, errRead) {
		t.Errorf("window: %d rows, panic %v, error %v", rows, caught, err)
	}
}

// panickyMetrics is a metrics backend of the host that panics.
type panickyMetrics struct{}

func (panickyMetrics) IncCounter(string, uint64)            { panic("metrics backend") }
func (panickyMetrics) SetGauge(string, float64)             {}
func (panickyMetrics) ObserveLatency(string, time.Duration) {}

// TestWorkerPanicWithPanickyMetrics_4117: the counter of the panics is the host's code too, and
// a panic of it does not end the process nor hide the first one.
func TestWorkerPanicWithPanickyMetrics_4117(t *testing.T) {
	testfw.Begin(t) // serial: the backend is global
	metrics.SetBackend(panickyMetrics{})
	defer metrics.SetBackend(nil)
	ctx, cancel := context.WithCancel(t.Context())
	trap, done := newPanicTrap(cancel), make(chan struct{})
	go func() {
		defer close(done)
		trap.run(ctx, pprof.Labels(), func(context.Context) { panic("worker") })
	}()
	<-done
	defer func() {
		if p, ok := recover().(*WorkerPanic); !ok || p.Value != "worker" || ctx.Err() == nil {
			t.Errorf("the reader got %v, siblings stopped: %v", p, ctx.Err() != nil)
		}
	}()
	trap.rethrow()
	t.Error("no panic reached the reader")
}
