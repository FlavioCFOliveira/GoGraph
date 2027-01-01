// Package metrics is GoGraph's optional observability surface.
//
// The package exposes lightweight counters and latency observers
// that public blocking APIs can populate. Two backends are wired up:
//
//   - the default no-op backend: zero overhead, used when no
//     external metrics system is configured.
//   - a Prometheus-compatible backend (opt-in via [SetBackend]):
//     once installed, latency histograms and counters are exported
//     through the standard prometheus.Registry mechanism.
//
// The Prometheus client_golang import is intentionally NOT a
// dependency of this package: keeping it out of go.mod means
// every consumer that doesn't want Prometheus pays no module-graph
// cost. Callers that want the Prometheus backend implement the
// [Backend] interface in their own code; the [Prometheus] helper
// lives in a separate internal/metrics/prometheus subpackage when
// added later.
//
// Wire-up. Every public blocking API in search/, search/centrality/,
// search/community/, search/flow/, search/extern/,
// graph/io/{csv,graphml,dot,jsonl}, and
// store/{wal,snapshot,txn,checkpoint,recovery,bulk} emits a
// latency observation under the name "<package-path>.<ExportedSymbol>"
// and increments a paired "<package-path>.<ExportedSymbol>.errors"
// counter on the error path. The authoritative inventory of every
// wired metric is in docs/metrics.md; the wireup smoke test in
// internal/metrics/wireup_test.go fails loudly if a wired symbol
// stops emitting its expected name.
//
// Labels. A bounded dimension of one event is carried as a [Labels] set on a
// labelled emission ([IncCounterLabelled], [ObserveLatencyLabelled],
// [SetGaugeLabelled], [TimeLabelled]). A backend opts into labelled series by
// implementing [LabelledBackend]; any other backend receives the emission under
// the bare family name. Label sets are built once at package initialisation
// from closed value sets, so an emission allocates nothing and the number of
// series stays bounded.
//
// Periodic publication. A component that counts its events with its own
// atomics exposes a Publish method; a [Publisher] runs those methods on one
// owned goroutine every interval and once more on Close (publisher.go).
package metrics

import (
	"sync/atomic"
	"time"
)

// Backend is the interface every metrics sink implements. It is
// intentionally tiny so the no-op default is zero overhead.
type Backend interface {
	// IncCounter increments the named counter by delta.
	IncCounter(name string, delta uint64)
	// ObserveLatency records a single latency sample under name.
	ObserveLatency(name string, d time.Duration)
	// SetGauge records the CURRENT value of a quantity that can go down as
	// well as up.
	//
	// A counter cannot express one: the module's bounded-resources mandate asks
	// that every cache, pool and queue surface its UTILISATION, and utilisation
	// falls when the resource is released. MVCC version memory is the case that
	// forced it — the number of live version records rises with write churn and
	// falls when the reclaimer sweeps, and a monotonic counter can describe
	// neither the level nor the bound.
	SetGauge(name string, v float64)
}

// noopBackend ignores every event. It is the default until
// [SetBackend] swaps it out.
type noopBackend struct{}

func (noopBackend) IncCounter(string, uint64)            {}
func (noopBackend) ObserveLatency(string, time.Duration) {}
func (noopBackend) SetGauge(string, float64)             {}

// backendPtr is an atomic.Pointer wrapping a [Backend]; readers
// snap the current pointer on every event so backend swaps are
// lock-free and visible to all goroutines.
var backendPtr atomic.Pointer[Backend]

// current returns the active backend, lazily installing the no-op
// default on first access. It is nil-safe under concurrency: a
// SetBackend(nil) racing between the CompareAndSwap and the reload can
// leave backendPtr nil again, so the final value is dereferenced only
// when non-nil and otherwise falls back to a fresh no-op backend rather
// than dereferencing a nil pointer.
func current() Backend {
	if p := backendPtr.Load(); p != nil {
		return *p
	}
	def := Backend(noopBackend{})
	backendPtr.CompareAndSwap(nil, &def)
	if p := backendPtr.Load(); p != nil {
		return *p
	}
	// A concurrent SetBackend(nil) reset the pointer between the CAS and
	// this reload. Fall back to a no-op backend; never dereference nil.
	return noopBackend{}
}

