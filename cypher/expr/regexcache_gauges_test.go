package expr

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

type regexGaugeSink struct {
	mu sync.Mutex
	g  map[string]float64
}

func (s *regexGaugeSink) IncCounter(string, uint64)            {}
func (s *regexGaugeSink) ObserveLatency(string, time.Duration) {}
func (s *regexGaugeSink) SetGauge(n string, v float64) {
	s.mu.Lock()
	s.g[n] = v
	s.mu.Unlock()
}

// TestRegexCacheGauges pins the size and capacity gauges (rmp #2201): size
// follows the stored patterns up to the bound and stays there under eviction.
// Serial: it swaps the global metrics backend.
func TestRegexCacheGauges(t *testing.T) {
	s := &regexGaugeSink{g: map[string]float64{}}
	metrics.SetBackend(s)
	defer metrics.SetBackend(nil)

	c := newRegexCache(2)
	_, _ = c.compile("a")
	s.mu.Lock()
	size, capacity := s.g[metricRegexCacheSize], s.g[metricRegexCacheCapacity]
	s.mu.Unlock()
	if size != 1 || capacity != 2 {
		t.Fatalf("after one pattern: size=%v capacity=%v, want 1 and 2", size, capacity)
	}
	for i := 0; i < 4; i++ {
		_, _ = c.compile(fmt.Sprintf("p%d", i))
	}
	s.mu.Lock()
	size = s.g[metricRegexCacheSize]
	s.mu.Unlock()
	if size != 2 {
		t.Fatalf("after overflow: size=%v, want the bound 2", size)
	}
}
