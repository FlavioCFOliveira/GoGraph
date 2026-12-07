package perf

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"slices"
	"sync"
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
// automatic name). Unit is the task's work unit; a sequence takes the unit its
// counted tasks share, or "op" when they differ. Round is the round at the
// start; RunNum is the run-wide start order; Parent is the RunNum of the
// enclosing recorded execution, or -1 when there is none. StartNs is the start
// in nanoseconds since the run began or the last ResetSystem; ElapsedNs is the
// monotonic duration of the measured region. Count, Expected and Digest follow
// the counting rules of the package documentation. AllocBytes, AllocObjects
// and GCCycles are the stats.RuntimeSample delta over the measured region
// (process-wide). Overlap is the number of records started on other workers
// while this one ran. Latency is set only on a ">" sequence: the distribution
// of its direct children's executions, sampled per latency.every. Variable
// marks an execution whose work legitimately varies between processes: a
// background item ("&"), a timed sequence (": 5s"), every item beneath one,
// and every sequence whose count and digest sum one; tools that compare the
// work of two processes exclude such records from that check.
//
// A Record is a value; the engine never touches it or its Latency after
// handing it to the Sink, so the receiver owns it and is not subject to
// concurrent mutation.
type Record struct {
	Path         string
	Task         string
	Unit         string
	Round        int
	RunNum       int64
	Parent       int64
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
	Variable     bool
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

// Internal control-flow errors; none of them leaves Run.
var (
	// errStopBackground is the cancellation cause that stops a background
	// item at the end of its sequence. A stop ends loops normally.
	errStopBackground = errors.New("perf: background item stopped")
	// errStopped is returned by an execution that did not start because its
	// background item was stopped.
	errStopped = errors.New("perf: stopped")
	// errPastDeadline is returned by an execution that did not start because
	// its timed sequence's deadline had passed.
	errPastDeadline = errors.New("perf: deadline passed")
)

// Run executes p, streaming records to sink. It stops at the first task error,
// sink error or record-limit breach, and when ctx is cancelled it stops after
// the executions in progress, returning an error wrapping ctx.Err(). Every
// goroutine it starts is joined before it returns. Every state still open when
// the run ends is closed in reverse open order and its error joined to the
// result.
func (e *Engine) Run(ctx context.Context, p *Plan, sink Sink) (err error) {
	r := &run{plan: p, sink: sink, rc: newRunContext(p, sink), start: time.Now()}
	r.readEngineProps()
	w := r.newWorker(Worker{Index: 0, Width: 1}, -1)
	if err := r.instantiate(p.root, w); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, r.rc.closeAll(false))
	}()
	_, err = r.execSerial(ctx, p.root, w, true, nil, time.Now())
	return err
}

type run struct {
	plan  *Plan
	sink  Sink
	rc    *RunContext
	start time.Time

	originNs   atomic.Int64 // StartNs origin: ns after start of the last ResetSystem
	runNum     atomic.Int64
	records    atomic.Int64
	maxRecords atomic.Int64
	every      atomic.Int64
}

// slot is one task instance of a worker and its execution count.
type slot struct {
	t    Task
	iter int64
}

// worker is the per-goroutine execution state: identity, task instances,
// runtime sampler and pacing timer. It is used by exactly one goroutine.
type worker struct {
	w       Worker
	sampler *stats.RuntimeSampler
	taken   int64 // run numbers taken by this worker, for Overlap
	parent  int64 // RunNum of the innermost recorded sequence execution
	slots   []slot
	timer   *time.Timer
}

