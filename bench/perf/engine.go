package perf

import (
	"context"
	"errors"
	"fmt"
	"math"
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
// Identity: Path is the "/"-joined names from the top-level item down to this
// one; Task is this item's name (a task's canonical invocation, or a
// sequence's label or automatic name). Unit is the task's work unit; a
// sequence takes the unit its counted tasks share, or "op" when they differ.
// Round is the round at the start; RunNum is the run-wide start order; Parent
// is the RunNum of the enclosing recorded execution, or -1 when there is none;
// Worker is the index of the worker that ran it.
//
// Time: OriginNs is the time from the run's start to the origin of StartNs,
// the last ResetSystem before this execution began (0 when there was none),
// so OriginNs+StartNs is the start on one run-wide timeline. WindowNs is the
// time between the execution's start and end clock readings, so
// [OriginNs+StartNs, OriginNs+StartNs+WindowNs] is the interval in which it
// actually ran. ElapsedNs, at most WindowNs except for a parallel or paced
// execution whose definition below says otherwise, is the measured duration
// in nanoseconds:
//
//   - a task: its Do, between two monotonic clock readings;
//   - a serial sequence: its window minus the framework's own work inside it
//     (record emission, allocation reads, latency bookkeeping, parallel-block
//     setup, background starts and joins of records), which the engine
//     brackets with clock readings and subtracts exactly;
//   - a parallel block: the longest worker timeline from the release barrier
//     to the worker's end, each minus that worker's framework work;
//   - a paced sequence or block (": N : R/s"): the virtual timeline in which
//     operation k starts at max(its scheduled start t0+k/R, the virtual end of
//     the previous operation on its worker) and lasts its measured span minus
//     framework work, closed no earlier than t0+n/R for its n operations, so a
//     sequence that keeps up reports exactly n/R.
//
// Every enclosing record sees a child as exactly the child's ElapsedNs. The
// residue the engine cannot remove is the cost of the clock readings that
// delimit the brackets (docs/benchmark-framework.md, "Framework overhead").
//
// Work: Count, Expected and Digest follow the counting rules of the package
// documentation; Background is the part of Count contributed by background
// items ("&") started inside this execution, included in Count.
//
// Allocation: AllocMeasured reports that AllocBytes, AllocObjects and
// GCCycles hold the exact allocation of the measured region (runtime
// MemStats TotalAlloc, Mallocs and NumGC deltas), framework work excluded.
// They are measured only with the alloc.exact property, only on the run's
// main worker, and only when no other benchmark goroutine ran during the
// window and no framework allocation that could not be excluded exactly
// occurred in it; otherwise AllocMeasured is false and the three are zero.
// Allocation figures of a record that ran beside other workers would count
// their allocations too, so they are never produced.
//
// Concurrency and pacing: Overlap is the number of records that started on
// other workers while this one ran, its own descendants on parallel workers
// included; records already running when it started are not counted.
// PaceStarts, PaceLateNs and PaceLateMaxNs are set on a paced sequence or
// block: the number of paced starts and the sum and maximum of the time by
// which a start that waited for its slot began after the slot (the timer's
// lateness, a framework artefact that is excluded from ElapsedNs and Latency).
//
// Latency is set only on a ">" sequence or block: the distribution of its
// direct children's executions, sampled per latency.every. A sample is the
// child's ElapsedNs, plus, in a paced sequence, the child's virtual queueing
// delay behind its scheduled start (response time, free of coordinated
// omission). Variable marks an execution whose work legitimately varies
// between processes: a background item ("&"), a timed sequence (": 5s"),
// every item beneath one, and every sequence whose count and digest sum one;
// tools that compare the work of two processes exclude such records from that
// check.
//
// Fixture copies TaskType.Fixture of the record's task (false for sequences):
// the record measures a fixture or state build, not steady-state throughput.
//
// A Record is a value. Its Latency histogram is owned by the engine and is
// valid only during the Sink.Emit call that receives the record: the engine
// reuses it afterwards, so a Sink that keeps the record must copy the
// histogram.
type Record struct {
	Path          string
	Task          string
	Unit          string
	Round         int
	RunNum        int64
	Parent        int64
	Worker        int
	OriginNs      int64
	StartNs       int64
	WindowNs      int64
	ElapsedNs     int64
	Count         int64
	Background    int64
	Expected      int64
	Digest        uint64
	AllocMeasured bool
	AllocBytes    uint64
	AllocObjects  uint64
	GCCycles      uint64
	Overlap       int64
	PaceStarts    int64
	PaceLateNs    int64
	PaceLateMaxNs int64
	Latency       *stats.Histogram
	Variable      bool
	Fixture       bool
}

// Sink receives the records of a run as they are produced, and the
// ClearStats control. An error from either method aborts the run. Emit takes
// the Record by value so that emitting allocates nothing; Record.Latency is
// valid only during the call.
//
// Records of parallel workers and background items are handed to the Sink
// after their block or item ends, in worker order, from the goroutine that
// started them; records of the main worker are handed over as they end.
// Implementations must nevertheless be safe for concurrent use.
type Sink interface {
	Emit(rec Record) error
	// ClearStats discards the records emitted so far, as Lucene's ClearStats
	// task does, so that warm-up phases can be excluded.
	ClearStats() error
}

// TaskError reports the failure that aborted a run: which item, in which
// round, on which worker, in which phase ("setup", "do", "verify",
// "teardown", "control", "new").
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

// maxSlack bounds the part of a pacing wait spent polling the clock instead
// of sleeping: a timer alone wakes 100 µs to 1 ms late (audit R1).
const maxSlack = 5 * time.Millisecond

// Run executes p, streaming records to sink. It stops at the first task error,
// sink error or record-limit breach, and when ctx is cancelled it stops after
// the executions in progress, returning an error wrapping ctx.Err(). Every
// goroutine it starts is joined before it returns. Every state still open when
// the run ends is closed in reverse open order and its error joined to the
// result.
func (e *Engine) Run(ctx context.Context, p *Plan, sink Sink) (err error) {
	r := &run{plan: p, sink: sink, rc: newRunContext(p, sink), start: time.Now(), paced: make(map[*node]bool)}
	r.readEngineProps()
	r.markPaced(p.root)
	w := r.newWorker(Worker{Index: 0, Width: 1}, -1, p.root)
	w.main = true
	w.sampler = stats.NewRuntimeSampler()
	if err := r.instantiate(p.root, w); err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, r.rc.closeAll(false))
	}()
	_, _, err = r.execSerial(ctx, p.root, w, true, nil, time.Now())
	return err
}

