package perf

import (
	"cmp"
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
// sequence's label or automatic name, with a leading "-" when the item is
// disabled). Unit is the task's work unit; a sequence takes the unit its
// counted tasks share, or "" when they differ (a mixed-unit sequence). Round
// is the round at the start; RunNum is the run-wide start order; Parent is the
// RunNum of the enclosing recorded execution, or -1 when there is none;
// Worker is the index of the worker that ran it.
//
// Time: every timing derives from the measured intervals of Do calls, each
// delimited by two monotonic clock readings taken immediately around the
// call. Setup, SetupWorker, Teardown, Verify, controls, report tasks and the
// framework's own work lie outside every measured interval, so no record is
// ever charged for them. ElapsedNs is the measured duration in nanoseconds:
//
//   - a task: its Do;
//   - a sequence: the sum of its children's ElapsedNs, which, its children
//     running one after another on one worker, is exactly the union of the
//     Do intervals it contains;
//   - a parallel block, or a sequence with background items ("&"): the length
//     of the union of the Do intervals of every worker it contains, read from
//     each worker's own clock readings after the release barrier, so time in
//     which no contained worker was inside a Do is never counted;
//   - a paced sequence (": N : R/s"): a virtual timeline from its start t0 in
//     which operation k starts at max(its slot t0+k/R, the virtual end of the
//     previous operation) and lasts its measured ElapsedNs, closed no earlier
//     than t0+n/R for its n operations, so a sequence that keeps up reports
//     exactly n/R;
//   - a paced parallel block: the latest virtual end of its workers minus its
//     start t0 (measured, never closed at t0+n/R).
//
// OriginNs is the time from the run's start to the origin of StartNs, the
// last ResetSystem before this execution began (0 when there was none), so
// OriginNs+StartNs is a position on one run-wide timeline. StartNs is the
// start of the execution's first measured interval and WindowNs the time from
// there to the end of its last (a paced execution starts at its t0), so
// [OriginNs+StartNs, OriginNs+StartNs+WindowNs] bounds its measured work and
// ElapsedNs ≤ WindowNs; an execution that measured nothing has its admission
// reading as StartNs and a zero WindowNs. ElapsedNs = WindowNs exactly when
// its measured work is contiguous (always for a task and a paced execution).
// The deadline of a timed execution counts from its admission reading, before the
// first measured interval, so WindowNs may be shorter than the time the script gives.
// Every enclosing record sees a child as exactly the child's ElapsedNs. The
// residue the engine cannot remove is the part of the two clock readings that
// falls inside each interval (docs/benchmark-framework.md, "Framework
// overhead").
//
// Untimed is set when the record ran while alloc.exact was in force: the
// stop-the-world allocation reads around every Do perturb the timings, so
// OriginNs, StartNs, WindowNs, ElapsedNs, the pacing lateness fields and the
// latency samples are zero or nil and must not be read as measurements.
//
// Work: Count, Expected and Digest follow the counting rules of the package
// documentation; Background is the part of Count contributed by background
// items started inside this execution, included in Count. A mixed-unit
// sequence (Unit "") has Count and Background 0: a sum of different units is
// not a count. Disabled marks an item written with a leading "-": its own
// Count is 0 and it adds nothing to its parent.
//
// Allocation: AllocMeasured reports that AllocBytes, AllocObjects and
// GCCycles hold exactly the allocation of the Do calls the record contains:
// runtime MemStats TotalAlloc, Mallocs and NumGC deltas read immediately
// before and after each Do and summed. They are measured only with the
// alloc.exact property, only on the run's main worker, and only when no other
// benchmark goroutine ran during any of those Do calls; a parallel block or a
// sequence with background items is therefore never measured, because the
// process-wide counters cannot separate its workers' Do allocations from
// their concurrent Setup, Teardown and Verify allocations. The counters are
// process-wide (audit R6 of rmp #3284): while a measured Do runs, the
// framework itself runs no other allocating goroutine (background items and
// parallel workers exclude the record, and the only other framework
// goroutine, the command's signal watcher, allocates only on a signal), but
// allocations made during the Do by goroutines the tasks or GoGraph started
// themselves (a store's background work, for example) and by the Go runtime
// on its own behalf (for example for the garbage collector) are included.
//
// Concurrency and pacing: Overlap is the number of records that started on
// other workers while this one ran, its own descendants on parallel workers
// included; records already running when it started are not counted.
// PaceStarts, PaceLateNs, PaceLateMaxNs, PaceSlackNs and PaceLateStarts are
// set on a paced sequence or block: the number of paced starts, the sum and
// maximum of the time by which a start that waited for its slot began after
// the slot (the timer's lateness, a framework artefact kept out of ElapsedNs
// and Latency), the slack (the polled part of each wait, a tenth of the step
// and at most 5 ms), and the number of starts whose lateness exceeded that
// slack: such a start did not hold the schedule, and a positive
// PaceLateStarts marks the record.
//
// Latency is set only on a ">" sequence or block: the exact set of its direct
// children's latency samples, one per LatencyEvery executions (latency.every;
// 1 means every execution), at most latency.max of them (a larger set aborts
// the run with ErrLatencyLimit). A sample is the child's ElapsedNs, plus, in a
// paced sequence, the child's virtual queueing delay behind its slot
// (response time, free of coordinated omission). Variable marks an execution
// whose work legitimately varies between processes: a background item ("&"),
// a timed sequence (": 5s"), every item beneath one, and every sequence whose
// count and digest sum one; tools that compare the work of two processes
// exclude such records from that check.
//
// Fixture copies TaskType.Fixture of the record's task (false for sequences):
// the record measures a fixture or state build, not steady-state throughput.
//
// A Record is a value. Its Latency set is owned by the engine and is valid
// only during the Sink.Emit call that receives the record: the engine reuses
// it afterwards, so a Sink that keeps the record must copy it.
type Record struct {
	Path           string
	Task           string
	Unit           string
	Round          int
	RunNum         int64
	Parent         int64
	Worker         int
	OriginNs       int64
	StartNs        int64
	WindowNs       int64
	ElapsedNs      int64
	Count          int64
	Background     int64
	Expected       int64
	Digest         uint64
	AllocMeasured  bool
	AllocBytes     uint64
	AllocObjects   uint64
	GCCycles       uint64
	Overlap        int64
	PaceStarts     int64
	PaceLateNs     int64
	PaceLateMaxNs  int64
	PaceSlackNs    int64
	PaceLateStarts int64
	Latency        *stats.Samples
	LatencyEvery   int64
	Variable       bool
	Fixture        bool
	Disabled       bool
	Untimed        bool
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
	_, err = r.execSerial(ctx, p.root, w, true, nil, time.Now())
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
	latMax     atomic.Int64 // latency.max
	spanMax    atomic.Int64 // spans.max
	spansHeld  atomic.Int64 // measured intervals held by every open union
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
	starts, lateSum, lateMax, lateStarts int64
}

func (a *paceAcc) add(o paceAcc) {
	a.starts += o.starts
	a.lateSum += o.lateSum
	a.lateMax = max(a.lateMax, o.lateMax)
	a.lateStarts += o.lateStarts
}

// ival is a measured interval of a worker, in nanoseconds after the run's
// start: the clock readings around a Do, a segment of a paced virtual
// timeline, or an interval of a scope's union.
type ival struct{ s, e int64 }

// maxPrealloc bounds the per-worker capacity reserved in advance for latency
// samples; beyond it the buffers grow by appending, always outside every
// measured interval.
const maxPrealloc = 4096

// pending is a record buffered by a worker that is not the main worker, in
// a pointer-free form, so a large buffer adds no work to the garbage
// collector's marking during the measured block. node indexes Plan.nodes and
// lat the worker's copies of latency sets (-1: none). Records of non-main
// workers never carry allocation figures.
type pending struct {
	runNum, parent, origin, start, window, elapsed int64
	count, background, expected, overlap           int64
	paceStarts, paceLateNs, paceLateMaxNs          int64
	paceSlackNs, paceLateStarts, latEvery          int64
	digest                                         uint64
	node, lat, worker                              int32
	round                                          int32
	untimed                                        bool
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

	bgRunning int // background items started from this worker and still running

	// Measurement. Every Do on w adds its interval; the cumulative counters
	// below are read at the start and the end of every enclosing execution.
	doNs    int64               // measured time of the executions run on w
	doAlloc stats.RuntimeSample // allocation of w's Dos, read around each (main worker, alloc.exact)
	taint   uint64              // Dos and scopes whose allocation could not be read exactly
	reads   uint64              // stop-the-world allocation reads taken on w
	spans   uint64              // measured intervals and scopes added
	lastEnd int64               // end of the latest measured interval
	firsts  []int64             // first measured start of each open sequence execution, innermost last (-1: none yet)
	// out receives w's measured intervals when a union needs them: w runs
	// inside a parallel block or beside background items (nil: only their
	// sum is kept, or a paced timeline replaces them). own is the member
	// stream w finishes when its scope ends. vout receives the segments of
	// the paced timeline w runs (nil: none), whose last segment ends at vprev.
	out   *spanStream
	own   *spanStream
	vout  *spanStream
	vprev int64

	latBuf   *stats.Samples // latency set of this worker's recorded ">" executions, reused
	lat      *stats.Samples // handoff: set the next execution records its sample into
	latDelay int64          // handoff: the next execution's virtual queueing delay (paced)
	latPool  *latPool       // sample count shared with the other workers of w's ">" block (nil: w's set is its own)
	latUnpub int64          // samples recorded and not yet added to latPool

	vEnd time.Time // paced: virtual end of this worker's previous operation
	pace paceAcc

	pend     []pending // records of a non-main worker, handed over when its block or item ends
	pendLat  []stats.Samples
	reserved bool // the records.max budget of every record w can emit was taken when w was created
}

func (r *run) newWorker(id Worker, parent int64, root *node) *worker {
	w := &worker{w: id, parent: parent, slots: make([]slot, r.plan.nslots), firsts: make([]int64, 0, 8)}
	if r.paced[root] {
		w.timer = time.NewTimer(time.Hour)
		w.timer.Stop()
	}
	return w
}

// takeLat returns and clears the latency handoff of w.
func (w *worker) takeLat() (*stats.Samples, int64) {
	h, d := w.lat, w.latDelay
	w.lat, w.latDelay = nil, 0
	return h, d
}

// addSpan records the measured interval [s, e] of a Do on w: its time, the
// first start of every open sequence execution that has none yet, and the
// interval itself when a union needs it.
func (w *worker) addSpan(s, e int64) {
	w.doNs += e - s
	w.spans++
	for i := len(w.firsts) - 1; i >= 0 && w.firsts[i] < 0; i-- {
		w.firsts[i] = s
	}
	w.lastEnd = max(w.lastEnd, e)
	if w.out != nil {
		w.out.push(s, e)
	}
}

// addScope records on w a scope that ran with other goroutines or on a
// virtual timeline: its measured intervals, from first to last (none when
// !nonEmpty), and elapsed, its measured time. The intervals themselves already
// reached w's union, if any, as the scope produced them. A scope can start
// before work w already recorded inside it (a background item's first Do),
// so every open execution's first start becomes the earlier of the two.
func (w *worker) addScope(first, last int64, nonEmpty bool, elapsed int64) {
	w.doNs += elapsed
	if !nonEmpty {
		return
	}
	w.spans++
	for i := range w.firsts {
		if w.firsts[i] < 0 || w.firsts[i] > first {
			w.firsts[i] = first
		}
	}
	w.lastEnd = max(w.lastEnd, last)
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
	latMax, _ := r.rc.PropInt(PropLatencyMax)  // registered by NewRegistry, validated by Bind
	spanMax, _ := r.rc.PropInt(PropSpansMax)   // registered by NewRegistry, validated by Bind
	r.maxRecords.Store(maxRec)
	r.every.Store(every)
	r.exact.Store(exact)
	r.latMax.Store(latMax)
	r.spanMax.Store(spanMax)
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

// ---- record emission ----

// out hands rec, the record of n, to the sink within the records.max budget:
// directly on the main worker, else into w's buffer, which its block or item
// hands over when it ends. Either way it runs outside every measured
// interval.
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

// buffer appends rec, the record of n, and a copy of its latency set to w's
// buffer.
func (w *worker) buffer(n *node, rec *Record) {
	p := pending{
		runNum: rec.RunNum, parent: rec.Parent, origin: rec.OriginNs, start: rec.StartNs, window: rec.WindowNs,
		elapsed: rec.ElapsedNs, count: rec.Count, background: rec.Background, expected: rec.Expected,
		overlap: rec.Overlap, paceStarts: rec.PaceStarts, paceLateNs: rec.PaceLateNs, paceLateMaxNs: rec.PaceLateMaxNs,
		paceSlackNs: rec.PaceSlackNs, paceLateStarts: rec.PaceLateStarts, latEvery: rec.LatencyEvery,
		digest: rec.Digest, node: n.id, lat: -1, worker: int32(rec.Worker), round: int32(rec.Round), //nolint:gosec // G115: worker < parallel.max, round < 2^31
		untimed: rec.Untimed,
	}
	w.addPending(&p, rec.Latency)
}

func (w *worker) addPending(p *pending, lat *stats.Samples) {
	if lat != nil {
		w.pendLat = append(w.pendLat, *lat.Clone())
	}
	w.pend = append(w.pend, *p)
	if lat != nil {
		w.pend[len(w.pend)-1].lat = int32(len(w.pendLat) - 1) //nolint:gosec // G115: bounded by records.max
	}
}

// handOver moves the buffered records of from to w: to the sink when w is
// the main worker, else into w's buffer.
func (r *run) handOver(w, from *worker) error {
	for i := range from.pend {
		p := &from.pend[i]
		var lat *stats.Samples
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
			PaceStarts: p.paceStarts, PaceLateNs: p.paceLateNs, PaceLateMaxNs: p.paceLateMaxNs,
			PaceSlackNs: p.paceSlackNs, PaceLateStarts: p.paceLateStarts, Latency: lat, LatencyEvery: p.latEvery,
			Variable: n.variable, Fixture: n.fixture(), Disabled: n.disabled, Untimed: p.untimed,
		}
		if err := r.emit(&rec); err != nil {
			return err
		}
	}
	from.pend, from.pendLat = nil, nil
	return nil
}

// unknownCount marks a record count that is not known before execution.
const unknownCount = -1

// counts returns how many records, and how many of them carry a latency
// set, one execution of n emits when record says whether n itself is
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

// samplesOf returns how many latency samples one execution of the ">"
// sequence n records at most, or unknownCount. It sizes buffers only.
func (r *run) samplesOf(n *node) int64 {
	reps := r.repetitions(n)
	if reps < 0 {
		return unknownCount
	}
	var k int64
	for _, c := range n.children {
		if c.counted() && !c.bg {
			k++
		}
	}
	return r.satMul(reps, k)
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

// mark holds the start readings of an execution: its identity when recorded,
// and the worker's cumulative counters, whose growth over the execution is
// what it measured.
type mark struct {
	runNum int64
	taken  int64
	parent int64
	round  int
	origin int64
	t0     time.Time // admission reading
	doNs0  int64
	alloc0 stats.RuntimeSample
	taint0 uint64
	reads0 uint64
	spans0 uint64
	exact0 bool // alloc.exact at the admission
	pace0  paceAcc
}

// admit takes the admission reading of an execution on w and, unless it is
// at or after notAfter (a non-zero deadline), admits it: a recorded execution
// takes its run number, and the worker's counters are read. Admission is
// framework work outside every measured interval.
func (r *run) admit(w *worker, record bool, notAfter time.Time) (mark, bool) {
	var m mark
	m.t0 = time.Now()
	if !notAfter.IsZero() && !m.t0.Before(notAfter) {
		return m, false
	}
	if record {
		m.runNum = r.runNum.Add(1) - 1
		m.round = r.rc.Round()
		m.parent = w.parent
		m.origin = r.originNs.Load()
		w.taken++
		m.taken = w.taken
	}
	m.doNs0, m.alloc0, m.taint0, m.reads0, m.spans0, m.pace0 = w.doNs, w.doAlloc, w.taint, w.reads, w.spans, w.pace
	m.exact0 = r.exact.Load()
	return m, true
}

// exactNow reports whether w may read the allocation counters around its
// next Do: the reads stop the world, which must never pause another
// goroutine's measured work, and only the main worker runs alone.
func (r *run) exactNow(w *worker) bool {
	return w.main && w.bgRunning == 0 && r.exact.Load()
}

// readAlloc takes one exact allocation reading on w.
func (w *worker) readAlloc() stats.RuntimeSample {
	w.reads++
	return w.sampler.Read()
}

// doReading is the allocation reading that ends a Do: exact when the
// counters were read immediately before and after it.
type doReading struct {
	s1    stats.RuntimeSample
	exact bool
}

// baseRecord fills the identity, work and concurrency fields of the record of
// n's execution that began at m with outcome o.
func (r *run) baseRecord(n *node, w *worker, m *mark, o outcome) Record {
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
		Count:      o.count,
		Background: o.background,
		Expected:   o.expected,
		Digest:     o.digest,
		Overlap:    started - (w.taken - m.taken),
		Variable:   n.variable,
		Fixture:    n.fixture(),
		Disabled:   n.disabled,
	}
	if n.kind == nodeSeq && n.unit == unitMixed {
		rec.Count, rec.Background = 0, 0
	}
	return rec
}

// setTimes sets the timing fields of rec: its first measured start, the end
// of its last measured interval (both ns after the run's start) and its
// elapsed time, or, when alloc.exact was in force at any point of the
// execution, marks it Untimed with every timing zero.
func (r *run) setTimes(rec *Record, w *worker, m *mark, start, end, elapsed int64) {
	if m.exact0 || r.exact.Load() || w.reads != m.reads0 {
		rec.Untimed = true
		rec.OriginNs, rec.LatencyEvery = 0, 0
		rec.Latency = nil
		return
	}
	rec.StartNs, rec.WindowNs, rec.ElapsedNs = start-m.origin, end-start, elapsed
}

// setPace sets the pacing fields of rec, the record of a paced execution
// with the given slack, from w's pace accumulator since m.
func setPace(rec *Record, w *worker, m *mark, slack time.Duration) {
	rec.PaceStarts = w.pace.starts - m.pace0.starts
	if rec.Untimed {
		return
	}
	rec.PaceLateNs = w.pace.lateSum - m.pace0.lateSum
	rec.PaceLateMaxNs = w.pace.lateMax
	rec.PaceSlackNs = slack.Nanoseconds()
	rec.PaceLateStarts = w.pace.lateStarts - m.pace0.lateStarts
}

// bounds is the first start and last end of a scope's measured intervals
// (none when !any).
type bounds struct {
	first, last int64
	any         bool
}

// seqRecord builds the record of the sequence or block n that began at m: sc
// is the bounds of its measured intervals when it ran with other goroutines
// (nil for a serial sequence, whose bounds w's counters hold), fi its index
// in w.firsts.
func (r *run) seqRecord(n *node, w *worker, m *mark, o outcome, elapsed int64, fi int, sc *bounds, lat *stats.Samples) Record {
	rec := r.baseRecord(n, w, m, o)
	if lat != nil {
		rec.Latency, rec.LatencyEvery = lat, r.every.Load()
	}
	start := m.t0.Sub(r.start).Nanoseconds()
	end := start
	switch {
	case sc != nil && sc.any:
		start, end = sc.first, sc.last
	case sc == nil && w.spans != m.spans0:
		start, end = w.firsts[fi], w.lastEnd
	}
	if exact := r.exactNow(w) && m.exact0 && w.taint == m.taint0; exact {
		d := w.doAlloc.Delta(m.alloc0)
		rec.AllocMeasured = true
		rec.AllocBytes, rec.AllocObjects, rec.GCCycles = d.AllocBytes, d.AllocObjects, d.GCCycles
	}
	r.setTimes(&rec, w, m, start, end, elapsed)
	return rec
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
	m, ok := r.admit(w, record, notAfter)
	if !ok {
		if err := s.t.Teardown(ctx, r.rc, Result{}); err != nil {
			return outcome{}, r.taskErr(n, w, "teardown", err)
		}
		return outcome{}, errPastDeadline
	}
	s.iter++
	// The measured interval: nothing but Do between the two clock readings,
	// and, with exact allocation, nothing but them between the two
	// allocation readings.
	var post doReading
	var s0 stats.RuntimeSample
	exact := r.exactNow(w)
	if exact {
		s0 = w.readAlloc()
	}
	t0 := time.Now()
	res, doErr := s.t.Do(ctx, r.rc, id)
	t1 := time.Now()
	if exact {
		post.s1, post.exact = w.readAlloc(), true
	}
	elapsed := t1.Sub(t0).Nanoseconds()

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
	start := t0.Sub(r.start).Nanoseconds()
	w.addSpan(start, start+elapsed)
	if post.exact {
		w.doAlloc = w.doAlloc.Add(post.s1.Delta(s0))
	} else {
		w.taint++
	}
	v, verify := s.v, s.v != nil
	if h != nil {
		if err := r.recordLat(w, h, delay+elapsed, n); err != nil {
			return outcome{}, errors.Join(err, s.t.Teardown(ctx, r.rc, res))
		}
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
		rec := r.baseRecord(n, w, &m, o)
		if post.exact {
			d := post.s1.Delta(s0)
			rec.AllocMeasured = true
			rec.AllocBytes, rec.AllocObjects, rec.GCCycles = d.AllocBytes, d.AllocObjects, d.GCCycles
		}
		r.setTimes(&rec, w, &m, start, start+elapsed, elapsed)
		emitErr = r.out(w, n, &rec)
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

// latChunk is the number of samples after which a worker of a ">" block adds
// its count to the block's shared count, so the workers touch the shared
// counter once per latChunk samples, outside every measured interval.
const latChunk = 4096

// latPool counts the samples the workers of one ">" parallel block execution
// recorded and added so far; the block's set is their union.
type latPool struct{ n atomic.Int64 }

// recordLat records v into h, the latency set of the ">" execution that runs
// n on w, and enforces latency.max on that execution's set: every sample is
// kept exactly, and a set holding more than latency.max samples aborts the
// run with ErrLatencyLimit rather than being truncated or approximated. A
// serial set is checked at every sample. The workers of a parallel block
// count locally and add to w.latPool every latChunk samples: the shared count
// never exceeds the true total, so it fails as soon as it shows the bound
// exceeded, and execPar checks the merged set's exact count, so the run
// fails if and only if the set exceeds the bound, while memory never exceeds
// latency.max plus latChunk samples per worker.
func (r *run) recordLat(w *worker, h *stats.Samples, v int64, n *node) error {
	if w.latPool == nil {
		if int64(h.Count()) >= r.latMax.Load() { //nolint:gosec // G115: a count never exceeds latency.max < 2^63
			return r.latErr(n.path)
		}
		h.Record(v)
		return nil
	}
	h.Record(v)
	w.latUnpub++
	if w.latUnpub == latChunk {
		w.latUnpub = 0
		if w.latPool.n.Add(latChunk) > r.latMax.Load() {
			return r.latErr(n.path)
		}
	}
	return nil
}

func (r *run) latErr(path string) error {
	return fmt.Errorf("%w: more than %d latency samples in one '>' execution at %s; raise %s or sample with %s",
		ErrLatencyLimit, r.latMax.Load(), path, PropLatencyMax, PropLatencyEvery)
}

// latSet returns w's reusable latency set, emptied and sized for k samples
// when k is known.
func (w *worker) latSet(k int64) *stats.Samples {
	if w.latBuf == nil {
		w.latBuf = new(stats.Samples)
	} else {
		w.latBuf.Reset()
	}
	if k > 0 {
		w.latBuf.Grow(int(min(k, maxPrealloc)))
	}
	return w.latBuf
}

func (r *run) execSeq(ctx context.Context, n *node, w *worker, record bool, notAfter time.Time) (outcome, error) {
	h, delay := w.takeLat()
	if err := r.cancelled(ctx, n); err != nil {
		return outcome{}, err
	}
	var lat *stats.Samples
	if record && n.noChild {
		lat = w.latSet(r.samplesOf(n))
	}
	m, ok := r.admit(w, record, notAfter)
	if !ok {
		return outcome{}, errPastDeadline
	}
	if n.stepNs > 0 {
		w.pace.lateMax = 0 // PaceLateMaxNs is this execution's own maximum
		defer func() { w.pace.lateMax = max(w.pace.lateMax, m.pace0.lateMax) }()
	}
	fi := len(w.firsts)
	w.firsts = append(w.firsts, -1)
	defer func() { w.firsts = w.firsts[:fi] }()
	prev := w.parent
	if record {
		w.parent = m.runNum
	}
	total, err := r.execSerial(ctx, n, w, record && !n.noChild, lat, m.t0)
	w.parent = prev
	if err != nil {
		return outcome{}, err
	}
	elapsed := w.doNs - m.doNs0
	if n.disabled {
		total.count = 0
	}
	if record {
		rec := r.seqRecord(n, w, &m, total, elapsed, fi, nil, lat)
		if n.stepNs > 0 {
			setPace(&rec, w, &m, pacerSlack(n.stepNs))
		}
		if err := r.out(w, n, &rec); err != nil {
			return outcome{}, err
		}
	}
	if h != nil {
		if err := r.recordLat(w, h, delay+elapsed, n); err != nil {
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
// and joined at the end. It leaves w's measured time grown by exactly n's
// elapsed time: the sum of its children's, the union of every interval when
// background items ran beside them, or the virtual timeline when paced.
func (r *run) execSerial(ctx context.Context, n *node, w *worker, childRecord bool, lat *stats.Samples, t0 time.Time) (outcome, error) {
	var deadline time.Time
	if n.dur > 0 {
		deadline = t0.Add(n.dur)
	}
	var pace *pacer
	t0ns := t0.Sub(r.start).Nanoseconds()
	if n.stepNs > 0 {
		pace = &pacer{start: t0, stepNs: n.stepNs}
		w.vEnd = t0
		// The virtual timeline replaces the measured intervals inside it: they
		// reach no union, and the timeline's segments reach w's.
		out, vout, vprev := w.out, w.vout, w.vprev
		w.vout, w.vprev, w.out = out, t0ns, nil
		defer func() { w.out, w.vout, w.vprev = out, vout, vprev }()
	}
	doNs0 := w.doNs
	var total outcome
	var err error
	if !n.hasBg {
		total, err = r.loop(ctx, n, w, childRecord, lat, deadline, pace, nil)
	} else {
		g := newBgGroup(ctx)
		outer := w.out
		g.u = r.newUnion(outer, g.fail)
		w.out = g.u.member(time.Since(r.start).Nanoseconds())
		total, err = r.loop(g.fgCtx, n, w, childRecord, lat, deadline, pace, g)
		w.out.finish()
		w.out = outer
		bo, bgErr := g.stop(r, w)
		sc, union, uErr := g.u.result()
		w.doNs = doNs0
		w.taint++ // background goroutines allocated beside w's Dos
		w.addScope(sc.first, sc.last, sc.any, union)
		switch {
		case uErr != nil:
			return outcome{}, uErr
		case bgErr != nil:
			return outcome{}, bgErr
		case err != nil:
			return outcome{}, err
		}
		bo.background = bo.count
		total.add(bo)
	}
	if err != nil {
		return outcome{}, err
	}
	if pace == nil {
		return total, nil
	}
	// Close the window no earlier than the end of the last used slot, so a
	// sequence that keeps up spans exactly n slots (audit C13).
	// A background item stopped before that end closes at its stop instead:
	// the timeline never extends past the time the sequence actually ran.
	slotEnd := pace.slotEnd()
	if err := pace.until(ctx, w, slotEnd); err != nil && !endsLoop(n, err) {
		return outcome{}, fmt.Errorf("perf: run cancelled in %s: %w", n.path, err)
	}
	if now := time.Now(); now.Before(slotEnd) {
		slotEnd = now
	}
	ve := latest(w.vEnd, slotEnd).Sub(t0).Nanoseconds()
	w.vSegment(t0ns + ve)
	w.doNs = doNs0
	w.addScope(t0ns, t0ns+ve, true, ve)
	return total, nil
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
// and advances w's virtual timeline by c's measured time, which starts at its
// first Do's start reading.
func (r *run) pacedStep(ctx context.Context, c *node, w *worker, record bool, lat *stats.Samples,
	deadline time.Time, pace *pacer) (outcome, error) {
	at, err := pace.wait(ctx, w, deadline)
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
	d0 := w.doNs
	o, err := r.exec(ctx, c, w, record, deadline)
	w.lat = nil
	if err != nil {
		return outcome{}, err
	}
	w.vEnd = vStart.Add(time.Duration(w.doNs - d0))
	w.vSegment(w.vEnd.Sub(r.start).Nanoseconds())
	pace.done.Add(1)
	return o, nil
}

// vSegment extends the paced timeline w runs to end (ns after the run's
// start): the segment from the previous end reaches w.vout. The timeline is
// contiguous from its start, as the paced execution's elapsed time counts it,
// and never moves backwards.
func (w *worker) vSegment(end int64) {
	if w.vout != nil && end > w.vprev {
		w.vout.push(w.vprev, end)
		w.vprev = end
	}
}

func (r *run) loop(ctx context.Context, n *node, w *worker, childRecord bool, lat *stats.Samples,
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
			var hist *stats.Samples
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

// wait takes the next slot and blocks until its start (until). It returns the
// slot's start and records the start on w, with its lateness: a start later
// than the slack counts as late. A start is counted only once the wait has
// completed and the operation is about to run, so a slot whose wait ends in
// a stop or a cancellation is not a start. It returns errPastDeadline when the slot starts at or
// after deadline, and errStopped or ctx.Err() when ctx ends first.
func (p *pacer) wait(ctx context.Context, w *worker, deadline time.Time) (time.Time, error) {
	k := p.next.Add(1) - 1
	at := p.slot(k)
	if !deadline.IsZero() && !at.Before(deadline) {
		return at, errPastDeadline
	}
	if !time.Now().Before(at) {
		w.pace.starts++
		return at, nil // behind schedule: the delay is the system's, not the timer's
	}
	if err := p.until(ctx, w, at); err != nil {
		return at, err // a slot cut off before its start is not a start
	}
	w.pace.starts++
	late := time.Since(at).Nanoseconds()
	w.pace.lateSum += late
	w.pace.lateMax = max(w.pace.lateMax, late)
	if late > p.slack().Nanoseconds() {
		w.pace.lateStarts++
	}
	return at, nil
}

// until blocks w until t: a timer sleeps until the pacer's slack before t,
// then the clock is polled, yielding the processor between readings.
func (p *pacer) until(ctx context.Context, w *worker, t time.Time) error {
	if d := time.Until(t) - p.slack(); d > 0 {
		if w.timer == nil {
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

// slack is the polled part of a wait (pacerSlack).
func (p *pacer) slack() time.Duration { return pacerSlack(p.stepNs) }

// pacerSlack is the polled part of a wait of a pacer of step stepNs: a tenth
// of the step, at most maxSlack, so polling costs at most a tenth of one
// processor per paced sequence whatever its rate, while absorbing the
// timer's oversleep (up to about a millisecond on macOS under load). A start
// later than its slot by more than the slack did not hold the schedule.
func pacerSlack(stepNs float64) time.Duration {
	return min(time.Duration(stepNs/10), maxSlack)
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
	u       *union    // the exact union of the sequence's and its items' measured intervals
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
// identity of the starting worker w and streams its measured intervals into
// the sequence's union.
func (g *bgGroup) start(r *run, c *node, w *worker, record bool) {
	bw := r.newWorker(w.w, w.parent, c)
	recs, lats := r.counts(c, record)
	if recs > 0 {
		bw.pend = make([]pending, 0, recs)
	}
	if lats > 0 {
		bw.pendLat = make([]stats.Samples, 0, lats)
	}
	bw.reserved = w.reserved && recs >= 0
	if !bw.reserved && recs > 0 {
		if err := r.reserve(recs, c.path); err != nil {
			g.fail(err)
			return
		}
		bw.reserved = true
	}
	if err := r.instantiate(c, bw); err != nil {
		g.fail(err)
		return
	}
	// Its intervals all start after this reading, which is no earlier than
	// anything the union has released: w is a member whose intervals all
	// ended before it.
	bw.out = g.u.member(time.Since(r.start).Nanoseconds())
	bw.own = bw.out
	g.workers = append(g.workers, bw)
	w.bgRunning++
	g.wg.Add(1)
	go func() {
		defer g.wg.Done()
		defer bw.own.finish()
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

// stop stops and joins every item, hands their records over to w, and
// returns their summed outcome and the first failure.
func (g *bgGroup) stop(r *run, w *worker) (outcome, error) {
	g.bgStop(errStopBackground)
	g.wg.Wait()
	g.fgCancel(nil)
	w.bgRunning -= len(g.workers)
	var err error
	for _, bw := range g.workers {
		if err == nil {
			err = r.handOver(w, bw)
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.total, errors.Join(g.err, err)
}

// workerOut is what one parallel worker produced.
type workerOut struct {
	o outcome
}

// parFirst keeps the first failure of a parallel block.
type parFirst struct {
	once sync.Once
	err  error
}

// execPar runs the parallel block n: reps×k workers behind a start barrier,
// joined before it returns. Its elapsed time is the length of the union of
// every worker's measured intervals, each read on the worker's own clock
// after the release, so worker creation, the barrier, goroutine wake-up and
// every Setup and Teardown are excluded.
func (r *run) execPar(ctx context.Context, n *node, w *worker, record bool, notAfter time.Time) (outcome, error) {
	h, delay := w.takeLat()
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
	ownLat := record && n.noChild
	var lat *stats.Samples
	if ownLat {
		lat = w.latSet(0)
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
	ws, err := r.parWorkers(n, w, width, childRecord, ownLat, reserved)
	if err != nil {
		return outcome{}, err
	}
	if ownLat {
		pool := new(latPool)
		for _, cw := range ws {
			cw.latPool = pool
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
			var wl *stats.Samples
			if ownLat {
				wl = cw.latBuf
				wl.Reset()
			}
			o, err := r.runWorker(pctx, n.children[int64(i)%k], cw, childRecord, wl, every, deadline, pace)
			cw.own.finish()
			outs[i].o = o
			if err != nil {
				first.once.Do(func() { first.err = err })
				cancel(err)
			}
		}(i, cw)
	}
	ready.Wait()
	m, ok := r.admit(w, record, notAfter)
	var u *union
	if ok {
		if n.dur > 0 {
			deadline = m.t0.Add(n.dur)
		}
		if pace != nil {
			pace.start = m.t0
		}
		// Every worker streams into the block's union: its Do intervals, or,
		// in a paced block, the segments of its virtual timeline from t0. All
		// of them start after the admission reading.
		u = r.newUnion(w.out, cancel)
		t0ns := m.t0.Sub(r.start).Nanoseconds()
		for _, cw := range ws {
			cw.vEnd = m.t0
			cw.own = u.member(t0ns)
			if pace != nil {
				cw.vout, cw.vprev = cw.own, t0ns
			} else {
				cw.out = cw.own
			}
			if record {
				cw.parent = m.runNum
			}
		}
	} else {
		cancel(errPastDeadline)
	}
	close(start)
	wg.Wait()
	if !ok {
		return outcome{}, errPastDeadline
	}
	sc, union, uErr := u.result()
	if uErr != nil {
		return outcome{}, uErr
	}
	if first.err != nil {
		return outcome{}, first.err
	}
	if err := r.cancelled(ctx, n); err != nil && !errors.Is(err, errStopped) {
		return outcome{}, err
	}

	var total outcome
	var vEnd time.Time
	if pace != nil {
		w.pace.lateMax = 0 // PaceLateMaxNs is this execution's own maximum
		defer func() { w.pace.lateMax = max(w.pace.lateMax, m.pace0.lateMax) }()
	}
	for i, cw := range ws {
		vEnd = latest(vEnd, cw.vEnd)
		w.pace.add(cw.pace)
		total.foldWorker(outs[i].o)
	}
	elapsed := union
	if pace != nil {
		// A paced block's time is its workers' virtual timeline, measured to
		// the latest virtual end (never closed at the schedule's end): the
		// union of their contiguous segments from t0.
		elapsed = vEnd.Sub(m.t0).Nanoseconds()
		s := m.t0.Sub(r.start).Nanoseconds()
		sc = bounds{first: s, last: s + elapsed, any: true}
	}
	if n.disabled {
		total.count = 0
	}
	w.taint++ // its workers allocated concurrently: no exact allocation figure
	w.addScope(sc.first, sc.last, sc.any, elapsed)
	for _, cw := range ws {
		if err == nil {
			err = r.handOver(w, cw)
		}
	}
	if lat != nil {
		var k uint64
		for _, cw := range ws {
			k += cw.latBuf.Count()
		}
		if int64(k) > r.latMax.Load() {
			return outcome{}, r.latErr(n.path)
		}
		lat.Reset()
		lat.Grow(int(k))
		for _, cw := range ws {
			lat.Merge(cw.latBuf)
		}
	}
	if err == nil && record {
		rec := r.seqRecord(n, w, &m, total, elapsed, 0, &sc, lat)
		if pace != nil {
			setPace(&rec, w, &m, pace.slack())
		}
		err = r.out(w, n, &rec)
	}
	if err == nil && h != nil {
		err = r.recordLat(w, h, delay+elapsed, n)
	}
	if err != nil {
		return outcome{}, err
	}
	return total, nil
}

// parWorkers creates the width workers of the parallel block n started by
// w, each with its task instances and buffers sized before the release.
func (r *run) parWorkers(n *node, w *worker, width int, childRecord, ownLat, reserved bool) ([]*worker, error) {
	k := int64(len(n.children))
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
			cw.pendLat = make([]stats.Samples, 0, lats)
		}
		if ownLat || lats != 0 {
			cw.latBuf = new(stats.Samples)
			if ownLat && n.dur == 0 {
				cw.latBuf.Grow(1)
			}
		}
		cw.reserved = reserved
		if err := r.instantiate(c, cw); err != nil {
			return nil, err
		}
		ws[i] = cw
	}
	return ws, nil
}

// foldWorker adds a parallel worker's outcome to o: counts are summed, the
// digest folded in worker order.
func (o *outcome) foldWorker(c outcome) {
	o.count += c.count
	o.expected += c.expected
	o.background += c.background
	o.digest = o.digest*0x100000001b3 + mix64(c.digest)
}

// runWorker runs child c on cw: once, or repeatedly until deadline when the
// block is timed, each start paced when the block is paced.
func (r *run) runWorker(ctx context.Context, c *node, cw *worker, record bool, lat *stats.Samples,
	every int64, deadline time.Time, pace *pacer) (outcome, error) {
	var total outcome
	phase := int64(cw.w.Index) % every
	for i := int64(0); ; i++ {
		var hist *stats.Samples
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

// ---- exact unions of measured intervals ----
//
// A parallel block, or a sequence with background items, is timed by the
// length of the union of its members' measured intervals. Keeping every
// interval until the scope ends costs 16 bytes per Do; the union below is
// computed exactly while the scope runs instead, so memory holds only what a
// member may still overlap, already merged.
//
// Each member (a worker) produces a stream of intervals whose starts never
// decrease, because one goroutine runs them one after another. So once a
// member has published intervals ending at wm, none of its later intervals
// starts before wm (its watermark). Every published batch is merged at once
// into pend, the sorted, disjoint union of everything published and not yet
// closed (union is associative, so merging early changes nothing), and every
// interval of pend that ends before L, the smallest watermark, is closed: no
// member can extend it any more. The result is exactly the union of every
// interval, touching intervals merged, as sorting them all at the end would
// give.
//
// Bound: pend holds the disjoint pieces of the union after L. A member that
// publishes regularly keeps L close to the present; a member inside a long
// Do, or not scheduled, holds L back, and the pieces since then must be kept:
// whether its Do covers them is not known before it ends. When many members
// overlap, those pieces merge into a few; when they do not, their number is
// bounded run-wide by spans.max, and a run that would exceed it fails with
// ErrSpanLimit rather than approximating the union.

// Span stream tuning. A worker offers its buffer to the union, without
// waiting for the union's lock, once it holds spanBatch intervals or its
// oldest unpublished data is spanFlushNs old; it waits for the lock only when
// the buffer reaches spanHardBatch, or when it finishes. Publishing is always
// outside every measured interval.
const (
	spanBatch     = 1024
	spanHardBatch = 16 * spanBatch
	spanFlushNs   = int64(time.Millisecond)
)

// spanStream is a member's channel into a union: a local buffer of folded
// intervals, published in batches. It is used by one goroutine at a time:
// its worker, or, for the stream a union writes its own result into, the
// holder of that union's lock.
type spanStream struct {
	u       *union
	m       *unionMember
	buf     []ival
	lastPub int64
}

// push appends [s, e] (s no earlier than any start pushed before) to the
// stream, folding it into the previous interval when they overlap or touch.
func (st *spanStream) push(s, e int64) {
	if n := len(st.buf); n > 0 && s <= st.buf[n-1].e {
		st.buf[n-1].e = max(st.buf[n-1].e, e)
	} else {
		st.buf = append(st.buf, ival{s, e})
	}
	if n := len(st.buf); n >= spanBatch || e-st.lastPub >= spanFlushNs {
		st.publish(n >= spanHardBatch)
	}
}

// publish hands the buffer to the union: always when wait, else only when
// the union's lock is free (the worker keeps buffering otherwise).
func (st *spanStream) publish(wait bool) {
	u := st.u
	if wait {
		u.mu.Lock()
	} else if !u.mu.TryLock() {
		return
	}
	end := st.buf[len(st.buf)-1].e
	u.add(st.m, st.buf, end, false)
	u.mu.Unlock()
	st.buf = st.buf[:0]
	st.lastPub = end
}

// finish publishes what remains and marks the member done: it adds no more
// intervals. A nil stream is a no-op.
func (st *spanStream) finish() {
	if st == nil {
		return
	}
	st.u.mu.Lock()
	st.u.add(st.m, st.buf, math.MaxInt64, true)
	st.u.mu.Unlock()
	st.buf = nil
}

// unionMember is one member of a union.
type unionMember struct {
	wm int64 // no later interval of the member starts before wm (MaxInt64: done)
	hi int   // index in union.wms
}

// union is the exact union of the measured intervals of one scope's members,
// computed as they arrive. Its closed intervals go, in order, to out, the
// stream of the worker that owns the scope (nil: only their total is kept).
// All fields are guarded by mu.
type union struct {
	mu      sync.Mutex
	r       *run
	out     *spanStream
	onErr   func(error)    // stops the scope when the union fails
	wms     []*unionMember // min-heap by watermark
	pend    []ival         // published, merged and not yet closed: sorted, disjoint, never touching
	tmp     []ival
	held    int64 // len(pend), as counted in run.spansHeld
	total   int64
	sc      bounds
	err     error
	members int
	done    int
}

func (r *run) newUnion(out *spanStream, onErr func(error)) *union {
	return &union{r: r, out: out, onErr: onErr}
}

// member registers a member none of whose intervals will start before wm,
// and returns its stream. wm must be no earlier than anything the union has
// closed.
func (u *union) member(wm int64) *spanStream {
	m := &unionMember{wm: wm}
	u.mu.Lock()
	m.hi = len(u.wms)
	u.wms = append(u.wms, m)
	u.wmUp(m.hi)
	u.members++
	u.mu.Unlock()
	return &spanStream{u: u, m: m, buf: make([]ival, 0, 64), lastPub: wm}
}

// add merges m's published intervals buf (sorted, disjoint) into pend, sets
// m's watermark to wm, closes what no member can still extend, and checks the
// run-wide bound.
func (u *union) add(m *unionMember, buf []ival, wm int64, done bool) {
	if u.err == nil && len(buf) > 0 {
		u.merge(buf)
	}
	m.wm = wm
	u.wmDown(m.hi)
	if done {
		u.done++
	}
	if u.err != nil {
		return
	}
	u.close()
	n := int64(len(u.pend))
	held := u.r.spansHeld.Add(n - u.held)
	u.held = n
	if held > u.r.spanMax.Load() {
		u.fail(fmt.Errorf("%w: %d disjoint measured intervals awaiting the exact union of a scope exceed %s = %d; raise it",
			ErrSpanLimit, held, PropSpansMax, u.r.spanMax.Load()))
	}
}

// merge folds buf into pend. Only the part of pend that buf can reach, from
// the first interval ending at or after buf's first start, is rewritten.
func (u *union) merge(buf []ival) {
	p := u.pend
	i, _ := slices.BinarySearchFunc(p, buf[0].s, func(x ival, s int64) int { return cmp.Compare(x.e, s) })
	tail := p[i:]
	t := u.tmp[:0]
	a, b := 0, 0
	for a < len(tail) || b < len(buf) {
		var x ival
		if b == len(buf) || (a < len(tail) && tail[a].s <= buf[b].s) {
			x = tail[a]
			a++
		} else {
			x = buf[b]
			b++
		}
		if n := len(t); n > 0 && x.s <= t[n-1].e {
			t[n-1].e = max(t[n-1].e, x.e)
		} else {
			t = append(t, x)
		}
	}
	p = append(p[:i], t...) // p[i-1].e < buf[0].s and < tail[0].s: nothing to fold at the seam
	u.pend = p
	u.tmp = t[:0]
}

// close closes, in order, every interval of pend that ends before the
// smallest watermark.
func (u *union) close() {
	limit := int64(math.MaxInt64)
	if len(u.wms) > 0 {
		limit = u.wms[0].wm
	}
	k := 0
	for k < len(u.pend) && u.pend[k].e < limit {
		u.emit(u.pend[k])
		k++
	}
	if k > 0 {
		u.pend = u.pend[:copy(u.pend, u.pend[k:])]
	}
}

// emit closes iv, an interval of the union: its length counts, and it goes to
// the owner's stream.
func (u *union) emit(iv ival) {
	u.total += iv.e - iv.s
	if !u.sc.any {
		u.sc.first, u.sc.any = iv.s, true
	}
	u.sc.last = iv.e
	if u.out != nil {
		u.out.push(iv.s, iv.e)
	}
}

// fail records err, drops what the union holds and stops the scope.
func (u *union) fail(err error) {
	u.err = err
	u.pend, u.tmp = nil, nil
	u.r.spansHeld.Add(-u.held)
	u.held = 0
	u.onErr(err)
}

// result returns the union's bounds and length once every member is done, or
// the error that stopped it.
func (u *union) result() (bounds, int64, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.err != nil {
		return bounds{}, 0, u.err
	}
	if u.done != u.members || len(u.pend) != 0 {
		return bounds{}, 0, fmt.Errorf("perf: internal error: union read with %d of %d members done and %d intervals held", u.done, u.members, len(u.pend))
	}
	return u.sc, u.total, nil
}

// wmUp and wmDown restore the min-heap order of u.wms (by watermark) from i.
func (u *union) wmUp(i int) {
	for i > 0 {
		p := (i - 1) / 2
		if u.wms[p].wm <= u.wms[i].wm {
			return
		}
		u.wmSwap(i, p)
		i = p
	}
}

func (u *union) wmDown(i int) {
	for {
		l := 2*i + 1
		if l >= len(u.wms) {
			return
		}
		c := l
		if r := l + 1; r < len(u.wms) && u.wms[r].wm < u.wms[l].wm {
			c = r
		}
		if u.wms[c].wm >= u.wms[i].wm {
			return
		}
		u.wmSwap(i, c)
		i = c
	}
}

func (u *union) wmSwap(i, j int) {
	u.wms[i], u.wms[j] = u.wms[j], u.wms[i]
	u.wms[i].hi, u.wms[j].hi = i, j
}
