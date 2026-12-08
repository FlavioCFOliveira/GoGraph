// Package observability is the observability task family of the benchmark
// framework (rmp #3255): what metrics cost on hot paths, comparing the no-op
// backend with the Prometheus backend, and what rendering the Prometheus
// exposition costs.
//
// Responsibility: install the process metrics backend a run's header names,
// measure the exposition render, run the bench/contention metrics-emit
// workload under that backend, and verify the exported counters against the
// work the run recorded. It does not run Cypher itself: the Cypher read tasks
// of bench/perf/tasks/execution (rmp #3240) run unchanged under the installed
// backend.
//
// The backend is process-global (internal/metrics holds exactly one), so the
// variants are compared process against process (Lucene study §11 #10, #19:
// /Volumes/DataAUX/refs/lucene-benchmark-study.md): the header property
// metrics.backend selects one backend for the whole run, and a variant is a
// separate run (gograph-bench run -set metrics.backend=prometheus). No task
// takes a backend parameter, so a script body cannot switch it: such a
// parameter is an unknown parameter at bind time. The property is checked at
// bind time too (perf.ParamSpec Check, NoSweep, RequiresTask): a value other
// than noop or prometheus, a sweep, or a script that sets it without running
// MetricsBackend fails Bind (gograph-bench exit 2).
//
// Task types:
//
//   - MetricsBackend (Serial) installs the header's backend before any
//     measured task, records it in the run header, and restores the no-op
//     backend when the state closes.
//   - MetricsScrape renders the Prometheus registry's HTTP handler exposition
//     into a reused buffer; its untimed Verify checks the exposition's
//     structure against an independent render and digests it. It needs
//     metrics.backend = prometheus.
//   - MetricsEmitFixture (Serial) and MetricsEmitOp run the bench/contention
//     metrics-emit workload (rmp #3253) under the header's backend;
//     MetricsEmitOp's untimed Verify runs the workload's Check.
//   - MetricsMark and MetricsCheck (Serial) verify that the delta of named
//     counters equals the number of records of a named task since the mark,
//     for example cypher.plan_cache.hits + cypher.plan_cache.misses against
//     executed CypherQuery statements. Under noop they verify nothing.
//
// Concurrency: task instances are per worker (perf.Task). The backend state
// is safe for concurrent use: its registry is (internal/metrics/prometheus
// Registry), and its marks are guarded by a mutex. MetricsScrape instances own
// their writer and request.
package observability

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/metrics"
)

// PropBackend is the header property that selects the process metrics
// backend: BackendNoop or BackendPrometheus.
const PropBackend = "metrics.backend"

// Backend names, the values of PropBackend.
const (
	BackendNoop       = "noop"
	BackendPrometheus = "prometheus"
)

// Sentinel errors.
var (
	// ErrNoBackend is returned by a task run before MetricsBackend.
	ErrNoBackend = errors.New("observability: no MetricsBackend state; run MetricsBackend first")
	// ErrNoRegistry is returned by MetricsScrape under the no-op backend,
	// which has no exposition to render.
	ErrNoRegistry = errors.New("observability: metrics.backend is noop; this task needs prometheus")
	// ErrMismatch wraps every verification failure.
	ErrMismatch = errors.New("observability: verification failed")
)

// Packages each task type's Do runs (TaskType.Packages), proved by the soak
// gate TestDeclaredPackagesAreCalled of cmd/gograph-bench:
//
//   - backendPackages: MetricsBackend creates the registry and installs it
//     through the public facade, which delegates to internal/metrics;
//     MetricsEmitFixture also runs the metrics-emit Setup (bench/contention).
//   - emitPackages: MetricsEmitOp emits through internal/metrics, which
//     dispatches to the installed backend (internal/metrics/prometheus under
//     prometheus); it never calls the public facade.
//   - registryPackages: MetricsScrape's Do serves the registry's handler, and
//     MetricsMark and MetricsCheck render the registry (Registry.WriteText,
//     under prometheus; under noop they return at once and run nothing).
var (
	backendPackages  = []string{"metrics", "internal/metrics", "internal/metrics/prometheus"}
	emitPackages     = []string{"bench/contention", "internal/metrics", "internal/metrics/prometheus"}
	registryPackages = []string{"internal/metrics/prometheus"}
)

// mark is a counter-sum snapshot and the number of records the sink held when
// it was taken.
type mark struct {
	value   uint64
	records int
}

// backendState is the MetricsBackend run state: the installed backend and the
// verification marks.
//
// Concurrency: name and reg are immutable; marks is guarded by mu.
type backendState struct {
	name string
	reg  *metrics.Registry // nil under the no-op backend

	mu    sync.Mutex
	marks map[string]mark
}

// install makes s's backend the process backend. A nil registry installs the
// no-op default; it is never passed as a typed nil interface.
func (s *backendState) install() {
	if s.reg == nil {
		metrics.SetBackend(nil)
		return
	}
	metrics.SetBackend(s.reg)
}

// Close restores the no-op backend.
func (s *backendState) Close() error {
	metrics.SetBackend(nil)
	return nil
}

// keys are the run-state keys of the family; Register creates them, so two
// registries never share state.
type keys struct {
	backend perf.StateKey[*backendState]
	emit    perf.StateKey[*emitState]
}

func (k keys) state(rc *perf.RunContext) (*backendState, error) {
	s, ok := k.backend.Get(rc)
	if !ok {
		return nil, ErrNoBackend
	}
	return s, nil
}

