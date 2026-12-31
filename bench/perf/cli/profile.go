package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"runtime/trace"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
)

// Profiling of a run (gograph-bench run -prof). The run is cut into slices at
// every record emission: slice i ends when record i is emitted, so for serial
// items it covers the unmeasured Teardown of the previous execution, then the
// Setup, Do and Verify of the execution that emits record i. Parallel workers
// and background items emit their records after their block or item ends, so
// their slices are not per execution. Each slice writes:
//
//   - cpu_<i>.pb.gz, the CPU profile of the slice alone;
//   - allocs_<i>.pb.gz, mutex_<i>.pb.gz and block_<i>.pb.gz, the cumulative
//     process profiles at the end of the slice (diff two slices with
//     go tool pprof -base);
//   - one line of slices.tsv: the record and the cumulative runtime.MemStats
//     counters at the end of the slice.
//
// With -trace, trace_<i>_<k>.out is the k-th execution trace of the run,
// started in slice i. A slice can hold many executions of the target (a block
// without records), so a run writes at most maxTraces of them.
//
// The last slice, "(end)", runs from the last record to the end of the run.
// Writing the profiles is never inside a record's measured Do, but it is
// inside the measured span of every enclosing sequence, and the profilers
// themselves cost CPU: a profiled run's timings are diagnostic, not results.
// The CPU, block and mutex profilers and the tracer are process-wide, so one
// process profiles one run at a time.

// profileOptions are the run flags that configure profiling.
type profileOptions struct {
	dir       string // empty: profiling off
	blockRate int    // runtime.SetBlockProfileRate, in nanoseconds
	mutexFrac int    // runtime.SetMutexProfileFraction
	trace     string // canonical task invocation to trace, or ""
}

// profileFile names a slice file: a fixed width keeps the files in slice
// order when listed.
func profileFile(dir, kind string, slice int, ext string) string {
	return filepath.Join(dir, fmt.Sprintf("%s_%04d.%s", kind, slice, ext))
}

// maxTraces bounds the trace files of one run: a target inside a block without
// records can run many thousand times.
const maxTraces = 100

// traceFile names the k-th trace of the run, started in the given slice.
func traceFile(dir string, slice, k int) string {
	return filepath.Join(dir, fmt.Sprintf("trace_%04d_%04d.out", slice, k))
}

// slicesHeader is the first line of slices.tsv.
const slicesHeader = "slice\tend_s\tslice_s\tpath\ttask\tround\tworker\telapsed_ms\tuntimed\tcount\t" +
	"heap_inuse\theap_sys\tsys\tnum_gc\tpause_total_ns\tgc_cpu_fraction\ttotal_alloc\tmallocs\tgoroutines\n"

// profiler cuts a run into profile slices and traces the executions of the
// trace target. Its methods are safe for concurrent use.
type profiler struct {
	dir string

	mu      sync.Mutex
	n       int // index of the open slice
	cpu     *os.File
	log     *os.File
	w       *bufio.Writer
	t0      time.Time
	last    time.Time
	tracing bool // a trace is being written to traceF
	traceF  *os.File
	traces  int // trace files written
	skipped int // target executions not traced: another trace was active, or maxTraces written
}

// createFile creates a new profile file; the directory was empty, so a file
// that already exists is an error.
func createFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: path is inside the -prof directory the user named
}

// start opens slices.tsv and the first slice.
func (p *profiler) start() error {
	f, err := createFile(filepath.Join(p.dir, "slices.tsv"))
	if err != nil {
		return err
	}
	p.log, p.w = f, bufio.NewWriter(f)
	if _, err := p.w.WriteString(slicesHeader); err != nil {
		return errors.Join(err, p.log.Close())
	}
	p.t0 = time.Now()
	p.last = p.t0
	if err := p.startSlice(); err != nil {
		return errors.Join(err, p.log.Close())
	}
	return nil
}

func (p *profiler) startSlice() error {
	f, err := createFile(profileFile(p.dir, "cpu", p.n, "pb.gz"))
	if err != nil {
		return err
	}
	if err := pprof.StartCPUProfile(f); err != nil {
		return errors.Join(fmt.Errorf("profile: %w", err), f.Close())
	}
	p.cpu = f
	return nil
}

// endSlice closes the open slice with the given record (nil: the end of the
// run) and advances the slice index.
func (p *profiler) endSlice(rec *perf.Record) error {
	pprof.StopCPUProfile()
	err := p.cpu.Close()
	p.cpu = nil
	for _, name := range []string{"allocs", "mutex", "block"} {
		err = errors.Join(err, writeProfile(name, profileFile(p.dir, name, p.n, "pb.gz")))
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	now := time.Now()
	path, task, round, worker, elapsed, untimed, count := "(end)", "", 0, 0, 0.0, false, int64(0)
	if rec != nil {
		path, task, round, worker = rec.Path, rec.Task, rec.Round, rec.Worker
		elapsed, untimed, count = float64(rec.ElapsedNs)/1e6, rec.Untimed, rec.Count
	}
	_, werr := fmt.Fprintf(p.w, "%d\t%.6f\t%.6f\t%s\t%s\t%d\t%d\t%.6f\t%t\t%d\t%d\t%d\t%d\t%d\t%d\t%.6f\t%d\t%d\t%d\n",
		p.n, now.Sub(p.t0).Seconds(), now.Sub(p.last).Seconds(), tsvField(path), tsvField(task), round, worker, elapsed, untimed, count,
		ms.HeapInuse, ms.HeapSys, ms.Sys, ms.NumGC, ms.PauseTotalNs, ms.GCCPUFraction, ms.TotalAlloc, ms.Mallocs, runtime.NumGoroutine())
	p.last = now
	p.n++
	return errors.Join(err, werr)
}

// tsvField keeps a record name on one TSV field.
func tsvField(s string) string {
	return strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(s)
}

func writeProfile(name, path string) error {
	f, err := createFile(path)
	if err != nil {
		return err
	}
	return errors.Join(pprof.Lookup(name).WriteTo(f, 0), f.Close())
}

// cut ends the open slice with rec and opens the next one.
func (p *profiler) cut(rec *perf.Record) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.endSlice(rec); err != nil {
		return err
	}
	return p.startSlice()
}

// finish ends the last slice, stops a trace still running (a run that
// stopped between a target's Setup and Teardown) and closes slices.tsv.
func (p *profiler) finish() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var err error
	if p.cpu != nil {
		err = p.endSlice(nil)
	}
	err = errors.Join(err, p.stopTraceLocked(), p.w.Flush(), p.log.Close())
	return err
}

// startTrace starts tracing a target execution and reports whether it did: it
// does not when another execution is being traced (a target running on several
// workers at once) or the run has written maxTraces traces.
func (p *profiler) startTrace() (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tracing || p.traces >= maxTraces {
		p.skipped++
		return false, nil
	}
	f, err := createFile(traceFile(p.dir, p.n, p.traces))
	if err != nil {
		return false, err
	}
	if err := trace.Start(f); err != nil {
		return false, errors.Join(fmt.Errorf("profile: trace: %w", err), f.Close(), os.Remove(f.Name()))
	}
	p.tracing, p.traceF = true, f
	p.traces++
	return true, nil
}

// stopTrace stops the active trace; only the execution whose startTrace
// reported true calls it.
func (p *profiler) stopTrace() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopTraceLocked()
}

func (p *profiler) stopTraceLocked() error {
	if !p.tracing {
		return nil
	}
	trace.Stop()
	err := p.traceF.Close()
	p.tracing, p.traceF = false, nil
	return err
}

// profileSink is the report sink with every record emission cutting a
// profile slice. Embedding keeps every other method of *report.Sink (views,
// metrics, annotations, records, header), which report and verification tasks
// reach through RunContext.Sink.
type profileSink struct {
	*report.Sink
	p *profiler
}

// Emit hands rec to the report sink, then cuts the slice it ends.
func (s profileSink) Emit(rec perf.Record) error { //nolint:gocritic // hugeParam: perf.Sink.Emit takes a Record by value by contract
	err := s.Sink.Emit(rec)
	return errors.Join(err, s.p.cut(&rec))
}

// traceTarget is a parsed -trace value: a task type and the parameters an
// instance must have been bound with.
type traceTarget struct {
	text    string
	typ     string
	matches []func(perf.Params) bool
}

// parseTraceTarget parses a canonical task invocation, Name or
// Name(key: value, ...), against the task types of reg. Every given
// parameter must be declared by the type, with a literal of its kind.
func parseTraceTarget(reg *perf.Registry, text string) (*traceTarget, error) {
	s, err := script.Parse("-trace", strings.NewReader("---\n"+text+"\n"))
	if err != nil {
		return nil, fmt.Errorf("%w: -trace: %w", ErrUsage, err)
	}
	if len(s.Body) != 1 {
		return nil, fmt.Errorf("%w: -trace %q is not one task invocation", ErrUsage, text)
	}
	t, ok := s.Body[0].(*script.Task)
	if !ok {
		return nil, fmt.Errorf("%w: -trace %q is not one task invocation", ErrUsage, text)
	}
	types := reg.Types()
	i := slices.IndexFunc(types, func(tt perf.TaskType) bool { return tt.Name == t.Name })
	if i < 0 {
		return nil, fmt.Errorf("%w: -trace: unknown task type %q", ErrUsage, t.Name)
	}
	tt := &types[i]
	tg := &traceTarget{text: script.FormatTask(t), typ: t.Name, matches: make([]func(perf.Params) bool, 0, len(t.Params))}
	for _, prm := range t.Params {
		j := slices.IndexFunc(tt.Params, func(ps perf.ParamSpec) bool { return ps.Name == prm.Key })
		if j < 0 {
			return nil, fmt.Errorf("%w: -trace: %s has no parameter %q", ErrUsage, t.Name, prm.Key)
		}
		m, err := paramMatcher(&tt.Params[j], prm.Value)
		if err != nil {
			return nil, fmt.Errorf("%w: -trace: %s.%s: %w", ErrUsage, t.Name, prm.Key, err)
		}
		tg.matches = append(tg.matches, m)
	}
	return tg, nil
}

// paramMatcher returns a test that a bound parameter equals lit.
func paramMatcher(ps *perf.ParamSpec, lit script.Literal) (func(perf.Params) bool, error) {
	name := ps.Name
	switch ps.Kind {
	case perf.KindInt:
		want, err := lit.Int()
		return func(p perf.Params) bool { v, err := p.Int(name); return err == nil && v == want }, err
	case perf.KindFloat:
		want, err := lit.Float()
		return func(p perf.Params) bool { v, err := p.Float(name); return err == nil && v == want }, err
	case perf.KindDuration:
		want, err := lit.Duration()
		return func(p perf.Params) bool { v, err := p.Duration(name); return err == nil && v == want }, err
	case perf.KindString:
		want, err := lit.Str()
		return func(p perf.Params) bool { v, err := p.Str(name); return err == nil && v == want }, err
	case perf.KindBool:
		want, err := lit.Bool()
		return func(p perf.Params) bool { v, err := p.Bool(name); return err == nil && v == want }, err
	default:
		return nil, fmt.Errorf("parameter kind %s cannot be matched", ps.Kind)
	}
}

// match reports whether an instance bound with p is the target.
func (tg *traceTarget) match(p perf.Params) bool {
	for _, m := range tg.matches {
		if !m(p) {
			return false
		}
	}
	return true
}

// traceRegistry returns a registry holding every property and task type of
// reg, with the target's task type wrapped so that its matching instances
// are traced by p.
func traceRegistry(reg *perf.Registry, tg *traceTarget, p *profiler) (*perf.Registry, error) {
	out := perf.NewRegistry()
	have := out.PropertyNames()
	for _, ps := range reg.Properties() {
		if slices.Contains(have, ps.Name) {
			continue // an engine property every registry declares
		}
		if err := out.RegisterProperty(ps); err != nil {
			return nil, err
		}
	}
	types := reg.Types()
	for i := range types {
		c := types[i]
		if c.Name == tg.typ {
			inner := c.New
			c.New = func(prm perf.Params) (perf.Task, error) {
				t, err := inner(prm)
				if err != nil || t == nil || !tg.match(prm) {
					return t, err
				}
				return wrapTraced(t, p), nil
			}
		}
		if err := out.Register(&c); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// tracedTask traces every execution of its inner task, from the end of a
// successful Setup to the end of Teardown, outside the measured Do
// boundaries. An instance belongs to one worker, as every perf.Task does.
type tracedTask struct {
	inner  perf.Task
	p      *profiler
	traced bool // the current execution owns the active trace
}

// begin starts the trace after a successful setup; when it cannot start, the
// inner task is torn down, as the engine does not tear down a failed setup.
func (t *tracedTask) begin(ctx context.Context, rc *perf.RunContext, setupErr error) error {
	if setupErr != nil {
		return setupErr
	}
	var err error
	if t.traced, err = t.p.startTrace(); err != nil {
		return errors.Join(err, t.inner.Teardown(ctx, rc, perf.Result{}))
	}
	return nil
}

// Setup implements perf.Task.
func (t *tracedTask) Setup(ctx context.Context, rc *perf.RunContext) error {
	return t.begin(ctx, rc, t.inner.Setup(ctx, rc))
}

// Do implements perf.Task.
func (t *tracedTask) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	return t.inner.Do(ctx, rc, w)
}

// Teardown implements perf.Task.
func (t *tracedTask) Teardown(ctx context.Context, rc *perf.RunContext, res perf.Result) error {
	err := t.inner.Teardown(ctx, rc, res)
	if !t.traced {
		return err // the active trace, if any, is another worker's
	}
	t.traced = false
	return errors.Join(err, t.p.stopTrace())
}

// tracedWorkerTask is a tracedTask whose inner task is a perf.WorkerSetup.
type tracedWorkerTask struct {
	*tracedTask
	ws perf.WorkerSetup
}

// SetupWorker implements perf.WorkerSetup.
func (t tracedWorkerTask) SetupWorker(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
	return t.begin(ctx, rc, t.ws.SetupWorker(ctx, rc, w))
}

// wrapTraced wraps t so that it implements exactly the optional interfaces
// t implements (perf.WorkerSetup, perf.Verifier, perf.CountingVerifier): the
// engine's choice of setup call and its verify accounting stay those of t.
func wrapTraced(t perf.Task, p *profiler) perf.Task {
	b := &tracedTask{inner: t, p: p}
	ws, isWS := t.(perf.WorkerSetup)
	cv, isCV := t.(perf.CountingVerifier)
	v, isV := t.(perf.Verifier)
	switch {
	case isWS && isCV:
		return struct {
			tracedWorkerTask
			perf.CountingVerifier
		}{tracedWorkerTask{b, ws}, cv}
	case isWS && isV:
		return struct {
			tracedWorkerTask
			perf.Verifier
		}{tracedWorkerTask{b, ws}, v}
	case isWS:
		return tracedWorkerTask{b, ws}
	case isCV:
		return struct {
			*tracedTask
			perf.CountingVerifier
		}{b, cv}
	case isV:
		return struct {
			*tracedTask
			perf.Verifier
		}{b, v}
	default:
		return b
	}
}

// checkProfileDir creates the -prof directory, which must be empty, outside
// the data directory and on another mount (profiles are artefacts).
func checkProfileDir(dir, data string) (string, error) {
	dir, err := resolved(dir)
	if err != nil {
		return "", fmt.Errorf("%w: -prof: %w", ErrUsage, err)
	}
	if within(data, dir) {
		return "", fmt.Errorf("%w: -prof %s is inside -data %s: graph data and artefacts are kept apart", ErrUsage, dir, data)
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return "", fmt.Errorf("%w: -prof: %w", ErrUsage, err)
	}
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return "", fmt.Errorf("%w: -prof: %w", ErrUsage, err)
	}
	if within(data, dir) {
		return "", fmt.Errorf("%w: -prof %s is inside -data %s: graph data and artefacts are kept apart", ErrUsage, dir, data)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("%w: -prof: %w", ErrUsage, err)
	}
	if len(entries) != 0 {
		return "", fmt.Errorf("%w: -prof %s is not empty: one directory per profiled run", ErrUsage, dir)
	}
	dm, pm := report.StatMount(data), report.StatMount(dir)
	if dm.FSID != "" && dm.FSID == pm.FSID {
		return "", fmt.Errorf("%w: -data and -prof share the mount %s: graph data belongs on the RAM drive, artefacts elsewhere", ErrUsage, dm.MountPoint)
	}
	return dir, nil
}

// profileAnnotation is the header annotation of a profiled run.
type profileAnnotation struct {
	Dir           string `json:"dir"`
	BlockRate     int    `json:"block_rate"`
	MutexFraction int    `json:"mutex_fraction"`
	Trace         string `json:"trace,omitempty"`
	Notice        string `json:"notice"`
}

// traceAnnotation is the header annotation of a run with -trace, written at
// its end: how many executions of the target have a trace file and how many
// have none.
type traceAnnotation struct {
	Traced    int `json:"traced"`
	NotTraced int `json:"not_traced"`
	Max       int `json:"max"`
}

// profileNotice is recorded in a profiled run's header.
const profileNotice = "profiled run: the profilers and the per-record profile writes perturb timings; figures are diagnostic"
