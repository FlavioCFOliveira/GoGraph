package observability

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/bench/contention"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/observatory"
)

// emitWorkload is the bench/contention workload MetricsEmitFixture runs.
const emitWorkload = "metrics-emit"

// emitState is the MetricsEmitFixture run state: the workload's operation,
// checker and teardown, and the backend state to re-install after them.
//
// The workload's Final is not used: it verifies the registry the workload's
// Setup installed, and the fixture replaces that registry with the header
// backend at once, so the operations never reach it. The end state under the
// header backend is what MetricsCheck verifies (bench.contention.ops against
// the recorded MetricsEmitOp executions).
//
// Concurrency: op and check are safe for concurrent use by every worker
// (contention.Op, contention.Check); Close runs once and must not overlap
// MetricsEmitOp.
type emitState struct {
	op       contention.Op
	check    contention.Check
	teardown func() error
	backend  *backendState
	dir      string
	once     sync.Once
	err      error
}

// Close runs the workload's teardown once, then re-installs the header
// backend, which that teardown replaced with the no-op default.
func (s *emitState) Close() error {
	s.once.Do(func() {
		s.err = s.teardown()
		s.backend.install()
	})
	return s.err
}

// Erase deletes the workload's private directory (perf.Eraser).
func (s *emitState) Erase() error { return os.RemoveAll(s.dir) }

// newEmitFixtureTask builds MetricsEmitFixture. The metrics-emit Setup
// installs its own Prometheus registry; the fixture re-installs the header
// backend straight after, so the operations emit to the backend the run
// header names.
func newEmitFixtureTask(k keys) perf.Task {
	// Setup resolves the backend and the workload and creates the private
	// directory; Do runs the workload's Setup, re-installs the backend and
	// registers the state.
	var (
		b   *backendState
		w   contention.Workload
		dir string
	)
	return &task{
		setup: func(_ context.Context, rc *perf.RunContext) error {
			var err error
			if b, err = k.state(rc); err != nil {
				return err
			}
			if w, err = observatory.Lookup(emitWorkload); err != nil {
				return err
			}
			dataDir, err := rc.PropStr(fixture.PropDataDir)
			if err != nil {
				return err
			}
			if dataDir == "" {
				return fixture.ErrNoDataDir
			}
			proc := fixture.ProcDir(dataDir)
			if err := os.MkdirAll(proc, 0o750); err != nil {
				return err
			}
			dir, err = os.MkdirTemp(proc, "observability-"+emitWorkload+"-")
			return err
		},
		do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			fx, err := w.Setup(dir)
			b.install()
			if err != nil {
				return perf.Result{}, errors.Join(fmt.Errorf("observability: %s setup: %w", emitWorkload, err), os.RemoveAll(dir))
			}
			s := &emitState{op: fx.Op, check: fx.Check, teardown: fx.Teardown, backend: b, dir: dir}
			if err := k.emit.Put(rc, s); err != nil {
				return perf.Result{}, errors.Join(err, s.Close(), s.Erase())
			}
			return perf.Result{Count: 1}, nil
		},
	}
}

// emitOpTask is MetricsEmitOp: one metrics-emit operation with the
// framework's stable worker index and per-worker iteration (Do, timed), its
// output verified and digested by the workload's Check (Verify,
// perf.Verifier, untimed). The facade returns nothing, so the output is the
// set of emissions the operation made; Check requires exactly the emissions
// (worker, iter) calls for and digests them.
//
// Concurrency: as for every perf.Task, one instance is called from one
// goroutine at a time.
type emitOpTask struct {
	k   keys
	s   *emitState
	out contention.Out
}

func newEmitOpTask(k keys) perf.Task { return &emitOpTask{k: k} }

func (t *emitOpTask) Setup(_ context.Context, rc *perf.RunContext) error {
	var ok bool
	if t.s, ok = t.k.emit.Get(rc); !ok {
		return errors.New("observability: MetricsEmitOp before MetricsEmitFixture")
	}
	return nil
}

func (t *emitOpTask) Do(ctx context.Context, _ *perf.RunContext, w perf.Worker) (perf.Result, error) {
	out, err := t.s.op(ctx, w.Index, int(w.Iter))
	if err != nil {
		return perf.Result{}, fmt.Errorf("observability: %s op (worker %d, iter %d): %w", emitWorkload, w.Index, w.Iter, err)
	}
	t.out = out
	return perf.Result{Count: 1}, nil
}

func (t *emitOpTask) Verify(_ context.Context, _ *perf.RunContext, w perf.Worker, _ perf.Result) (uint64, error) {
	out := t.out
	t.out = contention.Out{}
	d, err := t.s.check(w.Index, int(w.Iter), out)
	if err != nil {
		return 0, fmt.Errorf("%w: %s check: %w", ErrMismatch, emitWorkload, err)
	}
	return d, nil
}

func (t *emitOpTask) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }
