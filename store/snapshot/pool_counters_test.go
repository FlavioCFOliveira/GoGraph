package snapshot

// pool_counters_test.go — rmp #3183: every named sync.Pool in this package emits
// its <area>.pool.<name>.get / .put / .new utilisation counters. Each test
// empties the pools with two collections, so the first acquire must miss and
// count a .new, then runs one acquire/release cycle against a recording
// backend. Not parallel: the metrics backend is process-wide.
//
// Layer: short.

import (
	"bytes"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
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
	recordPoolCounters(t, []string{
		"store.pool.edge_handles_encoders",
		"store.pool.edge_handles_decoders",
	}, func() {
		payload := []byte("edge handles pool counter payload")
		var buf bytes.Buffer
		enc, err := getEdgeHandlesEncoder(&buf, int64(len(payload)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := enc.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := enc.Close(); err != nil {
			t.Fatal(err)
		}
		putEdgeHandlesEncoder(enc)
		d, err := getEdgeHandlesDecoder(&buf, uint64(len(payload)))
		if err != nil {
			t.Fatal(err)
		}
		putEdgeHandlesDecoder(d)
	})
}
