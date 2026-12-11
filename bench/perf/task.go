// Package perf is the engine of the GoGraph benchmark framework: the task
// contract, the explicit task registry, the binding of a parsed workload
// script to that registry, and the execution that streams one Record per
// measured execution to a Sink.
//
// Responsibility: run a bound script exactly as written and fail loudly. It
// does not parse text (bench/perf/script), compute statistics
// (bench/perf/stats), provide inputs (bench/perf/feed) or fixtures
// (bench/perf/fixture), or format reports (bench/perf/report).
//
// The design follows the Lucene benchmark module (Lucene 10.6.0,
// lucene/benchmark/src/java/org/apache/lucene/benchmark/byTask: tasks/PerfTask.java,
// tasks/TaskSequence.java, PerfRunData.java, utils/Config.java); the principle
// map and its deviations are recorded in docs/design-benchmark-framework.md.
//
// Execution model, as in Lucene:
//
//   - Every task execution runs Setup (or SetupWorker, WorkerSetup), a
//     measured Do, an optional unmeasured Verify (Verifier), and Teardown;
//     only Do is timed. Do returns its own work count, unless the task
//     derives it from Do's output after the clock stops (CountingVerifier).
//   - A sequence adds no count of its own: its count, expected-error count and
//     digest are its children's sum. A sequence's ": N" repeats its children
//     inside one execution, so it yields one record.
//   - "-" zeroes the count of a task or sequence; ">" suppresses the records of
//     every execution inside a sequence and attaches the exact latency samples
//     of its direct children to the sequence's record instead.
//   - NewRound, ResetInputs, ResetSystem and ClearStats are engine controls:
//     they are never recorded and never counted. Report task types
//     (TaskType.Report) run the same way.
//
// Concurrency is static and explicit (Lucene TaskSequence.doParallelTasks):
//
//   - "[ c1 … ck ] : N" starts exactly N×k workers; worker i runs child i mod k
//     once with Worker{Index: i, Width: N×k} and fresh task instances. ": ${p}"
//     takes N from an integer property; "[ … ] : 5s" starts k workers that
//     repeat their child until the deadline; "[ … ] : *" is rejected. The
//     property parallel.max bounds every width at bind time.
//   - All workers are started behind a barrier before the block's clock
//     starts. The first worker error cancels the block, every worker is
//     joined, and the run fails with that worker's TaskError.
//   - A parallel block's digest folds its workers' digests in worker order, so
//     it does not depend on scheduling.
//   - ": 5s" holds for serial, parallel and paced sequences: no operation
//     starts at or after the deadline. ": N : R/s" starts operation k at
//     t0 + k/R on an absolute timeline: a timer sleeps until a tenth of the
//     step (at most 5 ms) before the slot, then the clock is polled.
//   - "item &" runs the item in the background under the enclosing sequence
//     execution: it is stopped (its context cancelled with a stop cause) and
//     joined when the sequence's own children finish, and its count is added.
//     A stop is a normal end; any other background error fails the run.
//   - Controls and report tasks are rejected inside parallel blocks and
//     background items: they change run-wide state.
package perf

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
)

// Sentinel errors.
var (
	// ErrExhausted is returned by a task's Do when its input has no more
	// items. It ends the nearest enclosing ": *" sequence; anywhere else it
	// aborts the run.
	ErrExhausted = errors.New("perf: input exhausted")
	// ErrRecordLimit aborts a run that would emit more records than the
	// records.max property allows since the last ClearStats.
	ErrRecordLimit = errors.New("perf: record limit reached")
	// ErrLatencyLimit aborts a run in which one '>' execution would keep more
	// latency samples than the latency.max property allows.
	ErrLatencyLimit = errors.New("perf: latency sample limit reached")
	// ErrSpanLimit aborts a run that would hold more measured intervals for
	// an exact union than the spans.max property allows.
	ErrSpanLimit = errors.New("perf: measured interval limit reached")
	// ErrUnknownTask, ErrUnknownParam and ErrUnknownProperty are wrapped by
	// Bind's errors for names the registry does not know.
	ErrUnknownTask     = errors.New("perf: unknown task")
	ErrUnknownParam    = errors.New("perf: unknown parameter")
	ErrUnknownProperty = errors.New("perf: unknown property")
	// ErrInvalidValue is wrapped by Bind's errors for a value of the wrong type
	// or out of range, and for a missing required parameter.
	ErrInvalidValue = errors.New("perf: invalid value")
	// ErrStateExists is returned by StateKey.Put for a key already holding a
	// state.
	ErrStateExists = errors.New("perf: state already set")
)

// Kind is the type of a parameter or property value. It is a plain value,
// safe for concurrent use.
type Kind = script.LiteralKind

// Value kinds, shared with the script literals.
const (
	KindInt      = script.LitInt
	KindFloat    = script.LitFloat
	KindDuration = script.LitDuration
	KindString   = script.LitString
	KindBool     = script.LitBool
)

