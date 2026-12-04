package server

import (
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

type quotaGaugeSink struct {
	mu sync.Mutex
	g  map[string]float64
}

func (s *quotaGaugeSink) IncCounter(string, uint64)            {}
func (s *quotaGaugeSink) ObserveLatency(string, time.Duration) {}
func (s *quotaGaugeSink) SetGauge(n string, v float64) {
	s.mu.Lock()
	s.g[n] = v
	s.mu.Unlock()
}

func (s *quotaGaugeSink) read(n string) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.g[n]
}

// TestTxQuotaGauges pins the quota's utilisation gauges (rmp #2201) across
// acquires, a refusal, releases and an idempotent over-release. Serial: it
// swaps the global metrics backend.
func TestTxQuotaGauges(t *testing.T) {
	s := &quotaGaugeSink{g: map[string]float64{}}
	metrics.SetBackend(s)
	defer metrics.SetBackend(nil)

	q := newTxQuota(2)
	steps := []struct {
		op                string
		principal         string
		inUse, principals float64
	}{
		{"acquire", "alice", 1, 1},
		{"acquire", "alice", 2, 1},
		{"acquire", "alice", 2, 1}, // refused: nothing changes
		{"acquire", "bob", 3, 2},
		{"release", "alice", 2, 2},
		{"release", "alice", 1, 1},
		{"release", "alice", 1, 1}, // idempotent: alice holds nothing
		{"release", "bob", 0, 0},
	}
	for i, st := range steps {
		if st.op == "acquire" {
			_ = q.acquire(st.principal)
		} else {
			q.release(st.principal)
		}
		if got := s.read(metricTxQuotaInUse); got != st.inUse {
			t.Errorf("step %d (%s %s): in_use = %v, want %v", i, st.op, st.principal, got, st.inUse)
		}
		if got := s.read(metricTxQuotaPrincipals); got != st.principals {
			t.Errorf("step %d (%s %s): principals = %v, want %v", i, st.op, st.principal, got, st.principals)
		}
	}
	if got := s.read(metricTxQuotaLimit); got != 2 {
		t.Errorf("limit = %v, want 2", got)
	}
}