// installed reports whether a backend other than the no-op default is there. One atomic
// load and a type test.
func installed() bool {
	p := backendPtr.Load()
	if p == nil {
		return false
	}
	_, noop := (*p).(noopBackend)
	return !noop
}

// now returns the time for the start of a stopwatch, and the zero time, without a look at
// the clock, when no backend would receive the duration.
func now() time.Time {
	if !installed() {
		return time.Time{}
	}
	return time.Now()
}

// SetBackend swaps the global metrics sink. Pass nil to restore the
// no-op default. The function is safe to call from any goroutine at
// any time; in-flight events on the previous backend complete
// against the previous pointer.
func SetBackend(b Backend) {
	if b == nil {
		def := Backend(noopBackend{})
		backendPtr.Store(&def)
		return
	}
	backendPtr.Store(&b)
}

// IncCounter increments the named counter by delta on the current
// backend.
func IncCounter(name string, delta uint64) {
	current().IncCounter(name, delta)
}

// SetGauge records the current value of name on the current backend.
//
// Safe for concurrent use; a no-op until a backend is installed.
func SetGauge(name string, v float64) {
	current().SetGauge(name, v)
}

// ObserveLatency records a latency sample on the current backend.
func ObserveLatency(name string, d time.Duration) {
	current().ObserveLatency(name, d)
}

// Stopwatch measures the latency of one operation. Obtain it from [Time] and
// call [Stopwatch.Stop] — typically deferred — to record the elapsed time under
// the operation's name.
//
// Unlike a returned closure (which escapes to the heap), a Stopwatch is a value
// returned by value, so the idiomatic `defer metrics.Time("op").Stop()` records
// no per-call heap allocation: the value lives in the caller's frame and the
// deferred value-receiver call is open-coded.
//
// The clock is read only for a backend: a Stopwatch started while none is installed measures
// nothing, and its Stop reports nothing, also when a backend has been installed meanwhile.
type Stopwatch struct {
	start time.Time // zero when no backend was installed at the start
	name  string
}

// Time starts a [Stopwatch] for the named operation. Usage:
//
//	defer metrics.Time("search.dijkstra").Stop()
//
// Without a backend it costs one atomic load and reads no clock. It never allocates.
func Time(name string) Stopwatch {
	return Stopwatch{name: name, start: now()}
}

// Stop records the time elapsed since the Stopwatch was started, as the latency
// of its operation on the current backend. It does nothing when no backend was installed at
// the start.
func (s Stopwatch) Stop() {
	if s.start.IsZero() {
		return
	}
	current().ObserveLatency(s.name, time.Since(s.start))
}

// LabelledStopwatch is the labelled counterpart of [Stopwatch]: obtain it from
// [TimeLabelled] and call [LabelledStopwatch.Stop] to record the elapsed time on
// the series (name, labels). Like Stopwatch it is a value, so a deferred Stop
// records no heap allocation, and like Stopwatch it reads the clock only for a backend.
type LabelledStopwatch struct {
	start  time.Time
	name   string
	labels Labels
}

// TimeLabelled starts a [LabelledStopwatch] for the labelled series
// (name, labels).
func TimeLabelled(name string, labels Labels) LabelledStopwatch {
	return LabelledStopwatch{name: name, labels: labels, start: now()}
}

// Stop records the time elapsed since the LabelledStopwatch was started on the
// current backend; see [LabelledBackend] for a backend without label support. It does nothing
// when no backend was installed at the start.
func (s LabelledStopwatch) Stop() {
	if s.start.IsZero() {
		return
	}
	ObserveLatencyLabelled(s.name, s.labels, time.Since(s.start))
}