func (r *run) newWorker(id Worker, parent int64) *worker {
	return &worker{w: id, sampler: stats.NewRuntimeSampler(), parent: parent, slots: make([]slot, r.plan.nslots)}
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

// instantiate creates w's instances of the tasks n runs on w itself: the
// children of a parallel block and background items get their own workers and
// instances when they start.
func (r *run) instantiate(n *node, w *worker) error {
	switch n.kind {
	case nodeTask, nodeReport:
		t, err := n.tt.New(n.params)
		if err == nil && t == nil {
			err = fmt.Errorf("constructor of %q returned a nil task", n.tt.Name)
		}
		if err != nil {
			return &TaskError{Path: n.path, Round: r.rc.Round(), Worker: w.w.Index, Phase: "new", Err: err}
		}
		w.slots[n.slot] = slot{t: t}
	case nodeSeq:
		if n.parallel {
			return nil
		}
		for _, c := range n.children {
			if c.bg {
				continue
			}
			if err := r.instantiate(c, w); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *run) taskErr(n *node, w *worker, phase string, err error) error {
	return &TaskError{Path: n.path, Round: r.rc.Round(), Worker: w.w.Index, Phase: phase, Err: err}
}

// stopped reports whether ctx was cancelled by a background stop.
func stopped(ctx context.Context) bool {
	return ctx.Err() != nil && errors.Is(context.Cause(ctx), errStopBackground)
}

func (r *run) cancelled(ctx context.Context, n *node) error {
	if ctx.Err() == nil {
		return nil
	}
	if stopped(ctx) {
		return errStopped
	}
	return fmt.Errorf("perf: run cancelled before %s: %w", n.path, ctx.Err())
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

// mark holds the start readings of an execution.
type mark struct {
	runNum int64
	taken  int64
	parent int64
	round  int
	sample stats.RuntimeSample
	t0     time.Time
}

// begin takes the start readings of an execution; record says whether it is
// recorded. It returns false, taking no run number, when the start is at or
// after notAfter (a non-zero deadline), so no recorded start ever passes it.
func (r *run) begin(w *worker, record bool, notAfter time.Time) (mark, bool) {
	var m mark
	if record {
		m.sample = w.sampler.Read()
	}
	m.t0 = time.Now()
	if !notAfter.IsZero() && !m.t0.Before(notAfter) {
		return m, false
	}
	if record {
		m.runNum = r.runNum.Add(1) - 1
		m.round = r.rc.Round()
		m.parent = w.parent
		w.taken++
		m.taken = w.taken
	}
	return m, true
}

func (r *run) end(n *node, w *worker, m *mark, elapsed time.Duration, o outcome, lat *stats.Histogram) error {
	d := w.sampler.Read().Delta(m.sample)
	started := r.runNum.Load() - m.runNum - 1
	return r.emit(&Record{
		Path:         n.path,
		Task:         n.name,
		Unit:         n.unit,
		Round:        m.round,
		RunNum:       m.runNum,
		Parent:       m.parent,
		Worker:       w.w.Index,
		StartNs:      m.t0.Sub(r.start).Nanoseconds() - r.originNs.Load(),
		ElapsedNs:    elapsed.Nanoseconds(),
		Count:        o.count,
		Expected:     o.expected,
		Digest:       o.digest,
		AllocBytes:   d.AllocBytes,
		AllocObjects: d.AllocObjects,
		GCCycles:     d.GCCycles,
		Overlap:      started - (w.taken - m.taken),
		Latency:      lat,
		Variable:     n.variable,
	})
}

// exec runs one execution of n; record says whether it emits a record and
// notAfter is the deadline of the timed sequence n belongs to (zero: none).
func (r *run) exec(ctx context.Context, n *node, w *worker, record bool, notAfter time.Time) (outcome, error) {
	switch n.kind {
	case nodeControl:
		return outcome{}, r.control(ctx, n, w)
	case nodeReport:
		return outcome{}, r.execReport(ctx, n, w)
	case nodeSeq:
		if n.parallel {
			return r.execPar(ctx, n, w, record, notAfter)
		}
		return r.execSeq(ctx, n, w, record, notAfter)
	default:
		return r.execTask(ctx, n, w, record, notAfter)
	}
}

func (r *run) execTask(ctx context.Context, n *node, w *worker, record bool, notAfter time.Time) (outcome, error) {
	if err := r.cancelled(ctx, n); err != nil {
		return outcome{}, err
	}
	s := &w.slots[n.slot]
	if err := s.t.Setup(ctx, r.rc); err != nil {
		return outcome{}, r.taskErr(n, w, "setup", err)
	}
	m, ok := r.begin(w, record, notAfter)
	if !ok {
		if err := s.t.Teardown(ctx, r.rc, Result{}); err != nil {
			return outcome{}, r.taskErr(n, w, "teardown", err)
		}
		return outcome{}, errPastDeadline
	}
	id := w.w
	id.Iter = s.iter
	s.iter++
	res, doErr := s.t.Do(ctx, r.rc, id)
	elapsed := time.Since(m.t0)
	tdErr := s.t.Teardown(ctx, r.rc, res)

	o := outcome{count: res.Count, digest: res.Digest}
	switch {
	case doErr == nil:
	case ctx.Err() != nil && errors.Is(doErr, ctx.Err()) && stopped(ctx):
		// A background item asked to stop reports what it did.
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

// execReport runs a report task: never timed, recorded or counted.
func (r *run) execReport(ctx context.Context, n *node, w *worker) error {
	if err := r.cancelled(ctx, n); err != nil {
		return err
	}
	t := w.slots[n.slot].t
	if err := t.Setup(ctx, r.rc); err != nil {
		return r.taskErr(n, w, "setup", err)
	}
	res, err := t.Do(ctx, r.rc, w.w)
	if err != nil {
		return r.taskErr(n, w, "do", err)
	}
	if err := t.Teardown(ctx, r.rc, res); err != nil {
		return r.taskErr(n, w, "teardown", err)
	}
	return nil
}

func isExpected(tt *TaskType, err error) bool {
	return slices.ContainsFunc(tt.Expected, func(e error) bool { return errors.Is(err, e) })
}

func (r *run) execSeq(ctx context.Context, n *node, w *worker, record bool, notAfter time.Time) (outcome, error) {
	if err := r.cancelled(ctx, n); err != nil {
		return outcome{}, err
	}
	m, ok := r.begin(w, record, notAfter)
	if !ok {
		return outcome{}, errPastDeadline
	}
	var lat *stats.Histogram
	if record && n.noChild {
		lat = new(stats.Histogram)
	}
	prev := w.parent
	if record {
		w.parent = m.runNum
	}
	total, err := r.execSerial(ctx, n, w, record && !n.noChild, lat, m.t0)
	w.parent = prev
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

// repetitions returns how often n repeats its children (serial) or how many
// times its children are replicated (parallel); -1 means until exhaustion or
// until the deadline.
func (r *run) repetitions(n *node) int64 {
	switch n.repeat {
	case script.RepeatTimes:
		return n.times
	case script.RepeatProp:
		v, _ := r.rc.PropInt(n.prop) // Bind checked kind and sign
		return v
	case script.RepeatExhaust, script.RepeatFor:
		return -1
	default:
		return 1
	}
}

// execSerial runs the children of the serial sequence n, which started at t0:
// repeated, timed and paced as declared, with its background items stopped
// and joined at the end.
func (r *run) execSerial(ctx context.Context, n *node, w *worker, childRecord bool, lat *stats.Histogram, t0 time.Time) (outcome, error) {
	var deadline time.Time
	if n.dur > 0 {
		deadline = t0.Add(n.dur)
	}
	var pace *pacer
	if n.stepNs > 0 {
		pace = &pacer{start: t0, stepNs: n.stepNs}
	}
	if !n.hasBg {
		return r.loop(ctx, n, w, childRecord, lat, deadline, pace, nil)
	}
	g := newBgGroup(ctx)
	total, err := r.loop(g.fgCtx, n, w, childRecord, lat, deadline, pace, g)
	bo, bgErr := g.stop()
	switch {
	case bgErr != nil:
		return outcome{}, bgErr
	case err != nil:
		return outcome{}, err
	}
	total.add(bo)
	return total, nil
}

// endsLoop reports whether err ends a loop normally: a background stop, a
// passed deadline, or exhaustion inside ": *".
func endsLoop(n *node, err error) bool {
	return errors.Is(err, errStopped) || errors.Is(err, errPastDeadline) ||
		(n.repeat == script.RepeatExhaust && errors.Is(err, ErrExhausted))
}

func (r *run) loop(ctx context.Context, n *node, w *worker, childRecord bool, lat *stats.Histogram,
	deadline time.Time, pace *pacer, g *bgGroup) (outcome, error) {
	var total outcome
	reps := r.repetitions(n)
	every := r.every.Load()
	phase := int64(w.w.Index) % every
	var i int64
	for rep := int64(0); reps < 0 || rep < reps; rep++ {
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return total, nil
		}
		for _, c := range n.children {
			if err := r.cancelled(ctx, n); err != nil {
				if endsLoop(n, err) {
					return total, nil
				}
				return outcome{}, err
			}
			if c.bg {
				g.start(r, c, w, childRecord)
				continue
			}
			if pace != nil && c.counted() {
				if err := pace.wait(ctx, w, deadline); err != nil {
					if endsLoop(n, err) {
						return total, nil
					}
					return outcome{}, fmt.Errorf("perf: run cancelled before %s: %w", c.path, err)
				}
			}
			timed := lat != nil && i%every == phase && c.counted()
			var ts time.Time
			if timed {
				ts = time.Now()
			}
			o, err := r.exec(ctx, c, w, childRecord, deadline)
			if err != nil {
				if endsLoop(n, err) {
					return total, nil
				}
				return outcome{}, err
			}
			if timed {
				lat.Record(time.Since(ts).Nanoseconds())
			}
			if c.counted() {
				i++
			}
			total.add(o)
		}
	}
	return total, nil
}

// pacer is the absolute start timeline of a paced sequence execution:
// operation k starts at start + k·step. One pacer is shared by every worker of
// a paced parallel block, so the block's operations, not its goroutine
// starts, are paced.
type pacer struct {
	start  time.Time
	stepNs float64
	next   atomic.Int64
}

// wait blocks until the next operation's start. It returns errPastDeadline
// when that start is at or after deadline, and errStopped or ctx.Err() when
// ctx ends first.
func (p *pacer) wait(ctx context.Context, w *worker, deadline time.Time) error {
	k := p.next.Add(1) - 1
	at := p.start.Add(time.Duration(float64(k) * p.stepNs))
	if !deadline.IsZero() && !at.Before(deadline) {
		return errPastDeadline
	}
	d := time.Until(at)
	if d <= 0 {
		return nil
	}
	if w.timer == nil {
		w.timer = time.NewTimer(d)
	} else {
		w.timer.Reset(d)
	}
	select {
	case <-w.timer.C:
		return nil
	case <-ctx.Done():
		w.timer.Stop()
		if stopped(ctx) {
			return errStopped
		}
		return ctx.Err()
	}
}

// bgGroup owns the background items started by one sequence execution. Its
// foreground context is cancelled when an item fails; its background context
// is cancelled with errStopBackground when the sequence's children finish.
type bgGroup struct {
	fgCtx    context.Context //nolint:containedctx // the group scopes one sequence execution; it never outlives the call that creates it
	fgCancel context.CancelCauseFunc
	bgCtx    context.Context //nolint:containedctx // see fgCtx
	bgStop   context.CancelCauseFunc

	wg    sync.WaitGroup
	mu    sync.Mutex
	total outcome
	err   error
}

func newBgGroup(ctx context.Context) *bgGroup {
	g := &bgGroup{}
	g.fgCtx, g.fgCancel = context.WithCancelCause(ctx)
	g.bgCtx, g.bgStop = context.WithCancelCause(g.fgCtx)
	return g
}

func (g *bgGroup) fail(err error) {
	g.mu.Lock()
	if g.err == nil {
		g.err = err
	}
	g.mu.Unlock()
	g.fgCancel(err)
}

// start runs item c in the background on a worker of its own that keeps the
// identity of the starting worker w.
func (g *bgGroup) start(r *run, c *node, w *worker, record bool) {
	bw := r.newWorker(w.w, w.parent)
	if err := r.instantiate(c, bw); err != nil {
		g.fail(err)
		return
	}
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		o, err := r.exec(g.bgCtx, c, bw, record, time.Time{})
		switch {
		case err == nil:
			g.mu.Lock()
			g.total.add(o)
			g.mu.Unlock()
		case errors.Is(err, errStopped):
		default:
			g.fail(err)
		}
	}()
}

// stop stops and joins every item, and returns their summed outcome and the
// first failure.
func (g *bgGroup) stop() (outcome, error) {
	g.bgStop(errStopBackground)
	g.wg.Wait()
	g.fgCancel(nil)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.total, g.err
}

// workerOut is what one parallel worker produced.
type workerOut struct {
	o   outcome
	lat *stats.Histogram
}

// parFirst keeps the first failure of a parallel block.
type parFirst struct {
	once sync.Once
	err  error
}

// execPar runs the parallel block n: reps×k workers behind a start barrier,
// joined before it returns.
func (r *run) execPar(ctx context.Context, n *node, w *worker, record bool, notAfter time.Time) (outcome, error) {
	if err := r.cancelled(ctx, n); err != nil {
		return outcome{}, err
	}
	if !notAfter.IsZero() && !time.Now().Before(notAfter) {
		return outcome{}, errPastDeadline
	}
	k := int64(len(n.children))
	reps := r.repetitions(n)
	if reps < 0 { // RepeatFor: one worker per child, each until the deadline
		reps = 1
	}
	width := int(reps * k)
	childRecord := record && !n.noChild
	every := r.every.Load()

	pctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	ws := make([]*worker, width)
	for i := range ws {
		ws[i] = r.newWorker(Worker{Index: i, Width: width}, w.parent)
		if err := r.instantiate(n.children[int64(i)%k], ws[i]); err != nil {
			return outcome{}, err
		}
	}
	outs := make([]workerOut, width)
	var first parFirst
	var wg, ready sync.WaitGroup
	start := make(chan struct{})
	var deadline time.Time
	var pace *pacer
	if n.stepNs > 0 {
		pace = &pacer{stepNs: n.stepNs}
	}
	wg.Add(width)
	ready.Add(width)
	for i, cw := range ws {
		go func(i int, cw *worker) {
			defer wg.Done()
			ready.Done()
			<-start // release every worker at once: a staggered start hides contention
			if record && n.noChild {
				outs[i].lat = new(stats.Histogram)
			}
			o, err := r.runWorker(pctx, n.children[int64(i)%k], cw, childRecord, outs[i].lat, every, deadline, pace)
			outs[i].o = o
			if err != nil {
				first.once.Do(func() { first.err = err })
				cancel(err)
			}
		}(i, cw)
	}
	ready.Wait()
	m, ok := r.begin(w, record, notAfter)
	if ok {
		if n.dur > 0 {
			deadline = m.t0.Add(n.dur)
		}
		if pace != nil {
			pace.start = m.t0
		}
		if record {
			for _, cw := range ws {
				cw.parent = m.runNum
			}
		}
	} else {
		cancel(errPastDeadline)
	}
	close(start)
	wg.Wait()
	elapsed := time.Since(m.t0)
	if !ok {
		return outcome{}, errPastDeadline
	}
	if first.err != nil {
		return outcome{}, first.err
	}
	if err := r.cancelled(ctx, n); err != nil && !errors.Is(err, errStopped) {
		return outcome{}, err
	}

	var total outcome
	var lat *stats.Histogram
	if record && n.noChild {
		lat = new(stats.Histogram)
	}
	for i := range outs {
		total.count += outs[i].o.count
		total.expected += outs[i].o.expected
		total.digest = total.digest*0x100000001b3 + mix64(outs[i].o.digest)
		if lat != nil {
			lat.Merge(outs[i].lat)
		}
	}
	if n.disabled {
		total.count = 0
	}
	if record {
		if err := r.end(n, w, &m, elapsed, total, lat); err != nil {
			return outcome{}, err
		}
	}
	return total, nil
}

// runWorker runs child c on cw: once, or repeatedly until deadline when the
// block is timed, each start paced when the block is paced.
func (r *run) runWorker(ctx context.Context, c *node, cw *worker, record bool, lat *stats.Histogram,
	every int64, deadline time.Time, pace *pacer) (outcome, error) {
	var total outcome
	phase := int64(cw.w.Index) % every
	for i := int64(0); ; i++ {
		if pace != nil {
			if err := pace.wait(ctx, cw, deadline); err != nil {
				if errors.Is(err, errPastDeadline) || errors.Is(err, errStopped) {
					return total, nil
				}
				return outcome{}, fmt.Errorf("perf: run cancelled before %s: %w", c.path, err)
			}
		}
		timed := lat != nil && i%every == phase
		var ts time.Time
		if timed {
			ts = time.Now()
		}
		o, err := r.exec(ctx, c, cw, record, deadline)
		if err != nil {
			if errors.Is(err, errPastDeadline) || errors.Is(err, errStopped) {
				return total, nil
			}
			return outcome{}, err
		}
		if timed {
			lat.Record(time.Since(ts).Nanoseconds())
		}
		total.add(o)
		if deadline.IsZero() {
			return total, nil
		}
	}
}

// mix64 is the splitmix64 finaliser: it spreads a worker's digest before the
// ordered fold, so equal digests on different workers do not cancel.
func mix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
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
		r.originNs.Store(time.Since(r.start).Nanoseconds())
	case ctlClearStats:
		err = r.sink.ClearStats()
		r.records.Store(0)
	}
	if err != nil {
		return r.taskErr(n, w, "control", err)
	}
	return nil
}
