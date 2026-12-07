package perf

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/stats"
)

// Record is the measurement of one recorded execution of a task or sequence
// (Lucene TaskStats).
//
// Path is the "/"-joined names from the top-level item down to this one; Task
// is this item's name (a task's canonical invocation, or a sequence's label or
// automatic name). Round is the round at the start; RunNum is the run-wide
// start order. StartNs is the start in nanoseconds since the run began or the
// last ResetSystem; ElapsedNs is the monotonic duration of the measured
// region. Count, Expected and Digest follow the counting rules of the package
// documentation. AllocBytes, AllocObjects and GCCycles are the
// stats.RuntimeSample delta over the measured region (process-wide). Overlap
// is the number of records started on other workers while this one ran (0 in
// serial runs). Latency is set only on a ">" sequence: the distribution of its
// direct children's executions, sampled per latency.every.
//
// A Record is a value; the engine never touches it or its Latency after
// handing it to the Sink, so the receiver owns it and is not subject to
// concurrent mutation.
type Record struct {
	Path         string
	Task         string
	Round        int
	RunNum       int64
	Worker       int
	StartNs      int64
	ElapsedNs    int64
	Count        int64
	Expected     int64
	Digest       uint64
	AllocBytes   uint64
	AllocObjects uint64
	GCCycles     uint64
	Overlap      int64
	Latency      *stats.Histogram
}

// Sink receives the records of a run as they are produced, and the
// ClearStats control. An error from either method aborts the run. Emit takes
// the Record by value so that emitting allocates nothing.
//
// Implementations must be safe for concurrent use: a run with parallel blocks
// emits from several workers at once.
type Sink interface {
	Emit(rec Record) error
	// ClearStats discards the records emitted so far, as Lucene's ClearStats
	// task does, so that warm-up phases can be excluded.
	ClearStats() error
}

// TaskError reports the failure that aborted a run: which item, in which
// round, on which worker, in which phase ("setup", "do", "teardown",
// "control", "new").
//
// A TaskError is immutable and safe for concurrent reads.
type TaskError struct {
	Path   string
	Round  int
	Worker int
	Phase  string
	Err    error
}

// Error describes the failure with its path, round and worker.
func (e *TaskError) Error() string {
	return fmt.Sprintf("perf: %s failed in %s (round %d, worker %d): %v", e.Path, e.Phase, e.Round, e.Worker, e.Err)
}

// Unwrap returns the task's error.
func (e *TaskError) Unwrap() error { return e.Err }

// Engine runs bound plans. The zero value is ready to use.
//
// An Engine holds no state between runs and is safe for concurrent use: each
// Run has its own task instances, RunContext and counters.
type Engine struct{}

// Run executes p, streaming records to sink. It stops at the first task error,
// sink error or record-limit breach, and when ctx is cancelled it stops after
// the execution in progress, returning an error wrapping ctx.Err(). Every
// state still open when the run ends is closed in reverse open order and its
// error joined to the result.
func (e *Engine) Run(ctx context.Context, p *Plan, sink Sink) (err error) {
	r := &run{plan: p, sink: sink, rc: newRunContext(p), origin: time.Now()}
	r.readEngineProps()
	r.tasks = make(map[*node]Task)
	if err := r.instantiate(p.root); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, r.rc.closeAll(false))
	}()
	w := &worker{w: Worker{Index: 0, Width: 1}, sampler: stats.NewRuntimeSampler()}
	_, err = r.execReps(ctx, p.root, w, true, 1, nil)
	return err
}

type run struct {
	plan   *Plan
	sink   Sink
	rc     *RunContext
	tasks  map[*node]Task
	origin time.Time

	runNum     atomic.Int64
	records    atomic.Int64
	maxRecords atomic.Int64
	every      atomic.Int64
}

type worker struct {
	w       Worker
	sampler *stats.RuntimeSampler
	taken   int64 // run numbers taken by this worker, for Overlap
}

type outcome struct {
	count    int64
	expected int64
	digest   uint64
}

func (o *outcome) add(c outcome) {
	o.count += c.count
	o.expected += c.expected
	o.digest += c.digest
}

func (r *run) readEngineProps() {
	maxRec, _ := r.rc.PropInt(PropRecordsMax)  // registered by NewRegistry, validated by Bind
	every, _ := r.rc.PropInt(PropLatencyEvery) // registered by NewRegistry, validated by Bind
	r.maxRecords.Store(maxRec)
	r.every.Store(every)
}

func (r *run) instantiate(n *node) error {
	if n.kind == nodeTask {
		t, err := n.tt.New(n.params)
		if err == nil && t == nil {
			err = fmt.Errorf("constructor of %q returned a nil task", n.tt.Name)
		}
		if err != nil {
			return &TaskError{Path: n.path, Phase: "new", Err: err}
		}
		r.tasks[n] = t
	}
	for _, c := range n.children {
		if err := r.instantiate(c); err != nil {
			return err
		}
	}
	return nil
}

func (r *run) taskErr(n *node, w *worker, phase string, err error) error {
	return &TaskError{Path: n.path, Round: r.rc.Round(), Worker: w.w.Index, Phase: phase, Err: err}
}

func (r *run) cancelled(ctx context.Context, n *node) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("perf: run cancelled before %s: %w", n.path, err)
	}
	return nil
}

// emit sends rec to the sink within the records.max budget.
func (r *run) emit(rec *Record) error {
	if r.records.Add(1) > r.maxRecords.Load() {
		return fmt.Errorf("%w: more than %d records at %s; raise %s or add ClearStats",
			ErrRecordLimit, r.maxRecords.Load(), rec.Path, PropRecordsMax)
	}
	if err := r.sink.Emit(*rec); err != nil {
		return fmt.Errorf("perf: sink rejected record of %s: %w", rec.Path, err)
	}
	return nil
}

// begin takes a run number and the start readings of a recorded execution.
type mark struct {
	runNum int64
	taken  int64
	round  int
	sample stats.RuntimeSample
	t0     time.Time
}

func (r *run) begin(w *worker) mark {
	m := mark{runNum: r.runNum.Add(1) - 1, round: r.rc.Round()}
	w.taken++
	m.taken = w.taken
	m.sample = w.sampler.Read()
	m.t0 = time.Now()
	return m
}

func (r *run) end(n *node, w *worker, m *mark, elapsed time.Duration, o outcome, lat *stats.Histogram) error {
	d := w.sampler.Read().Delta(m.sample)
	started := r.runNum.Load() - m.runNum - 1
	return r.emit(&Record{
		Path:         n.path,
		Task:         n.name,
		Round:        m.round,
		RunNum:       m.runNum,
		Worker:       w.w.Index,
		StartNs:      m.t0.Sub(r.origin).Nanoseconds(),
		ElapsedNs:    elapsed.Nanoseconds(),
		Count:        o.count,
		Expected:     o.expected,
		Digest:       o.digest,
		AllocBytes:   d.AllocBytes,
		AllocObjects: d.AllocObjects,
		GCCycles:     d.GCCycles,
		Overlap:      started - (w.taken - m.taken),
		Latency:      lat,
	})
}

// exec runs one execution of n; record says whether it emits a record.
func (r *run) exec(ctx context.Context, n *node, w *worker, record bool) (outcome, error) {
	switch n.kind {
	case nodeControl:
		return outcome{}, r.control(ctx, n, w)
	case nodeSeq:
		return r.execSeq(ctx, n, w, record)
	default:
		return r.execTask(ctx, n, w, record)
	}
}

func (r *run) execTask(ctx context.Context, n *node, w *worker, record bool) (outcome, error) {
	if err := r.cancelled(ctx, n); err != nil {
		return outcome{}, err
	}
	t := r.tasks[n]
	if err := t.Setup(ctx, r.rc); err != nil {
		return outcome{}, r.taskErr(n, w, "setup", err)
	}
	var m mark
	if record {
		m = r.begin(w)
	} else {
		m.t0 = time.Now()
	}
	res, doErr := t.Do(ctx, r.rc, w.w)
	elapsed := time.Since(m.t0)
	tdErr := t.Teardown(ctx, r.rc, res)

	o := outcome{count: res.Count, digest: res.Digest}
	switch {
	case doErr == nil:
	case ctx.Err() != nil && errors.Is(doErr, ctx.Err()):
		return outcome{}, fmt.Errorf("perf: run cancelled during %s: %w", n.path, doErr)
	case errors.Is(doErr, ErrExhausted):
		return outcome{}, r.taskErr(n, w, "do", doErr)
	case isExpected(n.tt, doErr):
		o.expected = 1
	default:
		return outcome{}, r.taskErr(n, w, "do", errors.Join(doErr, tdErr))
	}
	if tdErr != nil {
		return outcome{}, r.taskErr(n, w, "teardown", tdErr)
	}
	if n.disabled {
		o.count = 0
	}
	if record {
		if err := r.end(n, w, &m, elapsed, o, nil); err != nil {
			return outcome{}, err
		}
	}
	return o, nil
}

func isExpected(tt *TaskType, err error) bool {
	return slices.ContainsFunc(tt.Expected, func(e error) bool { return errors.Is(err, e) })
}

func (r *run) execSeq(ctx context.Context, n *node, w *worker, record bool) (outcome, error) {
	var m mark
	var lat *stats.Histogram
	if record {
		m = r.begin(w)
		if n.noChild {
			lat = new(stats.Histogram)
		}
	}
	reps := int64(1)
	switch n.repeat {
	case script.RepeatTimes:
		reps = n.times
	case script.RepeatProp:
		reps, _ = r.rc.PropInt(n.prop) // Bind checked kind and sign
	case script.RepeatExhaust:
		reps = -1
	}
	total, err := r.execReps(ctx, n, w, record && !n.noChild, reps, lat)
	if err != nil {
		return outcome{}, err
	}
	if n.disabled {
		total.count = 0
	}
	if record {
		if err := r.end(n, w, &m, time.Since(m.t0), total, lat); err != nil {
			return outcome{}, err
		}
	}
	return total, nil
}

// execReps runs n's children reps times, or until exhaustion when reps < 0.
func (r *run) execReps(ctx context.Context, n *node, w *worker, childRecord bool, reps int64, lat *stats.Histogram) (outcome, error) {
	var total outcome
	every := r.every.Load()
	phase := int64(w.w.Index) % every
	var i int64
	for rep := int64(0); reps < 0 || rep < reps; rep++ {
		if err := r.cancelled(ctx, n); err != nil {
			return outcome{}, err
		}
		for _, c := range n.children {
			var t0 time.Time
			timed := lat != nil && i%every == phase && c.kind != nodeControl
			if timed {
				t0 = time.Now()
			}
			o, err := r.exec(ctx, c, w, childRecord)
			if err != nil {
				if reps < 0 && errors.Is(err, ErrExhausted) {
					return total, nil
				}
				return outcome{}, err
			}
			if timed {
				lat.Record(time.Since(t0).Nanoseconds())
			}
			if c.kind != nodeControl {
				i++
			}
			total.add(o)
		}
	}
	return total, nil
}

func (r *run) control(ctx context.Context, n *node, w *worker) error {
	if err := r.cancelled(ctx, n); err != nil {
		return err
	}
	var err error
	switch n.control {
	case ctlNewRound:
		r.rc.setRound(r.rc.round.Load() + 1)
		r.readEngineProps()
	case ctlResetInputs:
		err = r.rc.rewindInputs()
	case ctlResetSystem:
		err = r.rc.closeAll(n.erase)
		runtime.GC()
		debug.FreeOSMemory()
		r.origin = time.Now()
	case ctlClearStats:
		err = r.sink.ClearStats()
		r.records.Store(0)
	}
	if err != nil {
		return r.taskErr(n, w, "control", err)
	}
	return nil
}
