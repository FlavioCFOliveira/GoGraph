package cypher

// worker_panic_4117_test.go: a function of the host that panics in a parallel worker ends the
// statement as it does in the serial plan, and a dropped Result whose close panics ends nothing
// (rmp #4117).

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/funcs"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	cmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// panicAt resolves host.at, which returns its argument and panics on the value at. It is
// declared pure, so that it may run in a worker, and counts the panics that did.
type panicAt struct {
	expr.FunctionRegistry
	at       expr.Value
	onWorker atomic.Int64
}

func (r *panicAt) IsPure(name string) bool { return name == "host.at" }

func (r *panicAt) Resolve(name string) (expr.BuiltinFn, bool) {
	if name != "host.at" {
		return r.FunctionRegistry.Resolve(name)
	}
	return r.hostAt, true
}

func (r *panicAt) hostAt(args []expr.Value) (expr.Value, error) {
	if args[0] == r.at {
		stack := make([]byte, 1<<16)
		if strings.Contains(string(stack[:runtime.Stack(stack, false)]), "exec.(*panicTrap).run") {
			r.onWorker.Add(1)
		}
		panic("the function of the host")
	}
	return args[0], nil
}

func TestWorkerPanicEndsTheStatement_4117(t *testing.T) {
	env := testfw.Begin(t)
	env.SetGOMAXPROCS(4)
	var log bytes.Buffer // written on the goroutine of the statement only
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	const nodes = 2500 // 3 morsels
	g := lpgtest.StringFloat64(t)
	if err := drainAll(NewEngine(g).RunInTx(t.Context(), "UNWIND range(1, 2500) AS i CREATE (:A {v: i})", nil)); err != nil {
		t.Fatal(err)
	}
	horizon := pagedGraphOf(g).Components().Horizon
	for _, q := range []string{
		"MATCH (n:A) RETURN host.at(n.v) AS x",
		"MATCH (n) RETURN n {.v, w: host.at(n.v)} AS x",
		"MATCH (n:A) WHERE host.at(n.v) > 0 RETURN n.v AS x",
		"MATCH (n:A) RETURN min(host.at(n.v)) AS x",
		"MATCH (n:A) RETURN host.at(n.v) % 10 AS k, count(*) AS x",
	} {
		for _, at := range []expr.IntegerValue{1, nodes / 2, nodes} {
			reg := &panicAt{FunctionRegistry: funcs.DefaultRegistry, at: at}
			e := NewEngineWithOptions(g, EngineOptions{Registry: reg, ParallelScanThreshold: 1, MemoryBudget: 256 << 20})
			ways := map[string]func(context.Context, *Engine, string) error{
				"closed without a read": func(ctx context.Context, e *Engine, q string) error {
					res, err := e.RunStreamed(ctx, q, nil)
					if err != nil {
						return err
					}
					if err := res.Close(); err != nil {
						t.Errorf("%s: Close: %v", q, err)
					}
					return nil
				},
			}
			for _, way := range []string{"autocommit read", "streamed", "profile"} {
				ways[way] = panicWays[way]
			}
			for way, run := range ways {
				log.Reset()
				reg.onWorker.Store(0)
				err := run(t.Context(), e, q)
				if way != "closed without a read" {
					if !errors.Is(err, ErrInternalPanic) || !strings.HasSuffix(err.Error(), "internal panic: the function of the host") {
						t.Errorf("%s, %s, at %d: %v, want the recovered panic", q, way, at, err)
					}
					if reg.onWorker.Load() == 0 {
						t.Errorf("%s, %s, at %d: the panic was not in a worker", q, way, at)
					}
					if !strings.Contains(log.String(), "(*panicAt).hostAt") || !strings.Contains(log.String(), `panic="the function of the host"`) {
						t.Errorf("%s, %s: the log does not say where the worker panicked:\n%s", q, way, log.String())
					}
				}
				if n := horizon.Active(); n != 0 {
					t.Fatalf("%s, %s, at %d: %d snapshots still held", q, way, at, n)
				}
				if used := e.memPool.Used(); used != 0 {
					t.Fatalf("%s, %s, at %d: %d bytes stay reserved", q, way, at, used)
				}
			}
		}
	}
}

// leakedPanics counts what ended the close of a dropped result.
type leakedPanics struct{ n atomic.Int64 }

func (b *leakedPanics) IncCounter(name string, _ uint64) {
	if name == "cypher.result.leaked.panics" {
		b.n.Add(1)
	}
}
func (*leakedPanics) ObserveLatency(string, time.Duration) {}
func (*leakedPanics) SetGauge(string, float64)             {}

// TestDroppedResultWhoseClosePanics_4117: the panic, or the runtime.Goexit (rmp #4150), is on a
// goroutine without a caller.
func TestDroppedResultWhoseClosePanics_4117(t *testing.T) {
	t.Run("panic", func(t *testing.T) { dropUnclosable(t, func() { panic("in Close") }) })
	t.Run("Goexit", func(t *testing.T) { dropUnclosable(t, runtime.Goexit) })
}

func dropUnclosable(t *testing.T, end func()) {
	testfw.Begin(t)
	reported := &leakedPanics{}
	cmetrics.SetBackend(reported)
	defer cmetrics.SetBackend(nil)
	e, g := streamGraph(t, 20, &EngineOptions{})
	var closed atomic.Int64
	e.treeForTest = func(op exec.Operator) exec.Operator {
		return &watchedTree{Operator: op, onClose: func(exec.Operator) { closed.Add(1); end() }}
	}
	func() {
		res, err := e.RunStreamed(t.Context(), "MATCH (n:N) RETURN n.v", nil)
		if err != nil {
			t.Fatal(err)
		}
		res.Next()
	}()
	for i := 0; closed.Load() == 0 || reported.n.Load() == 0 || e.deferred.Load() != 0 || portCActiveReaders(g) != 0; i++ {
		if i > 2000 {
			t.Fatalf("closed %d times, reported %d times, %d quota units, %d snapshots", closed.Load(), reported.n.Load(), e.deferred.Load(), portCActiveReaders(g))
		}
		runtime.GC()
	}
}
