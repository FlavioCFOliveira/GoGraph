package csrfix_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/graphcore/csrfix"
)

type discardSink struct{}

func (discardSink) Emit(perf.Record) error { return nil }
func (discardSink) ClearStats() error      { return nil }

// runViewKernel runs one kernel that reads the symmetric and reverse
// projections, declaring views, over a tiny fixture: four executions by each
// of four workers. It returns the run's error and the fixture's lazy-build
// count after the run.
func runViewKernel(t *testing.T, views csrfix.View) (lazy int64, err error) {
	t.Helper()
	f := csrfix.NewFamily("viewtest", "ViewTest")
	reg := perf.NewRegistry()
	var g atomic.Pointer[csrfix.Graph] // written by every worker
	if err := f.Register(reg, csrfix.GenRMAT); err != nil {
		t.Fatal(err)
	}
	if err := f.RegisterAlgo(reg, &csrfix.Algo{
		Name: "ViewKernel", Unit: "arc", Graph: csrfix.GenRMAT,
		New: func(perf.Params) (csrfix.Kernel, error) {
			return csrfix.Kernel{
				Views: views,
				Run: func(_ context.Context, fx *csrfix.Graph, _ csrfix.Query) (perf.Result, error) {
					g.Store(fx)
					return perf.Result{Count: int64(fx.Sym().Size() + fx.Rev().Size())}, nil
				},
			}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	s, err := script.Parse("views.bench", strings.NewReader("seed = 3\nscale = tiny\n---\nViewTestGraph\n[ { ViewKernel } : 4 ] : 4\n"))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := perf.Bind(s, reg)
	if err != nil {
		t.Fatal(err)
	}
	var e perf.Engine
	err = e.Run(context.Background(), plan, discardSink{})
	fx := g.Load()
	if fx == nil {
		t.Fatal("the kernel never ran")
	}
	return fx.LazyViews(), err
}

// TestDeclaredViewsAreBuiltInSetup: a kernel that declares the projections it
// reads finds them built by Setup, so no execution builds one in its timed
// region (rmp #3277, F4).
func TestDeclaredViewsAreBuiltInSetup(t *testing.T) {
	t.Parallel()
	lazy, err := runViewKernel(t, csrfix.ViewSym|csrfix.ViewRev)
	if err != nil {
		t.Fatal(err)
	}
	if lazy != 0 {
		t.Fatalf("%d projection(s) built lazily by a kernel that declared them", lazy)
	}
}

// TestUndeclaredViewFailsTheRun: a kernel that reads a projection it did not
// declare builds it inside its first timed Do; the adapter fails the run
// instead of reporting that execution's inflated time.
func TestUndeclaredViewFailsTheRun(t *testing.T) {
	t.Parallel()
	lazy, err := runViewKernel(t, csrfix.ViewSym)
	if err == nil || !strings.Contains(err.Error(), "declare them in Kernel.Views") {
		t.Fatalf("run error %v, want the undeclared-view failure", err)
	}
	if lazy != 1 {
		t.Fatalf("%d lazy builds, want 1 (the undeclared reverse)", lazy)
	}
}
