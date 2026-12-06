package txn

// pool_counters_test.go — rmp #3183: every named sync.Pool in this package emits
// its <area>.pool.<name>.get / .put / .new utilisation counters. Each test
// empties the pools with two collections, so the first acquire must miss and
// count a .new, then runs one acquire/release cycle against a recording
// backend. Not parallel: the metrics backend is process-wide.
//
// Layer: short.

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// poolCounterBackend records counter increments by name.
type poolCounterBackend struct {
	mu sync.Mutex
	n  map[string]uint64
}

func (p *poolCounterBackend) IncCounter(name string, delta uint64) {
	p.mu.Lock()
	p.n[name] += delta
	p.mu.Unlock()
}
func (*poolCounterBackend) ObserveLatency(string, time.Duration) {}
func (*poolCounterBackend) SetGauge(string, float64)             {}

// recordPoolCounters empties every sync.Pool, installs a recording backend for
// the duration of fn, and fails t unless each pool in pools emitted at least one
// get, put and new.
func recordPoolCounters(t *testing.T, pools []string, fn func()) {
	t.Helper()
	runtime.GC()
	runtime.GC()
	b := &poolCounterBackend{n: map[string]uint64{}}
	metrics.SetBackend(b)
	defer metrics.SetBackend(nil)
	fn()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, p := range pools {
		for _, ev := range []string{"get", "put", "new"} {
			if b.n[p+"."+ev] == 0 {
				t.Errorf("%s.%s was not emitted", p, ev)
			}
		}
	}
}

func TestPoolCounters_Emitted(t *testing.T) {
	dir := t.TempDir()
	w, err := wal.Open(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close(); _ = os.RemoveAll(dir) })
	s := NewStoreWithCodec(lpg.New[string, int64](adjlist.Config{}), w, NewStringCodec())
	recordPoolCounters(t, []string{
		"store.pool.apply_slot",
		"store.pool.encode_scratch",
		"store.pool.annex_id",
		"store.pool.op_frames",
	}, func() {
		// A commit creating a node draws the encode scratch, the op frames and
		// the created-id annex buffer; the apply-gate slot is drawn only by a
		// committer that parks, so it is cycled directly.
		tx := s.Begin()
		if err := tx.SetNodeLabel("n", "Person"); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		releaseApplySlot(acquireApplySlot())
	})
}
