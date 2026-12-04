package prometheus

// labelled.go — labelled series (rmp #2201).
//
// A labelled series is identified by its family name and a
// [metrics.Labels] set. The hot path is one lock-free sync.Map load keyed by
// (raw name, Labels.Key()); the key is a struct of two strings and does not
// escape the Load, so an established series is reached with no allocation. The
// first emission sanitizes the family name, renders the label pairs once into
// their exposition text, and inserts into a canonical map keyed by
// (sanitized family, rendered labels), so two raw spellings that render to the
// same series share one accumulator, exactly as unlabelled names do.
//
// Cardinality: the number of series equals the number of distinct
// (family, label set) pairs emitted. The metrics package requires label values
// to come from closed sets fixed in code, so the maps are bounded by the code,
// not by the data.

import (
	"math"
	"strings"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// seriesKey identifies a labelled series by raw name and canonical label key.
type seriesKey struct {
	name   string
	labels string
}

// labelledCounter is one labelled counter series.
type labelledCounter struct {
	family string // sanitized family name
	labels string // rendered label pairs, without braces
	c      counter
}

// labelledGauge is one labelled gauge series.
type labelledGauge struct {
	family string
	labels string
	g      gauge
}

// labelledHist is one labelled histogram series.
type labelledHist struct {
	family string
	labels string
	h      histogram
}

// add increments the counter by delta, with the same promotion rule as
// [Registry.IncCounter]. The labelled path is not the measured hot path the
// IncCounter body is written out for, so a method call is acceptable here.
func (c *counter) add(delta uint64) {
	if s := c.shards.Load(); s != nil {
		s.slots[shardIndex()].n.Add(delta)
		return
	}
	if v := c.value.Add(delta); v&probeMask == 0 {
		c.probe()
	}
}

// sanitizeLabelName maps an arbitrary string onto the Prometheus label-name
// grammar [a-zA-Z_][a-zA-Z0-9_]*. A name that would start with the reserved
// "__" prefix is prefixed with "x", and on a histogram the reserved "le" is
// renamed "le_", so a caller-supplied label can never forge a bucket bound.
func sanitizeLabelName(name string, histogram bool) string {
	var b strings.Builder
	b.Grow(len(name) + 1)
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
			b.WriteRune(r)
		case r >= '0' && r <= '9':
			if i == 0 {
				b.WriteByte('_')
			}
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	s := b.String()
	switch {
	case s == "":
		return "_"
	case strings.HasPrefix(s, "__"):
		return "x" + s
	case histogram && s == "le":
		return "le_"
	}
	return s
}

// escapeLabelValue escapes a label value for the text exposition format:
// backslash, double quote and line feed are the three characters the format
// requires escaping.
func escapeLabelValue(v string) string {
	if !strings.ContainsAny(v, "\\\"\n") {
		return v
	}
	var b strings.Builder
	b.Grow(len(v) + 4)
	for i := 0; i < len(v); i++ {
		switch c := v[i]; c {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// renderLabels renders ls as `a="x",b="y"` (no braces). Two pairs whose names
// sanitize to the same label name would make an invalid sample; the first, in
// name order, is kept and the rest are dropped.
func renderLabels(ls metrics.Labels, histogram bool) string {
	var b strings.Builder
	seen := make(map[string]struct{}, ls.Len())
	for i := 0; i < ls.Len(); i++ {
		p := ls.At(i)
		name := sanitizeLabelName(p.Name, histogram)
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(name)
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(p.Value))
		b.WriteByte('"')
	}
	return b.String()
}

func (r *Registry) getOrCreateLabelledCounter(name string, ls metrics.Labels) *labelledCounter {
	k := seriesKey{name: name, labels: ls.Key()}
	if v, ok := r.lcounterByRaw.Load(k); ok {
		//nolint:forcetypeassert // lcounterByRaw is written only below, with a *labelledCounter
		return v.(*labelledCounter)
	}
	fam, rendered := sanitize(name), renderLabels(ls, false)
	actual, _ := r.lcounters.LoadOrStore(seriesKey{name: fam, labels: rendered},
		&labelledCounter{family: fam, labels: rendered})
	//nolint:forcetypeassert // r.lcounters holds only *labelledCounter (the LoadOrStore above)
	c := actual.(*labelledCounter)
	r.lcounterByRaw.Store(k, c)
	return c
}

func (r *Registry) getOrCreateLabelledGauge(name string, ls metrics.Labels) *labelledGauge {
	k := seriesKey{name: name, labels: ls.Key()}
	if v, ok := r.lgaugeByRaw.Load(k); ok {
		//nolint:forcetypeassert // lgaugeByRaw is written only below, with a *labelledGauge
		return v.(*labelledGauge)
	}
	fam, rendered := sanitize(name), renderLabels(ls, false)
	actual, _ := r.lgauges.LoadOrStore(seriesKey{name: fam, labels: rendered},
		&labelledGauge{family: fam, labels: rendered})
	//nolint:forcetypeassert // r.lgauges holds only *labelledGauge (the LoadOrStore above)
	g := actual.(*labelledGauge)
	r.lgaugeByRaw.Store(k, g)
	return g
}

func (r *Registry) getOrCreateLabelledHist(name string, ls metrics.Labels) *labelledHist {
	k := seriesKey{name: name, labels: ls.Key()}
	if v, ok := r.lhistByRaw.Load(k); ok {
		//nolint:forcetypeassert // lhistByRaw is written only below, with a *labelledHist
		return v.(*labelledHist)
	}
	fam, rendered := sanitize(name), renderLabels(ls, true)
	actual, _ := r.lhists.LoadOrStore(seriesKey{name: fam, labels: rendered},
		&labelledHist{family: fam, labels: rendered})
	//nolint:forcetypeassert // r.lhists holds only *labelledHist (the LoadOrStore above)
	h := actual.(*labelledHist)
	r.lhistByRaw.Store(k, h)
	return h
}

// IncCounterLabelled implements [metrics.LabelledBackend]. An empty label set
// is the unlabelled series of the same name.
func (r *Registry) IncCounterLabelled(name string, ls metrics.Labels, delta uint64) {
	if ls.Len() == 0 {
		r.IncCounter(name, delta)
		return
	}
	r.getOrCreateLabelledCounter(name, ls).c.add(delta)
}

// SetGaugeLabelled implements [metrics.LabelledBackend]. An empty label set is
// the unlabelled series of the same name.
func (r *Registry) SetGaugeLabelled(name string, ls metrics.Labels, v float64) {
	if ls.Len() == 0 {
		r.SetGauge(name, v)
		return
	}
	r.getOrCreateLabelledGauge(name, ls).g.value.Store(math.Float64bits(v))
}

// ObserveLatencyLabelled implements [metrics.LabelledBackend]. An empty label
// set is the unlabelled series of the same name.
func (r *Registry) ObserveLatencyLabelled(name string, ls metrics.Labels, d time.Duration) {
	if ls.Len() == 0 {
		r.ObserveLatency(name, d)
		return
	}
	r.getOrCreateLabelledHist(name, ls).h.observe(d)
}

// Compile-time proof that the registry is a labelled backend.
var _ metrics.LabelledBackend = (*Registry)(nil)
