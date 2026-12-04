package checkpoint

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

type triggerGaugeSink struct {
	mu   sync.Mutex
	last map[string]float64
	max  map[string]float64
}

func (s *triggerGaugeSink) IncCounter(string, uint64)            {}
func (s *triggerGaugeSink) ObserveLatency(string, time.Duration) {}
func (s *triggerGaugeSink) SetGauge(n string, v float64) {
	s.mu.Lock()
	s.last[n] = v
	if v > s.max[n] {
		s.max[n] = v
	}
	s.mu.Unlock()
}

func (s *triggerGaugeSink) peak(n string) float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.max[n]
}

// TestTriggerQueueGauges pins the trigger queue's utilisation gauges (rmp #2201).
// The checkpointer is never started, so nothing drains the queue: three
// submissions must drive the published depth to exactly 3 against a capacity
// of 4. Serial: it swaps the global metrics backend.
func TestTriggerQueueGauges(t *testing.T) {
	s := &triggerGaugeSink{last: map[string]float64{}, max: map[string]float64{}}
	metrics.SetBackend(s)
	defer metrics.SetBackend(nil)

	dir := t.TempDir()
	w, err := wal.Open(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	var mu sync.Mutex
	cp := New(Config{Dir: dir}, lpg.New[string, int64](adjlist.Config{}), w, &mu)

	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = cp.TriggerCtx(ctx) // returns on cancel: nothing ever answers
		}()
	}
	deadline := time.Now().Add(5 * time.Second)
	for s.peak(metricTriggerQueueDepth) < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	wg.Wait()

	if got := s.peak(metricTriggerQueueDepth); got != 3 {
		t.Errorf("depth peaked at %v with three undrained submissions, want 3", got)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if got := s.last[metricTriggerQueueCapacity]; got != 4 {
		t.Errorf("capacity = %v, want 4", got)
	}
}