// ParamSpec declares one task parameter or one property.
//
// Default is the value used when the script omits the name, written in plain
// form ("10", "0.5", "2ms", "text", "true"); an empty Default with Required
// false means the kind's zero value.
//
// Three fields apply to properties only; Register rejects a task parameter
// that sets any of them:
//
//   - Check, when non-nil, validates every value of the property in plain
//     form, the default included; Bind fails with its error, so an invalid
//     value is a bind error, not a run failure.
//   - NoSweep marks a property that holds one value for the whole run: Bind
//     rejects a sweep of it (for example a process-global setting that a
//     round must not switch).
//   - RequiresTask names a task type that must appear in the script whenever
//     the script, or a -set override, sets the property: Bind rejects a set
//     property that no task would read.
//
// A ParamSpec is plain data, safe for concurrent reads; Check must be safe to
// call from several goroutines at once.
type ParamSpec struct {
	Name         string
	Kind         Kind
	Required     bool
	Default      string
	Doc          string
	Check        func(text string) error
	NoSweep      bool
	RequiresTask string
}

// Task is one benchmark operation, created per run by its TaskType's New.
//
// Setup and Teardown run around every execution, outside the timed region;
// Do is the measured body and returns its own work count (Lucene
// PerfTask.runAndMaybeStats). Long-lived objects are built by state tasks and
// kept in the RunContext under a StateKey, never rebuilt in Setup.
//
// Concurrency: the engine calls one Task instance from one goroutine at a
// time. Each parallel worker and each background item owns fresh instances of
// its subtree's tasks, so instances are never shared between goroutines;
// state shared through the RunContext must be safe for concurrent use.
type Task interface {
	Setup(ctx context.Context, rc *RunContext) error
	Do(ctx context.Context, rc *RunContext, w Worker) (Result, error)
	Teardown(ctx context.Context, rc *RunContext, res Result) error
}

// Verifier is implemented by a Task that checks or digests its result outside
// the measured region. The engine calls Verify after Do succeeded (or failed
// with an expected error) and before Teardown, with Do's Result and the same
// Worker. The returned digest replaces Result.Digest on the record and in
// every enclosing digest; Result.Count is kept unless the task also
// implements CountingVerifier. An error fails the run in phase "verify".
//
// Verify is never measured: it runs after the record's end readings, so it is
// excluded from the record's ElapsedNs, latency sample and allocation figures,
// and the engine subtracts its time (and, with alloc.exact, its allocation)
// from every enclosing record, exactly like the framework's own bookkeeping.
// A task that computes a digest or golden check inside Do should move that
// work here. Tasks that do not implement Verifier are unaffected.
//
// Concurrency: as for Task, one instance is called from one goroutine at a
// time.
type Verifier interface {
	Verify(ctx context.Context, rc *RunContext, w Worker, res Result) (digest uint64, err error)
}

// CountingVerifier is a Verifier that also supplies the execution's work
// count, for a task whose count is derived from its output by work that is
// not the measured GoGraph call (for example a scan of a reached-node vector):
// Do returns the output untouched and VerifyCount counts it after the clock
// stops. The engine calls VerifyCount in place of Verify; the returned count
// replaces Result.Count on the record, in every enclosing count and in the
// Result passed to Teardown, and the returned digest replaces Result.Digest
// as Verify's does. A disabled item ("-") still records a zero count. An
// error fails the run in phase "verify".
//
// VerifyCount is unmeasured exactly as Verify is (see Verifier).
//
// Concurrency: as for Task, one instance is called from one goroutine at a
// time.
type CountingVerifier interface {
	Verifier
	VerifyCount(ctx context.Context, rc *RunContext, w Worker, res Result) (count int64, digest uint64, err error)
}

// WorkerSetup is implemented by a Task whose unmeasured preparation needs the
// identity of the execution it prepares, for example to draw that execution's
// input from a feed partitioned by worker index, so the draw stays out of the
// timed Do. The engine calls SetupWorker in place of Setup, with exactly the
// Worker (Index, Width and Iter) that the following Do receives.
//
// SetupWorker may return ErrExhausted: it then ends the nearest enclosing
// ": *" sequence, as from Do, and aborts the run anywhere else. Teardown is not
// called after a failed SetupWorker, as after a failed Setup. When the
// execution then does not start (a timed sequence whose deadline passed),
// Teardown runs and the next SetupWorker of that task receives the same
// Worker again.
//
// Concurrency: as for Task, one instance is called from one goroutine at a
// time.
type WorkerSetup interface {
	SetupWorker(ctx context.Context, rc *RunContext, w Worker) error
}

// Result is what one Do produced: Count work units of the task's Unit, and a
// Digest of the produced data that lets a run verify its own output.
//
// A Result is a plain value, safe to copy and read concurrently.
type Result struct {
	Count  int64
	Digest uint64
}

// Worker identifies the worker running an execution: Index is stable for the
// whole parallel block, from 0 to Width-1; serial code outside any block runs
// as worker 0 of 1, and a background item keeps the index and width of the
// worker that started it. Iter is the number of earlier executions of the same
// task by the same worker, from 0, so inputs can be partitioned by (Index,
// Iter) and never by scheduling order.
//
// A Worker is a plain value, safe to copy and read concurrently.
type Worker struct {
	Index int
	Width int
	Iter  int64
}

