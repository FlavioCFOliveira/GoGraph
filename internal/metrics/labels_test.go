package metrics

import (
	"sync"
	"testing"
	"time"
)

func TestNewLabels_CanonicalOrderAndKey(t *testing.T) {
	t.Parallel()
	a := NewLabels(Label{"b", "2"}, Label{"a", "1"})
	b := NewLabels(Label{"a", "1"}, Label{"b", "2"})
	if a.Key() != b.Key() {
		t.Errorf("equal sets have different keys: %q vs %q", a.Key(), b.Key())
	}
	if a.Len() != 2 || a.At(0).Name != "a" || a.At(1).Name != "b" {
		t.Errorf("labels not sorted by name: %v", a)
	}
	if got := a.String(); got != `{a="1",b="2"}` {
		t.Errorf("String = %s", got)
	}
	// Last occurrence of a repeated name wins.
	if d := NewLabels(Label{"a", "x"}, Label{"a", "y"}); d.Len() != 1 || d.At(0).Value != "y" {
		t.Errorf("duplicate name: %v, want {a=\"y\"}", d)
	}
	// Length prefixing keeps content-ambiguous sets apart.
	if NewLabels(Label{"a", "b1:c"}).Key() == NewLabels(Label{"a", "b"}, Label{"c", ""}).Key() {
		t.Error("distinct sets share a key")
	}
	var zero Labels
	if zero.Len() != 0 || zero.Key() != "" || NewLabels().Key() != "" || zero.String() != "{}" {
		t.Error("the empty set is not the zero Labels")
	}
}

// labelledRecorder is a LabelledBackend recording series by name+labels.
type labelledRecorder struct {
	recordingBackend
	mu      sync.Mutex
	series  map[string]uint64
	gauges  map[string]float64
	latency map[string]int
}

func (r *labelledRecorder) IncCounterLabelled(n string, ls Labels, d uint64) {
	r.mu.Lock()
	r.series[n+ls.String()] += d
	r.mu.Unlock()
}
func (r *labelledRecorder) ObserveLatencyLabelled(n string, ls Labels, _ time.Duration) {
	r.mu.Lock()
	r.latency[n+ls.String()]++
	r.mu.Unlock()
}
func (r *labelledRecorder) SetGaugeLabelled(n string, ls Labels, v float64) {
	r.mu.Lock()
	r.gauges[n+ls.String()] = v
	r.mu.Unlock()
}

// TestLabelledDispatch is serial: it swaps the global backend.
func TestLabelledDispatch(t *testing.T) {
	defer SetBackend(nil)
	ls := NewLabels(Label{"api", "run"})

	// A labelled backend receives the labelled series.
	lr := &labelledRecorder{recordingBackend: *newRecording(), series: map[string]uint64{}, gauges: map[string]float64{}, latency: map[string]int{}}
	SetBackend(lr)
	IncCounterLabelled("q", ls, 2)
	SetGaugeLabelled("g", ls, 4)
	TimeLabelled("lat", ls).Stop()
	if lr.series[`q{api="run"}`] != 2 || lr.gauges[`g{api="run"}`] != 4 || lr.latency[`lat{api="run"}`] != 1 {
		t.Errorf("labelled backend missed a series: %v %v %v", lr.series, lr.gauges, lr.latency)
	}
	if lr.count["q"] != 0 {
		t.Error("labelled emission also reached the unlabelled method")
	}

	// A plain backend receives the same emissions under the bare name.
	r := newRecording()
	SetBackend(r)
	IncCounterLabelled("q", ls, 2)
	IncCounterLabelled("q", NewLabels(Label{"api", "tx"}), 3)
	TimeLabelled("lat", ls).Stop()
	if r.count["q"] != 5 {
		t.Errorf("plain backend counter = %d, want 5 (aggregated across label values)", r.count["q"])
	}
	if len(r.latency["lat"]) != 1 {
		t.Errorf("plain backend latency samples = %d, want 1", len(r.latency["lat"]))
	}
}

// TestLabelledEmissionAllocatesNothing pins the no-op-backend cost claim.
func TestLabelledEmissionAllocatesNothing(t *testing.T) {
	defer SetBackend(nil)
	SetBackend(nil)
	ls := NewLabels(Label{"api", "run"})
	if n := testing.AllocsPerRun(100, func() {
		IncCounterLabelled("q", ls, 1)
		ObserveLatencyLabelled("q", ls, time.Millisecond)
		SetGaugeLabelled("q", ls, 1)
		TimeLabelled("q", ls).Stop()
	}); n != 0 {
		t.Errorf("labelled emission on the no-op backend allocates %.1f times, want 0", n)
	}
}
