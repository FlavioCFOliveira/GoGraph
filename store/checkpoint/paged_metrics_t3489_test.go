package checkpoint_test

import (
	"bytes"
	"context"
	"errors"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
)

// Sprint 382 task 3489 ("Test goroutine leaks and metrics"), proving tasks
// 3446 (fuzzy checkpoint) and 3472 (storage metrics): the paged checkpointer's
// four metrics move under the checkpoints that must move them, and its
// labelled goroutine exits on cancellation of Start's context as on Stop.

// t3489Backend records counter totals, the last gauge values and the number
// of latency observations per name.
type t3489Backend struct {
	mu        sync.Mutex
	counters  map[string]uint64
	gauges    map[string]float64
	latencies map[string]int
}

func newT3489Backend() *t3489Backend {
	return &t3489Backend{counters: map[string]uint64{}, gauges: map[string]float64{}, latencies: map[string]int{}}
}

func (b *t3489Backend) IncCounter(name string, d uint64) {
	b.mu.Lock()
	b.counters[name] += d
	b.mu.Unlock()
}

func (b *t3489Backend) SetGauge(name string, v float64) {
	b.mu.Lock()
	b.gauges[name] = v
	b.mu.Unlock()
}

func (b *t3489Backend) ObserveLatency(name string, _ time.Duration) {
	b.mu.Lock()
	b.latencies[name]++
	b.mu.Unlock()
}

func (b *t3489Backend) snapshot() (c map[string]uint64, g map[string]float64, l map[string]int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	c, g, l = make(map[string]uint64, len(b.counters)), make(map[string]float64, len(b.gauges)), make(map[string]int, len(b.latencies))
	for k, v := range b.counters {
		c[k] = v
	}
	for k, v := range b.gauges {
		g[k] = v
	}
	for k, v := range b.latencies {
		l[k] = v
	}
	return c, g, l
}

// Metric names of store/checkpoint/paged.go (its constants are unexported).
const (
	t3489MetricPaged        = "store.checkpoint.paged"
	t3489MetricErrors       = "store.checkpoint.paged.errors"
	t3489MetricPagesFlushed = "store.checkpoint.paged.pages_flushed"
	t3489MetricRedoDistance = "store.checkpoint.paged.redo_distance_bytes"
)

// TestT3489PagedCheckpointMetrics: a checkpoint over dirty pages observes its
// duration, counts exactly the pages it flushed and publishes the redo
// distance at completion; a checkpoint whose data-file fsync fails observes
// its duration and counts one failure, and moves neither the redo distance
// nor anything else.
func TestT3489PagedCheckpointMetrics(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name     string
		failSync bool
	}{
		{"success", false},
		{"fsync failure", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStore(t)
			commitNodes(t, s.g, 20, 2000)
			cp := ownCheckpointer(t, s, &checkpoint.PagedConfig{})
			rb := newT3489Backend()
			metrics.SetBackend(rb)
			t.Cleanup(func() { metrics.SetBackend(nil) })
			errFsync := errors.New("t3489: injected fsync failure")
			if tc.failSync {
				s.fs.set(&ioHooks{onSync: func(string) error { return errFsync }})
			}
			err := cp.RunOnce(ctx)
			s.fs.set(nil)
			metrics.SetBackend(nil)
			c, g, l := rb.snapshot()
			st := cp.Stats()
			if l[t3489MetricPaged] != 1 {
				t.Errorf("%s observed %d times, want 1", t3489MetricPaged, l[t3489MetricPaged])
			}
			if tc.failSync {
				if !errors.Is(err, errFsync) {
					t.Fatalf("RunOnce = %v, want the fsync error", err)
				}
				if c[t3489MetricErrors] != 1 {
					t.Errorf("%s = %d, want 1", t3489MetricErrors, c[t3489MetricErrors])
				}
				if _, ok := g[t3489MetricRedoDistance]; ok {
					t.Errorf("a failed checkpoint published the redo distance %v", g[t3489MetricRedoDistance])
				}
				if c[t3489MetricPagesFlushed] != st.LastPagesFlushed {
					t.Errorf("%s = %d, Stats.LastPagesFlushed %d", t3489MetricPagesFlushed, c[t3489MetricPagesFlushed], st.LastPagesFlushed)
				}
				s.close(t, true)
				return
			}
			if err != nil {
				t.Fatalf("RunOnce: %v", err)
			}
			if c[t3489MetricErrors] != 0 {
				t.Errorf("%s = %d after a successful checkpoint", t3489MetricErrors, c[t3489MetricErrors])
			}
			if st.LastPagesFlushed == 0 || c[t3489MetricPagesFlushed] != st.LastPagesFlushed {
				t.Errorf("%s = %d, Stats.LastPagesFlushed %d (want equal, non-zero)", t3489MetricPagesFlushed, c[t3489MetricPagesFlushed], st.LastPagesFlushed)
			}
			v, ok := g[t3489MetricRedoDistance]
			if bound := float64(uint64(s.c.WAL.InsertPos()) - st.RedoLSN); !ok || v <= 0 || v > bound {
				t.Errorf("%s = %v (published %v), want (0, %v]", t3489MetricRedoDistance, v, ok, bound)
			}
		})
	}
}

// TestT3489PagedGoroutineExitsOnCancel: the checkpointer's goroutine carries
// its pprof label while it runs and exits when Start's context is cancelled,
// without Stop or Close; a restart after Stop is equally cancellable.
func TestT3489PagedGoroutineExitsOnCancel(t *testing.T) {
	s := newStore(t)
	cp := ownCheckpointer(t, s, &checkpoint.PagedConfig{Label: "t3489"})
	before := goleak.IgnoreCurrent() // the store's own goroutines
	for round := range 2 {
		ctx, cancel := context.WithCancel(context.Background())
		if err := cp.Start(ctx); err != nil {
			cancel()
			t.Fatalf("round %d: Start: %v", round, err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for t3489CheckpointGoroutines(t) != 1 {
			if time.Now().After(deadline) {
				cancel()
				t.Fatalf("round %d: %d goroutines labelled checkpoint-paged/t3489, want 1", round, t3489CheckpointGoroutines(t))
			}
			time.Sleep(time.Millisecond)
		}
		cancel()
		if err := goleak.Find(before); err != nil {
			t.Fatalf("round %d: goroutine left after its context was cancelled: %v", round, err)
		}
		cp.Stop() // reset the started state for the next round; nothing to wait for
	}
}

// t3489CheckpointGoroutines counts the goroutines labelled as the t3489
// checkpointer in a debug=1 goroutine profile.
func t3489CheckpointGoroutines(t *testing.T) int {
	t.Helper()
	var buf bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&buf, 1); err != nil {
		t.Fatal(err)
	}
	n, count := 0, 0
	for line := range strings.Lines(buf.String()) {
		if head, _, ok := strings.Cut(line, " @ "); ok {
			count = 0
			for _, c := range head {
				count = count*10 + int(c-'0')
			}
			continue
		}
		if strings.HasPrefix(line, "# labels: ") && strings.Contains(line, `"goroutine":"checkpoint-paged"`) && strings.Contains(line, `"store":"t3489"`) {
			n += count
		}
	}
	return n
}