// Register declares metrics.backend and the family's task types in reg.
func Register(reg *perf.Registry) error {
	k := keys{
		backend: perf.NewStateKey[*backendState]("observability.backend"),
		emit:    perf.NewStateKey[*emitState]("observability.emit"),
	}
	verifyParams := []perf.ParamSpec{
		{Name: "counters", Kind: perf.KindString, Required: true, Doc: "comma-separated counter names, summed"},
		{Name: "task", Kind: perf.KindString, Required: true, Doc: "task type whose records the counter delta must equal"},
	}
	return errors.Join(
		reg.RegisterProperty(perf.ParamSpec{Name: PropBackend, Kind: perf.KindString, Default: BackendNoop,
			Doc: "process metrics backend, header only, one per run: noop or prometheus", Check: checkBackend,
			NoSweep: true, RequiresTask: "MetricsBackend"}),
		reg.Register(&perf.TaskType{
			Name: "MetricsBackend", Unit: "backend", Packages: backendPackages, Serial: true, Fixture: true,
			New: func(perf.Params) (perf.Task, error) { return newBackendTask(k), nil },
		}),
		reg.Register(&perf.TaskType{
			Name: "MetricsScrape", Unit: "scrape", Packages: registryPackages,
			New: func(perf.Params) (perf.Task, error) { return newScrapeTask(k), nil },
		}),
		reg.Register(&perf.TaskType{
			Name: "MetricsEmitFixture", Unit: "fixture", Packages: append([]string{"bench/contention"}, backendPackages...), Serial: true, Fixture: true,
			New: func(perf.Params) (perf.Task, error) { return newEmitFixtureTask(k), nil },
		}),
		reg.Register(&perf.TaskType{
			Name: "MetricsEmitOp", Unit: "ops", Packages: emitPackages,
			New: func(perf.Params) (perf.Task, error) { return newEmitOpTask(k), nil },
		}),
		reg.Register(&perf.TaskType{
			Name: "MetricsMark", Unit: "mark", Packages: registryPackages, Serial: true, Params: verifyParams,
			Check: checkVerify,
			New:   func(p perf.Params) (perf.Task, error) { return newVerifyTask(k, p, false) },
		}),
		reg.Register(&perf.TaskType{
			Name: "MetricsCheck", Unit: "execution", Packages: registryPackages, Serial: true, Params: verifyParams,
			Check: checkVerify,
			New:   func(p perf.Params) (perf.Task, error) { return newVerifyTask(k, p, true) },
		}),
	)
}

// task adapts closures to perf.Task and perf.Verifier; nil setup and verify
// do nothing (verify keeps Do's digest).
type task struct {
	setup  func(context.Context, *perf.RunContext) error
	do     func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error)
	verify func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error)
}

var _ perf.Verifier = (*task)(nil)

func (t *task) Setup(ctx context.Context, rc *perf.RunContext) error {
	if t.setup == nil {
		return nil
	}
	return t.setup(ctx, rc)
}

func (t *task) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	return t.do(ctx, rc, w)
}

// Verify implements perf.Verifier: verify, else Do's digest unchanged.
func (t *task) Verify(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (uint64, error) {
	if t.verify == nil {
		return res.Digest, nil
	}
	return t.verify(ctx, rc, w, res)
}

func (t *task) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

// checkBackend is the bind-time check of a metrics.backend value.
func checkBackend(name string) error {
	switch name {
	case BackendNoop, BackendPrometheus:
		return nil
	}
	return fmt.Errorf("%s = %q is not a backend; known: %s, %s", PropBackend, name, BackendNoop, BackendPrometheus)
}

// newBackendTask builds MetricsBackend: it installs the header's backend once
// per run state and re-installs it when run again under the same state.
func newBackendTask(k keys) perf.Task {
	// Do reads the property and installs the backend; a new backend is
	// annotated in verify, after the clock stops.
	var created string
	return &task{
		do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
			created = ""
			name, err := rc.PropStr(PropBackend)
			if err != nil {
				return perf.Result{}, err
			}
			if s, ok := k.backend.Get(rc); ok {
				if s.name != name {
					return perf.Result{}, fmt.Errorf("%w: %s changed from %q to %q inside one run", perf.ErrInvalidValue, PropBackend, s.name, name)
				}
				s.install()
				return perf.Result{Count: 1}, nil
			}
			s := &backendState{name: name, marks: make(map[string]mark)}
			if name == BackendPrometheus {
				s.reg = metrics.NewPrometheusRegistry()
			}
			s.install()
			if err := k.backend.Put(rc, s); err != nil {
				return perf.Result{}, errors.Join(err, s.Close())
			}
			created = name
			return perf.Result{Count: 1}, nil
		},
		verify: func(_ context.Context, rc *perf.RunContext, _ perf.Worker, res perf.Result) (uint64, error) {
			if created == "" {
				return res.Digest, nil
			}
			return res.Digest, rc.Annotate("metrics/backend", created)
		},
	}
}

// splitCounters returns the trimmed, non-empty names of a comma-separated
// list.
func splitCounters(list string) []string {
	var out []string
	for n := range strings.SplitSeq(list, ",") {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// checkVerify validates MetricsMark and MetricsCheck parameters at bind time.
func checkVerify(p perf.Params) error {
	counters, err1 := p.Str("counters")
	name, err2 := p.Str("task")
	if err := errors.Join(err1, err2); err != nil {
		return err
	}
	if len(splitCounters(counters)) == 0 || strings.TrimSpace(name) == "" {
		return fmt.Errorf("%w: counters %q and task %q must both be named", perf.ErrInvalidValue, counters, name)
	}
	return nil
}
