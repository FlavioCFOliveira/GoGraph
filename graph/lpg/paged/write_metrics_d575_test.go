package paged_test

// write_metrics_d575_test.go — regression test of sprint decision D575 item 4:
// the paged engine exports its write-transaction outcomes (commits, aborts,
// conflicts) through the store's metrics publisher under the in-memory
// engine's lpg.mvcc.* gauge names. Before D575 the counters were readable only
// through Graph.WriteCounts and no series was published.

import (
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// gaugeBackend records the last value of every gauge.
type gaugeBackend struct {
	mu     sync.Mutex
	gauges map[string]float64
}

func (b *gaugeBackend) IncCounter(string, uint64)            {}
func (b *gaugeBackend) ObserveLatency(string, time.Duration) {}
func (b *gaugeBackend) SetGauge(name string, v float64) {
	b.mu.Lock()
	b.gauges[name] = v
	b.mu.Unlock()
}

func TestD575PagedWriteCountsPublished(t *testing.T) {
	be := &gaugeBackend{gauges: map[string]float64{}}
	metrics.SetBackend(be)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	g := openKeyed(t)
	const commits = 3
	for i := range commits {
		if err := g.Update(t.Context(), func(tx *paged.Tx[string, int64]) error {
			id, _, err := tx.MergeNode(t.Context(), "n")
			if err != nil {
				return err
			}
			return tx.SetNodeProperty(t.Context(), id, "i", lpg.Int64Value(int64(i)))
		}); err != nil {
			t.Fatalf("Update %d: %v", i, err)
		}
	}
	g.Components().Publisher.PublishNow()
	want := g.WriteCounts()
	if want.Commits < commits {
		t.Fatalf("WriteCounts.Commits = %d, want >= %d", want.Commits, commits)
	}
	be.mu.Lock()
	defer be.mu.Unlock()
	for name, v := range map[string]float64{
		"lpg.mvcc.commits":         float64(want.Commits),
		"lpg.mvcc.aborts":          float64(want.Aborts),
		"lpg.mvcc.conflicts.total": float64(want.Conflicts),
		"lpg.mvcc.writers.active":  float64(want.Writers),
	} {
		got, ok := be.gauges[name]
		if !ok || got != v {
			t.Errorf("gauge %s = %v (published %t), want %v", name, got, ok, v)
		}
	}
}
