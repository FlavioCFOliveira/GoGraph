// Package perf is the engine of the GoGraph benchmark framework: the task
// contract, the explicit task registry, the binding of a parsed workload
// script to that registry, and the execution that streams one Record per
// measured execution to a Sink.
//
// Responsibility: run a bound script exactly as written and fail loudly. It
// does not parse text (bench/perf/script), compute statistics
// (bench/perf/stats), provide inputs or fixtures, or format reports.
//
// The design follows the Lucene benchmark module (Lucene 10.6.0,
// lucene/benchmark/src/java/org/apache/lucene/benchmark/byTask: tasks/PerfTask.java,
// tasks/TaskSequence.java, PerfRunData.java, utils/Config.java); the principle
// map and its deviations are recorded in docs/design-benchmark-framework.md.
//
// Execution model, as in Lucene:
//
//   - Every task execution runs Setup, a measured Do, and Teardown; only Do is
//     timed. Do returns its own work count.
//   - A sequence adds no count of its own: its count, expected-error count and
//     digest are its children's sum. A sequence's ": N" repeats its children
//     inside one execution, so it yields one record.
//   - "-" zeroes the count of a task or sequence; ">" suppresses the records of
//     every execution inside a sequence and attaches a latency histogram of its
//     direct children to the sequence's record instead.
//   - NewRound, ResetInputs, ResetSystem and ClearStats are engine controls:
//     they are never recorded and never counted.
//
// This package runs serial sequences only. Parallel blocks, ": 5s",
// rate-paced and background items are rejected by Bind with
// errors.ErrUnsupported.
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
// A ParamSpec is plain data, safe for concurrent reads.
type ParamSpec struct {
	Name     string
	Kind     Kind
	Required bool
	Default  string
	Doc      string
}

// Task is one benchmark operation, created per run by its TaskType's New.
//
// Setup and Teardown run around every execution, outside the timed region;
// Do is the measured body and returns its own work count (Lucene
// PerfTask.runAndMaybeStats). Long-lived objects are built by state tasks and
// kept in the RunContext under a StateKey, never rebuilt in Setup.
//
// Concurrency: the serial engine calls a Task from one goroutine at a time. A
// Task type meant for parallel blocks must state its own contract.
type Task interface {
	Setup(ctx context.Context, rc *RunContext) error
	Do(ctx context.Context, rc *RunContext, w Worker) (Result, error)
	Teardown(ctx context.Context, rc *RunContext, res Result) error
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
// whole block, from 0 to Width-1. The serial engine always runs worker 0 of 1.
//
// A Worker is a plain value, safe to copy and read concurrently.
type Worker struct {
	Index int
	Width int
}

// TaskType declares a task: its name in scripts, its work unit, the GoGraph
// packages it exercises, its parameters, the errors that count as expected
// outcomes instead of failures (matched with errors.Is), and its constructor.
//
// A TaskType is plain data, safe for concurrent reads; New must be safe to
// call from several runs at once.
type TaskType struct {
	Name     string
	Unit     string
	Packages []string
	Params   []ParamSpec
	Expected []error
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
