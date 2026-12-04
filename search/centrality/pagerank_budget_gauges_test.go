package centrality

import (
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

type prGaugeSink struct {
	mu sync.Mutex
	g  map[string]float64
}

func (s *prGaugeSink) IncCounter(string, uint64)            {}
func (s *prGaugeSink) ObserveLatency(string, time.Duration) {}
func (s *prGaugeSink) SetGauge(n string, v float64) {
	s.mu.Lock()
	s.g[n] = v
	s.mu.Unlock()
}

// TestPageRankBudgetGauges pins the in_use and capacity gauges (rmp #2201).
// Serial: it swaps the global metrics backend.
func TestPageRankBudgetGauges(t *testing.T) {
	s := &prGaugeSink{g: map[string]float64{}}
	metrics.SetBackend(s)
	defer metrics.SetBackend(nil)
	read := func(n string) float64 { s.mu.Lock(); defer s.mu.Unlock(); return s.g[n] }

	b, err := NewPageRankBudget(4)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.acquire(3); got != 3 {
		t.Fatalf("acquire(3) = %d", got)
	}
	if got := read(metricPageRankBudgetInUse); got != 3 {
		t.Errorf("in_use = %v, want 3", got)
	}
	if got := b.acquire(3); got != 1 {
		t.Fatalf("acquire(3) on 1 free = %d, want 1", got)
	}
	if got := read(metricPageRankBudgetInUse); got != 4 {
		t.Errorf("in_use = %v at the bound, want 4", got)
	}
	b.release(4)
	if got := read(metricPageRankBudgetInUse); got != 0 {
		t.Errorf("in_use = %v after release, want 0", got)
	}
	if got := read(metricPageRankBudgetCapacity); got != 4 {
		t.Errorf("capacity = %v, want 4", got)
	}
}
