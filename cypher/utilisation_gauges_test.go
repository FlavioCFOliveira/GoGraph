package cypher

// utilisation_gauges_test.go — the plan-cache and CSR-pair-cache utilisation
// gauges (rmp #2201). The metrics backend is global: no t.Parallel.

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// gaugeSink records the last value of every gauge.
type gaugeSink struct {
	mu sync.Mutex
	g  map[string]float64
}

func (s *gaugeSink) IncCounter(string, uint64)            {}
func (s *gaugeSink) ObserveLatency(string, time.Duration) {}
func (s *gaugeSink) SetGauge(n string, v float64) {
	s.mu.Lock()
	s.g[n] = v
	s.mu.Unlock()
}

func (s *gaugeSink) get(t *testing.T, n string) float64 {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.g[n]
	if !ok {
		t.Fatalf("gauge %s was never published", n)
	}
	return v
}

func installGaugeSink(t *testing.T) *gaugeSink {
	t.Helper()
	s := &gaugeSink{g: map[string]float64{}}
	metrics.SetBackend(s)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	return s
}

func TestPlanCacheGauges(t *testing.T) {
	s := installGaugeSink(t)
	c := newPlanCacheWithShards(4, 1)
	for i := 0; i < 3; i++ {
		c.loadOrStore(fmt.Sprintf("q%d", i), &planCacheEntry{})
	}
	if got := s.get(t, "cypher.plan_cache.size"); got != 3 {
		t.Errorf("size = %v after 3 installs, want 3", got)
	}
	if got := s.get(t, "cypher.plan_cache.capacity"); got != 4 {
		t.Errorf("capacity = %v, want 4", got)
	}
	// A hit changes nothing and publishes nothing new; overflow evicts one for
	// one, so the size is pinned at the bound.
	c.get("q0")
	for i := 3; i < 7; i++ {
		c.loadOrStore(fmt.Sprintf("q%d", i), &planCacheEntry{})
	}
	if got, want := s.get(t, "cypher.plan_cache.size"), float64(c.Len()); got != 4 || got != want {
		t.Errorf("size = %v after overflow, want 4 (Len %v)", got, want)
	}
	c.clear()
	if got := s.get(t, "cypher.plan_cache.size"); got != 0 {
		t.Errorf("size = %v after clear, want 0", got)
	}
	c.loadOrStore("again", &planCacheEntry{})
	if got := s.get(t, "cypher.plan_cache.size"); got != 1 {
		t.Errorf("size = %v after one install following clear, want 1", got)
	}
}

func TestCSRPairCacheGauges(t *testing.T) {
	g := buildPSTestGraph(t, 5)
	for i := 0; i+1 < 5; i++ {
		if err := g.AddEdge(fmt.Sprintf("n%d", i), fmt.Sprintf("n%d", i+1), 1); err != nil {
			t.Fatal(err)
		}
	}
	fwd := csr.BuildFromAdjList(g.AdjList())
	s := installGaugeSink(t)
	c := newCSRPairCache()
	c.put(csrPairKey{epoch: 1}, fwd, fwd)
	want := 2 * 8 * float64(len(fwd.VerticesSlice())+len(fwd.EdgesSlice())+len(fwd.WeightsSlice()))
	if got := s.get(t, "cypher.csr_pair_cache.bytes"); got != want || want == 0 {
		t.Errorf("bytes = %v, want %v", got, want)
	}
	if s.get(t, "cypher.csr_pair_cache.entries") != 1 || s.get(t, "cypher.csr_pair_cache.capacity") != 1 {
		t.Error("entries/capacity gauges are not 1/1 after a put")
	}
}
