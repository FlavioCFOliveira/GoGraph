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

// emitState is the MetricsEmitFixture run state: the workload's operation and
// teardown, and the backend state to re-install after them.
//
// Concurrency: op is safe for concurrent use by every worker (contention.Op);
// Close runs once and must not overlap MetricsEmitOp.
type emitState struct {
	op       contention.Op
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
	return &task{do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
		b, err := k.state(rc)
		if err != nil {
			return perf.Result{}, err
		}
		w, err := observatory.Lookup(emitWorkload)
		if err != nil {
			return perf.Result{}, err
		}
		dataDir, err := rc.PropStr(fixture.PropDataDir)
		if err != nil {
			return perf.Result{}, err
		}
		if dataDir == "" {
			return perf.Result{}, fixture.ErrNoDataDir
		}
		proc := fixture.ProcDir(dataDir)
		if err := os.MkdirAll(proc, 0o750); err != nil {
			return perf.Result{}, err
		}
		dir, err := os.MkdirTemp(proc, "observability-"+emitWorkload+"-")
		if err != nil {
			return perf.Result{}, err
		}
		op, teardown, err := w.Setup(dir)
		b.install()
		if err != nil {
			return perf.Result{}, errors.Join(fmt.Errorf("observability: %s setup: %w", emitWorkload, err), os.RemoveAll(dir))
		}
		s := &emitState{op: op, teardown: teardown, backend: b, dir: dir}
		if err := k.emit.Put(rc, s); err != nil {
			return perf.Result{}, errors.Join(err, s.Close(), s.Erase())
		}
		return perf.Result{Count: 1}, nil
	}}
}

// newEmitOpTask builds MetricsEmitOp: one metrics-emit operation with the
// framework's stable worker index and per-worker iteration.
func newEmitOpTask(k keys) perf.Task {
	var s *emitState
	return &task{
		setup: func(_ context.Context, rc *perf.RunContext) error {
			var ok bool
			if s, ok = k.emit.Get(rc); !ok {
				return errors.New("observability: MetricsEmitOp before MetricsEmitFixture")
			}
			return nil
		},
		do: func(ctx context.Context, _ *perf.RunContext, w perf.Worker) (perf.Result, error) {
			if err := s.op(ctx, w.Index, int(w.Iter)); err != nil {
				return perf.Result{}, fmt.Errorf("observability: %s op (worker %d, iter %d): %w", emitWorkload, w.Index, w.Iter, err)
			}
			return perf.Result{Count: 1}, nil
		},
	}
}