// TaskType declares a task: its name in scripts, its work unit, the GoGraph
// packages it exercises, its parameters, the errors that count as expected
// outcomes instead of failures (matched with errors.Is), and its constructor.
//
// Report marks a view task (bench/perf/report): the engine runs it like a
// control — never timed, recorded or counted — and rejects it inside parallel
// blocks and background items.
//
// Fixture marks a task whose measured Do builds a fixture or a long-lived
// state that later tasks read (a graph load, a store or engine open, a server
// start). Its record times real GoGraph work and counts the units it built,
// but its rate is a one-off build rate, not steady-state throughput: the
// engine copies the mark to Record.Fixture, and the report views and outputs
// label such rows so they are not read as benchmark throughput.
//
// Serial marks a task that must not run inside a parallel block or a
// background item, for example because its setup resets state shared by every
// worker: Bind rejects it there, naming the task and the enclosing block.
//
// Check, when non-nil, validates a bound item's parameter values (for example
// a name that must be one of a fixed set); Bind calls it once per item and
// fails with its error, so an invalid value is a bind error, not a run
// failure.
//
// A TaskType is plain data, safe for concurrent reads; New and Check must be
// safe to call from several goroutines at once, because every parallel worker
// instantiates its own tasks.
type TaskType struct {
	Name     string
	Unit     string
	Packages []string
	Params   []ParamSpec
	Expected []error
	Report   bool
	Serial   bool
	Fixture  bool
	Check    func(Params) error
	New      func(Params) (Task, error)
}

// value is a typed parameter or property value.
type value struct {
	kind Kind
	i    int64
	f    float64
	d    time.Duration
	s    string
	b    bool
}

// Params holds a task's bound parameter values, defaults included.
//
// Params is immutable after Bind and safe for concurrent reads.
type Params struct {
	vals map[string]value
}

func (p Params) get(name string, kind Kind) (value, error) {
	v, ok := p.vals[name]
	if !ok {
		return value{}, fmt.Errorf("%w: parameter %q is not declared", ErrUnknownParam, name)
	}
	if v.kind != kind {
		return value{}, fmt.Errorf("%w: parameter %q is %s, not %s", ErrInvalidValue, name, v.kind, kind)
	}
	return v, nil
}

// Int returns an int parameter.
func (p Params) Int(name string) (int64, error) {
	v, err := p.get(name, KindInt)
	return v.i, err
}

// Float returns a float parameter.
func (p Params) Float(name string) (float64, error) {
	v, err := p.get(name, KindFloat)
	return v.f, err
}

// Duration returns a duration parameter.
func (p Params) Duration(name string) (time.Duration, error) {
	v, err := p.get(name, KindDuration)
	return v.d, err
}

// Str returns a string parameter.
func (p Params) Str(name string) (string, error) {
	v, err := p.get(name, KindString)
	return v.s, err
}

// Bool returns a bool parameter.
func (p Params) Bool(name string) (bool, error) {
	v, err := p.get(name, KindBool)
	return v.b, err
}

// Eraser is implemented by a state whose persistent data ResetSystem(erase:
// true) must delete after closing it. The engine calls Erase once, after
// Close, never concurrently with another method of the state.
type Eraser interface {
	Erase() error
}

// Annotator is implemented by a Sink that records facts discovered during a
// run, such as fixture fingerprints, in the run's description. Annotate must
// be safe for concurrent use; value must be JSON-encodable.
type Annotator interface {
	Annotate(key string, value any) error
}

// Input is a workload input that ResetInputs rewinds to its first item, so
// every phase that follows a rewind reads the same sequence. The engine calls
// Rewind only between executions, never concurrently with the tasks that
// read the input.
type Input interface {
	Rewind() error
}

// stateID gives each StateKey an identity of its own.
type stateID struct{ name string }

// StateKey names one long-lived object of type T held in a RunContext. Two
// keys from separate NewStateKey calls never collide, whatever their names.
//
// A StateKey is immutable and safe for concurrent use; the methods are as
// safe as the RunContext they act on.
type StateKey[T io.Closer] struct {
	id *stateID
}

// NewStateKey returns a new key; name is used in error messages.
func NewStateKey[T io.Closer](name string) StateKey[T] {
	return StateKey[T]{id: &stateID{name: name}}
}

// Name returns the key's name.
func (k StateKey[T]) Name() string { return k.id.name }

// Put stores v under k. It fails with ErrStateExists when k already holds a
// state: replacing one silently would leak it.
func (k StateKey[T]) Put(rc *RunContext, v T) error { return rc.putState(k.id, v) }

// Get returns the state under k.
func (k StateKey[T]) Get(rc *RunContext) (T, bool) {
	var zero T
	c, ok := rc.state(k.id)
	if !ok {
		return zero, false
	}
	v, ok := c.(T)
	return v, ok
}

// Close closes and removes the state under k; it is a no-op when k is empty.
func (k StateKey[T]) Close(rc *RunContext) error { return rc.closeState(k.id) }
