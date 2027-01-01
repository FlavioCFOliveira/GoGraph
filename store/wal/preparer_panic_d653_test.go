package wal

import (
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// preparerPanicBackend panics, or ends the goroutine, once, while armed, on store.wal.segment.created
// reported from the segment preparer goroutine, and records every counter.
type preparerPanicBackend struct {
	armed, fired atomic.Bool
	exit         bool // runtime.Goexit instead of a panic
	mu           sync.Mutex
	counts       map[string]uint64
}

func (b *preparerPanicBackend) IncCounter(name string, delta uint64) {
	b.mu.Lock()
	b.counts[name] += delta
	b.mu.Unlock()
	if !b.armed.Load() || name != "store.wal.segment.created" {
		return
	}
	buf := make([]byte, 64<<10)
	if strings.Contains(string(buf[:runtime.Stack(buf, false)]), "startPreparer") && b.fired.CompareAndSwap(false, true) {
		if b.exit {
			runtime.Goexit()
		}
		panic("injected preparer panic (D653)")
	}
}
func (*preparerPanicBackend) ObserveLatency(string, time.Duration) {}
func (*preparerPanicBackend) SetGauge(string, float64)             {}

// TestPreparerPanicIsContained: a panic raised by the metrics backend on the
// WAL's segment-preparer goroutine (a goroutine the library owns),
// or its end by runtime.Goexit (rmp #4150), is contained — logged and counted — instead of crashing the process; the
// rollovers that follow create their segments synchronously and every commit
// succeeds. Not parallel: it installs the process-wide metrics backend.
func TestPreparerPanicIsContained(t *testing.T) {
	t.Run("panic", func(t *testing.T) { preparerEnds(t, false) })
	t.Run("Goexit", func(t *testing.T) { preparerEnds(t, true) })
}

func preparerEnds(t *testing.T, exit bool) {
	b := &preparerPanicBackend{exit: exit, counts: map[string]uint64{}}
	b.armed.Store(true)
	metrics.SetBackend(b)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	w, err := OpenWithOptions(filepath.Join(t.TempDir(), "wal"), Options{SegmentSize: MinSegmentSize})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := w.Close(); err != nil && !errors.Is(err, ErrWriterClosed) {
			t.Errorf("wal.Close: %v", err)
		}
	})
	// 48 commits of 64 KiB: three 1 MiB segments, so the preparer runs and
	// the later rollovers find no spare.
	for i := range 48 {
		if err := commitOne(w, faultPayload(i, 64<<10)); err != nil {
			t.Fatalf("commit %d: %v", i, err)
		}
	}
	w.prepWG.Wait()
	if !b.fired.Load() {
		t.Fatal("the injected panic never fired on the segment preparer")
	}
	b.mu.Lock()
	panics := b.counts["store.wal.segment.preparer.panics"]
	b.mu.Unlock()
	if panics != 1 {
		t.Fatalf("store.wal.segment.preparer.panics = %d, want 1", panics)
	}
}
