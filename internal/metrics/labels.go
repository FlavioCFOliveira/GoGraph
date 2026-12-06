package metrics

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// Label is one name/value dimension of a labelled series.
//
// Name should match [a-zA-Z_][a-zA-Z0-9_]*; a backend that renders labels
// (the Prometheus registry) sanitizes anything else. Value is free text.
// Label is a plain value with no methods that mutate it, so it is safe for
// concurrent use.
type Label struct {
	Name  string
	Value string
}

// Labels is an immutable, ordered set of [Label] pairs identifying one series
// of a metric family.
//
// Build a Labels once, at package initialisation, with [NewLabels], and pass it
// by value on every emission: copying it copies one pointer, so an emission
// allocates nothing. Every label value must come from a closed set fixed in
// code, never from request data, so the number of series a family can produce
// is bounded by construction.
//
// The zero Labels is the empty set. Labels is immutable after construction and
// therefore safe for concurrent use.
type Labels struct {
	set *labelSet
}

// labelSet is the shared, never-mutated backing of a [Labels] value.
type labelSet struct {
	pairs []Label
	key   string
}

// NewLabels returns the label set holding pairs, sorted by name. When a name
// occurs more than once the last occurrence wins. An empty argument list yields
// the empty set.
//
// NewLabels allocates; call it once per distinct set (typically into a
// package-level variable), not once per emission.
func NewLabels(pairs ...Label) Labels {
	if len(pairs) == 0 {
		return Labels{}
	}
	byName := make(map[string]string, len(pairs))
	for _, p := range pairs {
		byName[p.Name] = p.Value
	}
	out := make([]Label, 0, len(byName))
	for n, v := range byName {
		out = append(out, Label{Name: n, Value: v})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	var b strings.Builder
	for _, p := range out {
		// Length-prefixed, so no name or value content can make two distinct
		// sets share a key.
		b.WriteString(strconv.Itoa(len(p.Name)))
		b.WriteByte(':')
		b.WriteString(p.Name)
		b.WriteString(strconv.Itoa(len(p.Value)))
		b.WriteByte(':')
		b.WriteString(p.Value)
	}
	return Labels{set: &labelSet{pairs: out, key: b.String()}}
}

// Len returns the number of labels in the set.
func (l Labels) Len() int {
	if l.set == nil {
		return 0
	}
	return len(l.set.pairs)
}

// At returns the i-th label in name order. It panics when i is out of range,
// exactly as a slice index does.
func (l Labels) At(i int) Label { return l.set.pairs[i] }

// Key returns a string that is equal for two sets exactly when they hold the
// same pairs. It is "" for the empty set. Backends use it to key a series.
func (l Labels) Key() string {
	if l.set == nil {
		return ""
	}
	return l.set.key
}

// String renders the set as {name="value",...} with Go-quoted values, for logs
// and test failure messages. The empty set renders as "{}".
func (l Labels) String() string {
	var b strings.Builder
	b.WriteByte('{')
	for i := 0; i < l.Len(); i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		p := l.At(i)
		b.WriteString(p.Name)
		b.WriteByte('=')
		b.WriteString(strconv.Quote(p.Value))
	}
	b.WriteByte('}')
	return b.String()
}

// LabelledBackend is the optional extension a [Backend] implements to record
// labelled series. It is detected by type assertion on every labelled
// emission, so implementing it is all a backend needs to do.
//
// A Backend that does NOT implement it still receives every labelled emission,
// under the bare family name with the labels dropped: counter deltas and
// latency samples of all label values aggregate into the one unlabelled series,
// and a labelled gauge is last-writer-wins across its label values. Nothing is
// lost from a counter or a histogram; only the breakdown is.
//
// Implementations must be safe for concurrent use, like [Backend].
type LabelledBackend interface {
	Backend
	// IncCounterLabelled increments the series (name, labels) by delta.
	IncCounterLabelled(name string, labels Labels, delta uint64)
	// ObserveLatencyLabelled records one latency sample on (name, labels).
	ObserveLatencyLabelled(name string, labels Labels, d time.Duration)
	// SetGaugeLabelled records the current value of (name, labels).
	SetGaugeLabelled(name string, labels Labels, v float64)
}

func (noopBackend) IncCounterLabelled(string, Labels, uint64)            {}
func (noopBackend) ObserveLatencyLabelled(string, Labels, time.Duration) {}
func (noopBackend) SetGaugeLabelled(string, Labels, float64)             {}

// IncCounterLabelled increments the labelled counter (name, labels) by delta on
// the current backend; see [LabelledBackend] for what a backend without label
// support receives.
//
// Safe for concurrent use; allocation-free.
func IncCounterLabelled(name string, labels Labels, delta uint64) {
	b := current()
	if lb, ok := b.(LabelledBackend); ok {
		lb.IncCounterLabelled(name, labels, delta)
		return
	}
	b.IncCounter(name, delta)
}

// ObserveLatencyLabelled records one latency sample on (name, labels) on the
// current backend; see [LabelledBackend] for the fallback.
//
// Safe for concurrent use; allocation-free.
func ObserveLatencyLabelled(name string, labels Labels, d time.Duration) {
	b := current()
	if lb, ok := b.(LabelledBackend); ok {
		lb.ObserveLatencyLabelled(name, labels, d)
		return
	}
	b.ObserveLatency(name, d)
}

// SetGaugeLabelled records the current value of (name, labels) on the current
// backend; see [LabelledBackend] for the fallback.
//
// Safe for concurrent use; allocation-free.
func SetGaugeLabelled(name string, labels Labels, v float64) {
	b := current()
	if lb, ok := b.(LabelledBackend); ok {
		lb.SetGaugeLabelled(name, labels, v)
		return
	}
	b.SetGauge(name, v)
}