type run struct {
	plan  *Plan
	sink  Sink
	rc    *RunContext
	start time.Time
	paced map[*node]bool // read-only after Run starts: the subtree holds a paced sequence

	originNs   atomic.Int64 // StartNs origin: ns after start of the last ResetSystem
	runNum     atomic.Int64
	records    atomic.Int64
	maxRecords atomic.Int64
	every      atomic.Int64
	exact      atomic.Bool
}

// slot is one task instance of a worker and its execution count.
type slot struct {
	t    Task
	v    Verifier    // t as a Verifier, or nil: asserted once, outside every measured window
	ws   WorkerSetup // t as a WorkerSetup, or nil: asserted once, likewise
	iter int64
}

// paceAcc accumulates a worker's paced starts and their timer lateness.
type paceAcc struct {
	starts, lateSum, lateMax int64
}

func (a *paceAcc) add(o paceAcc) {
	a.starts += o.starts
	a.lateSum += o.lateSum
	a.lateMax = max(a.lateMax, o.lateMax)
}

// pending is a record buffered by a worker that is not the main worker, in
// a pointer-free form, so a large buffer adds no work to the garbage
// collector's marking during the measured block. node indexes Plan.nodes and
// lat the worker's copies of latency histograms (-1: none). Records of
// non-main workers never carry allocation figures.
type pending struct {
	runNum, parent, origin, start, window, elapsed int64
	count, background, expected, overlap           int64
	paceStarts, paceLateNs, paceLateMaxNs          int64
	digest                                         uint64
	node, lat, worker                              int32
	round                                          int32
}

// worker is the per-goroutine execution state. It is used by exactly one
// goroutine.
type worker struct {
	w       Worker
	main    bool                  // the run's main worker: emits directly and may read allocation counters
	sampler *stats.RuntimeSampler // main worker only
	taken   int64                 // run numbers taken by this worker, for Overlap
	parent  int64                 // RunNum of the innermost recorded sequence execution
	slots   []slot
	timer   *time.Timer

	bgRunning int                 // background items started from this worker and still running
	taint     uint64              // framework allocations that could not be excluded exactly
	ovNs      int64               // framework time on this goroutine, cumulative
	ovAlloc   stats.RuntimeSample // framework allocation excluded exactly, cumulative (main worker)

	latBuf   *stats.Histogram // histogram of this worker's recorded ">" executions, reused
	lat      *stats.Histogram // handoff: histogram the next execution records its sample into
	latDelay int64            // handoff: the next execution's virtual queueing delay (paced)

	vEnd time.Time // paced: virtual end of this worker's previous operation
	pace paceAcc

	pend     []pending // records of a non-main worker, handed over when its block or item ends
	pendLat  []stats.Histogram
	reserved bool // the records.max budget of every record w can emit was taken when w was created
}

func (r *run) newWorker(id Worker, parent int64, root *node) *worker {
	w := &worker{w: id, parent: parent, slots: make([]slot, r.plan.nslots)}
	if r.paced[root] {
		w.timer = time.NewTimer(time.Hour)
		w.timer.Stop()
	}
	return w
}

// takeLat returns and clears the latency handoff of w.
func (w *worker) takeLat() (*stats.Histogram, int64) {
	h, d := w.lat, w.latDelay
	w.lat, w.latDelay = nil, 0
	return h, d
}

type outcome struct {
	count      int64
	expected   int64
	background int64
	digest     uint64
}

func (o *outcome) add(c outcome) {
	o.count += c.count
	o.expected += c.expected
	o.background += c.background
	o.digest += c.digest
}

func (r *run) readEngineProps() {
	maxRec, _ := r.rc.PropInt(PropRecordsMax)  // registered by NewRegistry, validated by Bind
	every, _ := r.rc.PropInt(PropLatencyEvery) // registered by NewRegistry, validated by Bind
	exact, _ := r.rc.PropBool(PropAllocExact)  // registered by NewRegistry, validated by Bind
	r.maxRecords.Store(maxRec)
	r.every.Store(every)
	r.exact.Store(exact)
}

