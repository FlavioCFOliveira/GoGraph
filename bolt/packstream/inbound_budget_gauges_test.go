package packstream

import (
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

type budgetGaugeSink struct {
	mu sync.Mutex
	g  map[string]float64
}

func (s *budgetGaugeSink) IncCounter(string, uint64)            {}
func (s *budgetGaugeSink) ObserveLatency(string, time.Duration) {}
func (s *budgetGaugeSink) SetGauge(n string, v float64) {
	s.mu.Lock()
	s.g[n] = v
	s.mu.Unlock()
}

// TestInboundBudgetGauges pins the in_use and capacity gauges (rmp #2201) and
// that a disabled budget publishes nothing. Serial: it swaps the global backend.
func TestInboundBudgetGauges(t *testing.T) {
	s := &budgetGaugeSink{g: map[string]float64{}}
	metrics.SetBackend(s)
	defer metrics.SetBackend(nil)

	off := NewInboundBudget(0)
	off.TryReserve(10)
	off.Release(10)
	if len(s.g) != 0 {
		t.Fatalf("a disabled budget published gauges: %v", s.g)
	}

	b := NewInboundBudget(100)
	read := func(n string) float64 { s.mu.Lock(); defer s.mu.Unlock(); return s.g[n] }
	b.TryReserve(30)
	b.TryReserve(50)
	if got := read(metricInboundInUse); got != 80 {
		t.Errorf("in_use = %v after reserving 80, want 80", got)
	}
	if b.TryReserve(30) {
		t.Fatal("over-budget reservation succeeded")
	}
	if got := read(metricInboundInUse); got != 80 {
		t.Errorf("in_use = %v after a refused reservation, want 80", got)
	}
	b.Release(50)
	if got := read(metricInboundInUse); got != 30 {
		t.Errorf("in_use = %v after releasing 50, want 30", got)
	}
	if got := read(metricInboundCapacity); got != 100 {
		t.Errorf("capacity = %v, want 100", got)
	}
}
