package wal

import (
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// append_counters_d658_test.go — sprint 382 D658: the paged append path,
// which runs under the callers' page latches, calls no metrics backend. Its
// counters are reported later by Writer.PublishAppendCounters.

// d658Backend records counters; while armed it panics on a call made from
// inside Writer.AppendRecordFPIWith (the page-logging path).
type d658Backend struct {
	mu     sync.Mutex
	armed  bool
	counts map[string]uint64
}

func (b *d658Backend) IncCounter(name string, delta uint64) {
	b.mu.Lock()
	armed := b.armed
	b.counts[name] += delta
	b.mu.Unlock()
	if !armed {
		return
	}
	buf := make([]byte, 64<<10)
	if strings.Contains(string(buf[:runtime.Stack(buf, false)]), ").AppendRecordFPIWith(") {
		panic("metrics backend called on the WAL append path: " + name)
	}
}

func (*d658Backend) ObserveLatency(string, time.Duration) {}
func (*d658Backend) SetGauge(string, float64)             {}

func (b *d658Backend) count(name string) uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.counts[name]
}

// TestD658AppendPathCallsNoMetricsBackend drives the append-path events
// through AppendRecordFPIWith — a re-assembly after a checkpoint moved the FPI
// horizon, two direct frames, and the segment rollover the second one makes —
// under a backend that panics if called there, then checks that
// PublishAppendCounters reports them. Not parallel: it installs the
// process-wide metrics backend.
func TestD658AppendPathCallsNoMetricsBackend(t *testing.T) {
	b := &d658Backend{counts: map[string]uint64{}, armed: true}
	metrics.SetBackend(b)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	w := v5Open(t, v5Path(t), Options{SegmentSize: MinSegmentSize})

	appendRecovering := func(build func(int64) ([]byte, error)) (r any) {
		defer func() { r = recover() }()
		if _, err := w.AppendRecordFPIWith(nil, build); err != nil {
			t.Fatalf("AppendRecordFPIWith: %v", err)
		}
		return nil
	}
	// A checkpoint begins between the record's assembly and its reservation;
	// a first record moves the insert position, so the checkpoint moves the
	// FPI horizon.
	small := v5SysRecord(t, 1, 64)
	if r := appendRecovering(func(int64) ([]byte, error) { return small, nil }); r != nil {
		t.Fatalf("first record: %v", r)
	}
	moved := false
	if r := appendRecovering(func(int64) ([]byte, error) {
		if !moved {
			moved = true
			done := make(chan error, 1)
			go func() { _, err := w.BeginCheckpoint(); done <- err }()
			if err := <-done; err != nil {
				return nil, err
			}
		}
		return small, nil
	}); r != nil {
		t.Fatalf("re-assembly: %v", r)
	}
	// Frames past half of the buffer are written directly; the second one
	// starts past the 1 MiB segment target and rolls the log over.
	big := v5SysRecord(t, 2, int(MinBufferBytes/2)+1024)
	for i := range 2 {
		if r := appendRecovering(func(int64) ([]byte, error) { return big, nil }); r != nil {
			t.Fatalf("direct frame %d: %v", i, r)
		}
	}
	b.mu.Lock()
	b.armed = false
	b.mu.Unlock()
	w.PublishAppendCounters()
	for name, want := range map[string]uint64{
		"store.wal.AppendRecordFPI.reassembled": 1,
		"store.wal.paged.directFrames":          2,
		"store.wal.segment.rollover":            1,
	} {
		if got := b.count(name); got < want {
			t.Errorf("%s = %d after PublishAppendCounters, want at least %d", name, got, want)
		}
	}
}