// markPaced fills r.paced: whether n's subtree holds a paced sequence.
func (r *run) markPaced(n *node) bool {
	p := n.stepNs > 0
	for _, c := range n.children {
		p = r.markPaced(c) || p
	}
	r.paced[n] = p
	return p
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
		v, _ := t.(Verifier)
		ws, _ := t.(WorkerSetup)
		w.slots[n.slot] = slot{t: t, v: v, ws: ws}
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

// ---- framework brackets ----

// bracket is an interval of framework work on one worker: its time is
// subtracted from every enclosing record, and so is its allocation when it is
// exact (read on the main worker with alloc.exact while no other benchmark
// goroutine runs).
type bracket struct {
	t     time.Time
	s     stats.RuntimeSample
	exact bool
	on    bool // the bracket is open (the zero bracket is none)
}

// exactNow reports whether w may read the allocation counters now: the reads
// stop the world, which must never pause another goroutine's measured work.
func (r *run) exactNow(w *worker) bool {
	return w.main && w.bgRunning == 0 && r.exact.Load()
}

// open starts a bracket on w; allocates says whether the framework work in
// it may allocate. An allocating bracket that cannot be read exactly taints
// w: no enclosing record of w gets allocation figures.
func (r *run) open(w *worker, allocates bool) bracket {
	b := bracket{t: time.Now(), on: true}
	if allocates {
		if r.exactNow(w) {
			b.exact = true
			b.s = w.sampler.Read()
		} else {
			w.taint++
		}
	}
	return b
}

// close ends b on w.
func (r *run) close(w *worker, b *bracket) {
	if b.exact {
		w.ovAlloc = w.ovAlloc.Add(w.sampler.Read().Delta(b.s))
	}
	w.ovNs += time.Since(b.t).Nanoseconds()
}

// ---- record emission ----

// out hands rec, the record of n, to the sink within the records.max budget:
// directly on the main worker, else into w's buffer, which its block or item
// hands over when it ends. A buffer that must grow allocates, which taints w.
func (r *run) out(w *worker, n *node, rec *Record) error {
	if !w.reserved {
		if err := r.reserve(1, rec.Path); err != nil {
			return err
		}
	}
	if w.main {
		return r.emit(rec)
	}
	w.buffer(n, rec)
	return nil
}

// reserve takes k records of the records.max budget.
func (r *run) reserve(k int64, path string) error {
	if r.records.Add(k) > r.maxRecords.Load() {
		return fmt.Errorf("%w: more than %d records at %s; raise %s or add ClearStats",
			ErrRecordLimit, r.maxRecords.Load(), path, PropRecordsMax)
	}
	return nil
}

func (r *run) emit(rec *Record) error {
	if err := r.sink.Emit(*rec); err != nil {
		return fmt.Errorf("perf: sink rejected record of %s: %w", rec.Path, err)
	}
	return nil
}

// buffer appends rec, the record of n, and a copy of its latency histogram
// to w's buffer.
func (w *worker) buffer(n *node, rec *Record) {
	p := pending{
		runNum: rec.RunNum, parent: rec.Parent, origin: rec.OriginNs, start: rec.StartNs, window: rec.WindowNs,
		elapsed: rec.ElapsedNs, count: rec.Count, background: rec.Background, expected: rec.Expected,
		overlap: rec.Overlap, paceStarts: rec.PaceStarts, paceLateNs: rec.PaceLateNs, paceLateMaxNs: rec.PaceLateMaxNs,
		digest: rec.Digest, node: n.id, lat: -1, worker: int32(rec.Worker), round: int32(rec.Round), //nolint:gosec // G115: worker < parallel.max, round < 2^31
	}
	w.addPending(&p, rec.Latency)
}

func (w *worker) addPending(p *pending, lat *stats.Histogram) {
	if lat != nil {
		if len(w.pendLat) == cap(w.pendLat) {
			w.taint++
		}
		w.pendLat = append(w.pendLat, *lat)
	}
	if len(w.pend) == cap(w.pend) {
		w.taint++
	}
	w.pend = append(w.pend, *p)
	if lat != nil {
		w.pend[len(w.pend)-1].lat = int32(len(w.pendLat) - 1) //nolint:gosec // G115: bounded by records.max
	}
}

// handOver moves the buffered records of from to w: to the sink when w is
// the main worker, else into w's buffer. It runs inside a bracket of w.
func (r *run) handOver(w, from *worker) error {
	for i := range from.pend {
		p := &from.pend[i]
		var lat *stats.Histogram
		if p.lat >= 0 {
			lat = &from.pendLat[p.lat]
		}
		if !w.main {
			w.addPending(p, lat)
			continue
		}
		n := r.plan.nodes[p.node]
		rec := Record{
			Path: n.path, Task: n.name, Unit: n.unit, Round: int(p.round), RunNum: p.runNum, Parent: p.parent,
			Worker: int(p.worker), OriginNs: p.origin, StartNs: p.start, WindowNs: p.window, ElapsedNs: p.elapsed,
			Count: p.count, Background: p.background, Expected: p.expected, Digest: p.digest, Overlap: p.overlap,
			PaceStarts: p.paceStarts, PaceLateNs: p.paceLateNs, PaceLateMaxNs: p.paceLateMaxNs, Latency: lat, Variable: n.variable, Fixture: n.fixture(),
		}
		if err := r.emit(&rec); err != nil {
			return err
		}
	}
	w.taint += from.taint
	from.pend, from.pendLat = nil, nil
	return nil
}

// unknownCount marks a record count that is not known before execution.
const unknownCount = -1

// counts returns how many records, and how many of them carry a latency
// histogram, one execution of n emits when record says whether n itself is
// recorded; unknownCount when it depends on time, exhaustion or background
// work. Counts saturate at records.max, which no run may exceed.
func (r *run) counts(n *node, record bool) (recs, lats int64) {
	switch n.kind {
	case nodeTask:
		if record {
			return 1, 0
		}
		return 0, 0
	case nodeControl, nodeReport:
		return 0, 0
	}
	var own, ownLat int64
	if record {
		own = 1
		if n.noChild {
			ownLat = 1
		}
	}
	childRecord := record && !n.noChild
	var cr, cl int64
	for _, c := range n.children {
		x, y := r.counts(c, childRecord)
		if c.bg && (x != 0 || y != 0) {
			return unknownCount, unknownCount
		}
		if c.bg {
			continue
		}
		if x < 0 || y < 0 {
			return unknownCount, unknownCount
		}
		cr, cl = r.satAdd(cr, x), r.satAdd(cl, y)
	}
	reps := r.repetitions(n)
	if reps < 0 {
		if cr == 0 && cl == 0 {
			return own, ownLat
		}
		return unknownCount, unknownCount
	}
	return r.satAdd(r.satMul(reps, cr), own), r.satAdd(r.satMul(reps, cl), ownLat)
}

func (r *run) satAdd(a, b int64) int64 { return min(a+b, r.maxRecords.Load()) }

func (r *run) satMul(a, b int64) int64 {
	m := r.maxRecords.Load()
	if a != 0 && b > m/a {
		return m
	}
	return min(a*b, m)
}

// ---- measurement of one execution ----

// mark holds the start readings of an execution.
type mark struct {
	runNum   int64
	taken    int64
	parent   int64
	round    int
	origin   int64
	measured bool
	taint    uint64
	s0       stats.RuntimeSample
	ov0      int64
	oa0      stats.RuntimeSample
	pace0    paceAcc
	t0       time.Time
}

// begin takes the start readings of an execution and closes pre, the
// bracket of framework work that prepared it (the zero bracket: none); record
// says whether the execution is recorded. It returns false when the
// execution is not admitted because its admission reading is at or after
// notAfter (a non-zero deadline). A recorded execution is admitted, and takes
// its run number, before its start reading: the run-number increment is
// shared by every worker, so it must stay outside the measured region. Its
// start therefore follows its admission by that increment; an unrecorded
// execution's start reading is its admission reading.
func (r *run) begin(w *worker, record bool, notAfter time.Time, pre bracket) (mark, bool) {
	var m mark
	if record {
		if !pre.on {
			pre = bracket{t: time.Now(), on: true} // the bookkeeping below is framework work
		}
		if !notAfter.IsZero() && !time.Now().Before(notAfter) {
			r.refuse(w, &m, pre)
			return m, false
		}
		m.runNum = r.runNum.Add(1) - 1
		m.round = r.rc.Round()
		m.parent = w.parent
		m.origin = r.originNs.Load()
		w.taken++
		m.taken = w.taken
		if r.exactNow(w) {
			m.s0 = w.sampler.Read()
			m.measured = true
		}
	}
	var preEnd stats.RuntimeSample
	if pre.exact {
		preEnd = m.s0
		if !m.measured {
			preEnd = w.sampler.Read()
		}
	}
	m.t0 = time.Now()
	if pre.on {
		w.ovNs += m.t0.Sub(pre.t).Nanoseconds()
		if pre.exact {
			w.ovAlloc = w.ovAlloc.Add(preEnd.Delta(pre.s))
		}
	}
	m.ov0, m.oa0, m.taint, m.pace0 = w.ovNs, w.ovAlloc, w.taint, w.pace
	if !record && !notAfter.IsZero() && !m.t0.Before(notAfter) {
		return m, false
	}
	return m, true
}

// refuse closes pre for an execution that was not admitted.
func (r *run) refuse(w *worker, m *mark, pre bracket) {
	if pre.exact {
		w.ovAlloc = w.ovAlloc.Add(w.sampler.Read().Delta(pre.s))
	}
	m.t0 = time.Now()
	w.ovNs += m.t0.Sub(pre.t).Nanoseconds()
	m.ov0, m.oa0, m.taint, m.pace0 = w.ovNs, w.ovAlloc, w.taint, w.pace
}

// settle makes every enclosing record of w see the execution that began at m
// and ended at t1 as exactly elapsed: the rest of its window is framework
// work (or, when paced, time outside its virtual timeline).
func settle(w *worker, m *mark, t1 time.Time, elapsed int64) {
	w.ovNs = m.ov0 + t1.Sub(m.t0).Nanoseconds() - elapsed
}

// endReading opens the post bracket of an execution that ended at t1: when
// the execution is measured it also takes the end allocation reading, which
// is the bracket's start.
func (r *run) endReading(w *worker, m *mark, t1 time.Time) (bracket, stats.RuntimeSample) {
	b := bracket{t: t1}
	if m.measured && r.exactNow(w) {
		b.s = w.sampler.Read()
		b.exact = true
		return b, b.s
	}
	return b, stats.RuntimeSample{}
}

// record builds the record of n's execution from its readings. s1 is the end
// allocation reading when post is exact.
func (r *run) record(n *node, w *worker, m *mark, post *bracket, s1 stats.RuntimeSample, elapsed int64, o outcome, lat *stats.Histogram) Record {
	window := post.t.Sub(m.t0).Nanoseconds()
	started := r.runNum.Load() - m.runNum - 1
	rec := Record{
		Path:       n.path,
		Task:       n.name,
		Unit:       n.unit,
		Round:      m.round,
		RunNum:     m.runNum,
		Parent:     m.parent,
		Worker:     w.w.Index,
		OriginNs:   m.origin,
		StartNs:    m.t0.Sub(r.start).Nanoseconds() - m.origin,
		WindowNs:   window,
		ElapsedNs:  elapsed,
		Count:      o.count,
		Background: o.background,
		Expected:   o.expected,
		Digest:     o.digest,
		Overlap:    started - (w.taken - m.taken),
		Latency:    lat,
		Variable:   n.variable,
		Fixture:    n.fixture(),
	}
	if post.exact && w.taint == m.taint {
		d := s1.Delta(m.s0).Delta(w.ovAlloc.Delta(m.oa0))
		rec.AllocMeasured = true
		rec.AllocBytes, rec.AllocObjects, rec.GCCycles = d.AllocBytes, d.AllocObjects, d.GCCycles
	}
	if n.stepNs > 0 {
		var p paceAcc
		p.starts = w.pace.starts - m.pace0.starts
		p.lateSum = w.pace.lateSum - m.pace0.lateSum
		p.lateMax = w.pace.lateMax
		rec.PaceStarts, rec.PaceLateNs, rec.PaceLateMaxNs = p.starts, p.lateSum, p.lateMax
	}
	return rec
}

// emitIn emits rec inside the post bracket: an emission that the bracket
// cannot read exactly may allocate in the sink, which taints the main worker.
func (r *run) emitIn(w *worker, n *node, post *bracket, rec *Record) error {
	if w.main && !post.exact {
		w.taint++
	}
	return r.out(w, n, rec)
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
	h, delay := w.takeLat()
	if err := r.cancelled(ctx, n); err != nil {
		return outcome{}, err
	}
	s := &w.slots[n.slot]
	id := w.w
	id.Iter = s.iter
	var setupErr error
	if s.ws != nil {
		setupErr = s.ws.SetupWorker(ctx, r.rc, id)
	} else {
		setupErr = s.t.Setup(ctx, r.rc)
	}
	if setupErr != nil {
		return outcome{}, r.taskErr(n, w, "setup", setupErr)
	}
	m, ok := r.begin(w, record, notAfter, bracket{})
	if !ok {
		if err := s.t.Teardown(ctx, r.rc, Result{}); err != nil {
			return outcome{}, r.taskErr(n, w, "teardown", err)
		}
		return outcome{}, errPastDeadline
	}
	s.iter++
	res, doErr := s.t.Do(ctx, r.rc, id)
	t1 := time.Now()
	elapsed := t1.Sub(m.t0).Nanoseconds()

	o := outcome{count: res.Count, digest: res.Digest}
	switch {
	case doErr == nil:
	case ctx.Err() != nil && errors.Is(doErr, ctx.Err()) && stopped(ctx):
		// A background item asked to stop reports what it did.
	case ctx.Err() != nil && errors.Is(doErr, ctx.Err()):
		return outcome{}, errors.Join(fmt.Errorf("perf: run cancelled during %s: %w", n.path, doErr), s.t.Teardown(ctx, r.rc, res))
	case errors.Is(doErr, ErrExhausted):
		return outcome{}, errors.Join(r.taskErr(n, w, "do", doErr), s.t.Teardown(ctx, r.rc, res))
	case isExpected(n.tt, doErr):
		o.expected = 1
	default:
		return outcome{}, r.taskErr(n, w, "do", errors.Join(doErr, s.t.Teardown(ctx, r.rc, res)))
	}
	v, verify := s.v, s.v != nil
	var post bracket
	var s1 stats.RuntimeSample
	switch {
	case record:
		post, s1 = r.endReading(w, &m, t1)
	case verify:
		post = bracket{t: t1}
		if r.exactNow(w) {
			post.s, post.exact = w.sampler.Read(), true
		}
	}
	if h != nil {
		h.Record(delay + elapsed)
	}
	if verify {
		if !post.exact {
			w.taint++ // Verify may allocate
		}
		var d uint64
		var err error
		if cv, ok := v.(CountingVerifier); ok {
			var c int64
			if c, d, err = cv.VerifyCount(ctx, r.rc, id, res); err == nil {
				o.count, res.Count = c, c
			}
		} else {
			d, err = v.Verify(ctx, r.rc, id, res)
		}
		if err != nil {
			return outcome{}, r.taskErr(n, w, "verify", errors.Join(err, s.t.Teardown(ctx, r.rc, res)))
		}
		o.digest, res.Digest = d, d
	}
	if n.disabled {
		o.count = 0
	}
	var emitErr error
	if record {
		rec := r.record(n, w, &m, &post, s1, elapsed, o, nil)
		emitErr = r.emitIn(w, n, &post, &rec)
	}
	if record || verify {
		r.close(w, &post)
	}
	tdErr := s.t.Teardown(ctx, r.rc, res)
	switch {
	case emitErr != nil:
		return outcome{}, errors.Join(emitErr, tdErr)
	case tdErr != nil:
		return outcome{}, r.taskErr(n, w, "teardown", tdErr)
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

// latHist returns w's reusable latency histogram, emptied, and the open
// bracket of that work, which begin closes; a first use allocates it.
func (r *run) latHist(w *worker) (*stats.Histogram, bracket) {
	b := r.open(w, w.latBuf == nil)
	if w.latBuf == nil {
		w.latBuf = new(stats.Histogram)
	} else {
		w.latBuf.Reset()
	}
	return w.latBuf, b
}

func (r *run) execSeq(ctx context.Context, n *node, w *worker, record bool, notAfter time.Time) (outcome, error) {
	h, delay := w.takeLat()
	if err := r.cancelled(ctx, n); err != nil {
		return outcome{}, err
	}
	var pre bracket
	var lat *stats.Histogram
	if record && n.noChild {
		lat, pre = r.latHist(w)
	}
	m, ok := r.begin(w, record, notAfter, pre)
	if !ok {
		return outcome{}, errPastDeadline
	}
	if n.stepNs > 0 {
		w.pace.lateMax = 0 // PaceLateMaxNs is this execution's own maximum
		defer func() { w.pace.lateMax = max(w.pace.lateMax, m.pace0.lateMax) }()
	}
	prev := w.parent
	if record {
		w.parent = m.runNum
	}
	total, pacedEnd, err := r.execSerial(ctx, n, w, record && !n.noChild, lat, m.t0)
	w.parent = prev
	t1 := time.Now()
	if err != nil {
		return outcome{}, err
	}
	elapsed := t1.Sub(m.t0).Nanoseconds() - (w.ovNs - m.ov0)
	if !pacedEnd.IsZero() {
		elapsed = pacedEnd.Sub(m.t0).Nanoseconds()
	}
	if n.disabled {
		total.count = 0
	}
	return total, r.finish(n, w, &m, t1, elapsed, total, lat, record, h, delay)
}

// finish ends the execution of sequence or block n that began at m and ended
// at t1 with elapsed: it records the latency sample of the enclosing ">",
// emits the record when recorded, and settles w's framework time.
func (r *run) finish(n *node, w *worker, m *mark, t1 time.Time, elapsed int64, o outcome, lat *stats.Histogram,
	record bool, h *stats.Histogram, delay int64) error {
	var err error
	if record {
		post, s1 := r.endReading(w, m, t1)
		rec := r.record(n, w, m, &post, s1, elapsed, o, lat)
		err = r.emitIn(w, n, &post, &rec)
		settle(w, m, t1, elapsed)
		r.close(w, &post)
	} else {
		settle(w, m, t1, elapsed)
	}
	if h != nil {
		h.Record(delay + elapsed)
	}
	return err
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
// and joined at the end. For a paced sequence it returns the end of its
// virtual timeline (zero otherwise).
func (r *run) execSerial(ctx context.Context, n *node, w *worker, childRecord bool, lat *stats.Histogram, t0 time.Time) (outcome, time.Time, error) {
	var deadline time.Time
	if n.dur > 0 {
		deadline = t0.Add(n.dur)
	}
	var pace *pacer
	if n.stepNs > 0 {
		pace = &pacer{start: t0, stepNs: n.stepNs}
		w.vEnd = t0
	}
	var total outcome
	var err error
	if !n.hasBg {
		total, err = r.loop(ctx, n, w, childRecord, lat, deadline, pace, nil)
	} else {
		b := r.open(w, true)
		g := newBgGroup(ctx)
		r.close(w, &b)
		total, err = r.loop(g.fgCtx, n, w, childRecord, lat, deadline, pace, g)
		bo, bgErr := g.stop(r, w)
		switch {
		case bgErr != nil:
			return outcome{}, time.Time{}, bgErr
		case err != nil:
			return outcome{}, time.Time{}, err
		}
		bo.background = bo.count
		total.add(bo)
	}
	if err != nil {
		return outcome{}, time.Time{}, err
	}
	if pace == nil {
		return total, time.Time{}, nil
	}
	// Close the window no earlier than the end of the last used slot, so a
	// sequence that keeps up spans exactly n slots (audit C13).
	slotEnd := pace.slotEnd()
	if err := pace.until(ctx, w, slotEnd); err != nil && !endsLoop(n, err) {
		return outcome{}, time.Time{}, fmt.Errorf("perf: run cancelled in %s: %w", n.path, err)
	}
	return total, latest(w.vEnd, slotEnd), nil
}

func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// endsLoop reports whether err ends a loop normally: a background stop, a
// passed deadline, or exhaustion inside ": *".
func endsLoop(n *node, err error) bool {
	return errors.Is(err, errStopped) || errors.Is(err, errPastDeadline) ||
		(n.repeat == script.RepeatExhaust && errors.Is(err, ErrExhausted))
}

// pacedStep runs one paced operation c on w: it waits for the next slot,
// hands the virtual queueing delay to c's latency sample when timed, runs c,
// and advances w's virtual timeline by c's span minus framework work.
func (r *run) pacedStep(ctx context.Context, c *node, w *worker, record bool, lat *stats.Histogram,
	deadline time.Time, pace *pacer) (outcome, error) {
	at, wake, err := pace.wait(ctx, w, deadline)
	if err != nil {
		if errors.Is(err, errPastDeadline) || errors.Is(err, errStopped) {
			return outcome{}, err
		}
		return outcome{}, fmt.Errorf("perf: run cancelled before %s: %w", c.path, err)
	}
	vStart := latest(at, w.vEnd)
	if lat != nil {
		w.lat, w.latDelay = lat, vStart.Sub(at).Nanoseconds()
	}
	ov0 := w.ovNs
	o, err := r.exec(ctx, c, w, record, deadline)
	w.lat = nil
	if err != nil {
		return outcome{}, err
	}
	span := time.Since(wake).Nanoseconds() - (w.ovNs - ov0)
	w.vEnd = vStart.Add(time.Duration(span))
	pace.done.Add(1)
	return o, nil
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
			var hist *stats.Histogram
			if lat != nil && i%every == phase && c.counted() {
				hist = lat
			}
			var o outcome
			var err error
			if pace != nil && c.counted() {
				o, err = r.pacedStep(ctx, c, w, childRecord, hist, deadline, pace)
			} else {
				w.lat = hist
				o, err = r.exec(ctx, c, w, childRecord, deadline)
				w.lat = nil
			}
			if err != nil {
				if endsLoop(n, err) {
					return total, nil
				}
				return outcome{}, err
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
	next   atomic.Int64 // slots handed out
	done   atomic.Int64 // paced operations completed
}

func (p *pacer) slot(k int64) time.Time {
	return p.start.Add(time.Duration(math.Round(float64(k) * p.stepNs)))
}

// slotEnd is the end of the last slot used by a completed operation.
func (p *pacer) slotEnd() time.Time { return p.slot(p.done.Load()) }

// wait takes the next slot and blocks until its start (until). It returns the slot's start
// and the time the wait returned, and records the start's lateness on w. It
// returns errPastDeadline when the slot starts at or after deadline, and
// errStopped or ctx.Err() when ctx ends first.
func (p *pacer) wait(ctx context.Context, w *worker, deadline time.Time) (at, wake time.Time, err error) {
	k := p.next.Add(1) - 1
	at = p.slot(k)
	if !deadline.IsZero() && !at.Before(deadline) {
		return at, at, errPastDeadline
	}
	now := time.Now()
	w.pace.starts++
	if !now.Before(at) {
		return at, now, nil // behind schedule: the delay is the system's, not the timer's
	}
	if err := p.until(ctx, w, at); err != nil {
		return at, at, err
	}
	wake = time.Now()
	late := wake.Sub(at).Nanoseconds()
	w.pace.lateSum += late
	w.pace.lateMax = max(w.pace.lateMax, late)
	return at, wake, nil
}

// until blocks w until t: a timer sleeps until the pacer's slack before t,
// then the clock is polled, yielding the processor between readings.
func (p *pacer) until(ctx context.Context, w *worker, t time.Time) error {
	if d := time.Until(t) - p.slack(); d > 0 {
		if w.timer == nil {
			w.taint++ // allocated inside a measured window
			w.timer = time.NewTimer(d)
		} else {
			w.timer.Reset(d)
		}
		select {
		case <-w.timer.C:
		case <-ctx.Done():
			w.timer.Stop()
			if stopped(ctx) {
				return errStopped
			}
			return ctx.Err()
		}
	}
	for time.Now().Before(t) {
		runtime.Gosched()
	}
	return nil
}

// slack is the polled part of a wait: a tenth of the step, at most maxSlack,
// so polling costs at most a tenth of one processor per paced sequence
// whatever its rate, while absorbing the timer's oversleep (up to about a
// millisecond on macOS under load).
func (p *pacer) slack() time.Duration {
	return min(time.Duration(p.stepNs/10), maxSlack)
}

// bgGroup owns the background items started by one sequence execution. Its
// foreground context is cancelled when an item fails; its background context
// is cancelled with errStopBackground when the sequence's children finish.
type bgGroup struct {
	fgCtx    context.Context //nolint:containedctx // the group scopes one sequence execution; it never outlives the call that creates it
	fgCancel context.CancelCauseFunc
	bgCtx    context.Context //nolint:containedctx // see fgCtx
	bgStop   context.CancelCauseFunc

	wg      sync.WaitGroup
	mu      sync.Mutex
	total   outcome
	err     error
	workers []*worker // owned by the starting goroutine; read after wg.Wait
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
// identity of the starting worker w. The setup is a bracket of w; the item's
// goroutine waits behind a release channel until the bracket is closed, so
// the bracket's allocation reading is exact.
func (g *bgGroup) start(r *run, c *node, w *worker, record bool) {
	b := r.open(w, true)
	bw := r.newWorker(w.w, w.parent, c)
	recs, lats := r.counts(c, record)
	if recs > 0 {
		bw.pend = make([]pending, 0, recs)
	}
	if lats > 0 {
		bw.pendLat = make([]stats.Histogram, 0, lats)
	}
	bw.reserved = w.reserved && recs >= 0
	if !bw.reserved && recs > 0 {
		if err := r.reserve(recs, c.path); err != nil {
			r.close(w, &b)
			g.fail(err)
			return
		}
		bw.reserved = true
	}
	if err := r.instantiate(c, bw); err != nil {
		r.close(w, &b)
		g.fail(err)
		return
	}
	g.workers = append(g.workers, bw)
	release := make(chan struct{})
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		<-release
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
	r.close(w, &b)
	w.bgRunning++
	close(release)
}

// stop stops and joins every item, hands their records over to w, and
// returns their summed outcome and the first failure.
func (g *bgGroup) stop(r *run, w *worker) (outcome, error) {
	g.bgStop(errStopBackground)
	g.wg.Wait()
	g.fgCancel(nil)
	w.bgRunning -= len(g.workers)
	b := r.open(w, true)
	var err error
	for _, bw := range g.workers {
		if err == nil {
			err = r.handOver(w, bw)
		}
	}
	r.close(w, &b)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.total, errors.Join(g.err, err)
}

// workerOut is what one parallel worker produced.
type workerOut struct {
	o   outcome
	fin time.Time
}

// parFirst keeps the first failure of a parallel block.
type parFirst struct {
	once sync.Once
	err  error
}

// execPar runs the parallel block n: reps×k workers behind a start barrier,
// joined before it returns. Their setup is a bracket of w, closed while every
// worker is parked at the barrier.
func (r *run) execPar(ctx context.Context, n *node, w *worker, record bool, notAfter time.Time) (outcome, error) {
	h, delay := w.takeLat()
	if err := r.cancelled(ctx, n); err != nil {
		return outcome{}, err
	}
	if !notAfter.IsZero() && !time.Now().Before(notAfter) {
		return outcome{}, errPastDeadline
	}
	pre := r.open(w, true)
	k := int64(len(n.children))
	reps := r.repetitions(n)
	if reps < 0 { // RepeatFor: one worker per child, each until the deadline
		reps = 1
	}
	width := int(reps * k)
	childRecord := record && !n.noChild
	every := r.every.Load()
	ownLat := record && n.noChild
	var lat *stats.Histogram
	if ownLat {
		if w.latBuf == nil {
			w.latBuf = new(stats.Histogram)
		}
		lat = w.latBuf
	}

	pctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// Reserve the records.max budget of every worker whose record count is
	// known, once, so no worker touches the shared counter while measured.
	known := int64(0)
	allKnown := true
	for i := range width {
		recs, _ := r.counts(n.children[int64(i)%k], childRecord)
		if recs < 0 {
			allKnown = false
			break
		}
		known += recs
	}
	reserved := w.reserved && allKnown
	if !w.reserved && allKnown && known > 0 {
		if err := r.reserve(known, n.path); err != nil {
			return outcome{}, err
		}
		reserved = true
	}
	ws := make([]*worker, width)
	for i := range ws {
		c := n.children[int64(i)%k]
		cw := r.newWorker(Worker{Index: i, Width: width}, w.parent, c)
		if n.stepNs > 0 && cw.timer == nil {
			cw.timer = time.NewTimer(time.Hour)
			cw.timer.Stop()
		}
		recs, lats := r.counts(c, childRecord)
		if recs > 0 {
			cw.pend = make([]pending, 0, recs)
		}
		if lats > 0 {
			cw.pendLat = make([]stats.Histogram, 0, lats)
		}
		if ownLat || lats != 0 {
			cw.latBuf = new(stats.Histogram)
		}
		cw.reserved = reserved
		if err := r.instantiate(c, cw); err != nil {
			return outcome{}, err
		}
		ws[i] = cw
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
			var wl *stats.Histogram
			if ownLat {
				wl = cw.latBuf
				wl.Reset()
			}
			o, err := r.runWorker(pctx, n.children[int64(i)%k], cw, childRecord, wl, every, deadline, pace)
			outs[i].fin = time.Now()
			outs[i].o = o
			if err != nil {
				first.once.Do(func() { first.err = err })
				cancel(err)
			}
		}(i, cw)
	}
	ready.Wait()
	m, ok := r.begin(w, record, notAfter, pre)
	if ok {
		if n.dur > 0 {
			deadline = m.t0.Add(n.dur)
		}
		if pace != nil {
			pace.start = m.t0
		}
		for _, cw := range ws {
			cw.vEnd = m.t0
			if record {
				cw.parent = m.runNum
			}
		}
	} else {
		cancel(errPastDeadline)
	}
	close(start)
	wg.Wait()
	t1 := time.Now()
	if !ok {
		return outcome{}, errPastDeadline
	}
	if first.err != nil {
		return outcome{}, first.err
	}
	if err := r.cancelled(ctx, n); err != nil && !errors.Is(err, errStopped) {
		return outcome{}, err
	}

	// The block's time is its longest worker timeline, each worker's
	// framework work removed; a paced block uses its virtual timeline.
	var elapsed int64
	var vEnd time.Time
	var total outcome
	if pace != nil {
		w.pace.lateMax = 0 // PaceLateMaxNs is this execution's own maximum
		defer func() { w.pace.lateMax = max(w.pace.lateMax, m.pace0.lateMax) }()
	}
	for i, cw := range ws {
		elapsed = max(elapsed, outs[i].fin.Sub(m.t0).Nanoseconds()-cw.ovNs)
		vEnd = latest(vEnd, cw.vEnd)
		w.taint += cw.taint
		w.pace.add(cw.pace)
		total.count += outs[i].o.count
		total.expected += outs[i].o.expected
		total.background += outs[i].o.background
		total.digest = total.digest*0x100000001b3 + mix64(outs[i].o.digest)
	}
	if pace != nil {
		elapsed = latest(vEnd, pace.slotEnd()).Sub(m.t0).Nanoseconds()
	}
	if n.disabled {
		total.count = 0
	}
	post, s1 := r.endReading(w, &m, t1)
	if !post.exact && w.main {
		w.taint++ // the hand-over below may allocate in the sink
	}
	var err error
	for _, cw := range ws {
		if err == nil {
			err = r.handOver(w, cw)
		}
	}
	if lat != nil {
		lat.Reset()
		for _, cw := range ws {
			lat.Merge(cw.latBuf)
		}
	}
	if err == nil && record {
		rec := r.record(n, w, &m, &post, s1, elapsed, total, lat)
		err = r.emitIn(w, n, &post, &rec)
	}
	settle(w, &m, t1, elapsed)
	r.close(w, &post)
	if h != nil {
		h.Record(delay + elapsed)
	}
	if err != nil {
		return outcome{}, err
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
		var hist *stats.Histogram
		if lat != nil && i%every == phase {
			hist = lat
		}
		var o outcome
		var err error
		if pace != nil {
			o, err = r.pacedStep(ctx, c, cw, record, hist, deadline, pace)
		} else {
			cw.lat = hist
			o, err = r.exec(ctx, c, cw, record, deadline)
			cw.lat = nil
		}
		if err != nil {
			if errors.Is(err, errPastDeadline) || errors.Is(err, errStopped) {
				return total, nil
			}
			return outcome{}, err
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
