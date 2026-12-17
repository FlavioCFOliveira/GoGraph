package cli

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
)

type plainTask struct{}

func (plainTask) Setup(context.Context, *perf.RunContext) error { return nil }
func (plainTask) Do(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
	return perf.Result{}, nil
}
func (plainTask) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

type wsTask struct{ plainTask }

func (wsTask) SetupWorker(context.Context, *perf.RunContext, perf.Worker) error { return nil }

type vTask struct{ plainTask }

func (vTask) Verify(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
	return 0, nil
}

type cvTask struct{ vTask }

func (cvTask) VerifyCount(context.Context, *perf.RunContext, perf.Worker, perf.Result) (int64, uint64, error) {
	return 0, 0, nil
}

type wsVTask struct {
	wsTask
	vTask
}

func (wsVTask) Setup(context.Context, *perf.RunContext) error { return nil }
func (wsVTask) Do(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
	return perf.Result{}, nil
}
func (wsVTask) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

type wsCVTask struct {
	wsTask
	cvTask
}

func (wsCVTask) Setup(context.Context, *perf.RunContext) error { return nil }
func (wsCVTask) Do(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
	return perf.Result{}, nil
}
func (wsCVTask) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

// TestWrapTracedKeepsInterfaces: the traced wrapper implements exactly the
// optional interfaces of the task it wraps, so the engine picks the same
// setup call and the same verify accounting.
func TestWrapTracedKeepsInterfaces(t *testing.T) {
	t.Parallel()
	for name, inner := range map[string]perf.Task{
		"plain": plainTask{}, "worker setup": wsTask{}, "verifier": vTask{}, "counting verifier": cvTask{},
		"worker setup + verifier": wsVTask{}, "worker setup + counting verifier": wsCVTask{},
	} {
		w := wrapTraced(inner, &profiler{})
		_, iWS := inner.(perf.WorkerSetup)
		_, iV := inner.(perf.Verifier)
		_, iCV := inner.(perf.CountingVerifier)
		_, gWS := w.(perf.WorkerSetup)
		_, gV := w.(perf.Verifier)
		_, gCV := w.(perf.CountingVerifier)
		if iWS != gWS || iV != gV || iCV != gCV {
			t.Errorf("%s: wrapper (ws %t, v %t, cv %t), inner (ws %t, v %t, cv %t)", name, gWS, gV, gCV, iWS, iV, iCV)
		}
	}
}
