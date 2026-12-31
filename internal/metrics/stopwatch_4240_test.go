package metrics

import (
	"testing"
	"time"
)

// TestStopwatchReadsNoClockWithoutABackend: a stopwatch started without a backend has not read the
// clock, reports nothing to a backend that is installed before it stops, and allocates nothing. One
// started with a backend reports once. Not parallel: the backend is global.
func TestStopwatchReadsNoClockWithoutABackend(t *testing.T) {
	SetBackend(nil)
	defer SetBackend(nil)
	labels := NewLabels(Label{Name: "kind", Value: "x"})
	plain, labelled := Time("before"), TimeLabelled("before.labelled", labels)
	if !plain.start.IsZero() || !labelled.start.IsZero() {
		t.Fatal("a stopwatch read the clock although no backend is installed")
	}
	if n := testing.AllocsPerRun(100, func() {
		Time("idle").Stop()
		TimeLabelled("idle", labels).Stop()
	}); n != 0 {
		t.Errorf("a stopwatch without a backend makes %v allocations, want 0", n)
	}

	r := newRecording()
	SetBackend(r)
	plain.Stop()
	labelled.Stop()
	Time("after").Stop()
	TimeLabelled("after.labelled", labels).Stop()
	SetBackend(nil)

	r.mu.Lock()
	defer r.mu.Unlock()
	for name, want := range map[string]int{"before": 0, "before.labelled": 0, "after": 1, "after.labelled": 1} {
		got := r.latency[name]
		if len(got) != want {
			t.Errorf("%s: observations %v, want %d", name, got, want)
		}
		for _, d := range got {
			if d < 0 || d > time.Minute {
				t.Errorf("%s: a duration of %v", name, d)
			}
		}
	}
}
