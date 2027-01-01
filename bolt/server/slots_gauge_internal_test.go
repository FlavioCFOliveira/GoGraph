package server

import (
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// lateGauge is a backend in whose first gauge another connection ends and publishes.
type lateGauge struct {
	sem  chan struct{}
	last float64
	done bool
}

func (*lateGauge) IncCounter(string, uint64)            {}
func (*lateGauge) ObserveLatency(string, time.Duration) {}

func (g *lateGauge) SetGauge(name string, v float64) {
	if name != metricSlotsInUse {
		return
	}
	if !g.done {
		g.done = true
		<-g.sem
		noteSlots(g.sem)
	}
	g.last = v
}

// TestSlotsGaugeHoldsTheLastOccupancy: of two connections that end together, the one that
// looked at the slots first may publish last. The gauge must not keep its old number, which no
// later event would correct on a quiet server.
func TestSlotsGaugeHoldsTheLastOccupancy(t *testing.T) {
	testfw.Begin(t)
	g := &lateGauge{sem: make(chan struct{}, 2)}
	g.sem <- struct{}{}
	metrics.SetBackend(g)
	defer metrics.SetBackend(nil)
	noteSlots(g.sem)
	if g.last != 0 {
		t.Errorf("the gauge says %v slots, want 0", g.last)
	}
}
