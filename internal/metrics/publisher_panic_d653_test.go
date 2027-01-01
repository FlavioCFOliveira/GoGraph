package metrics

import (
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
)

// publisherPanicBackend panics, or ends the goroutine, on every IncCounter of name while armed and
// counts every call it receives.
type publisherPanicBackend struct {
	name  string
	armed atomic.Bool
	exit  bool // runtime.Goexit instead of a panic, and in the report of it too
	calls atomic.Int64
}

func (b *publisherPanicBackend) IncCounter(name string, _ uint64) {
	b.calls.Add(1)
	if b.exit && b.armed.Load() && (name == b.name || name == "metrics.publisher.panics") {
		runtime.Goexit()
	}
	if b.armed.Load() && name == b.name {
		panic("injected backend panic (D653): " + name)
	}
}
func (*publisherPanicBackend) ObserveLatency(string, time.Duration) {}
func (*publisherPanicBackend) SetGauge(string, float64)             {}

// TestPublisherContainsABackendPanic: a metrics backend that panics during a
// publication on the publisher's goroutine does not crash the process. The
// publisher records the panic in Err, its goroutine exits, no later
// publication runs, and Close returns without re-entering the backend. Not
// parallel: it installs the process-wide metrics backend. The same holds for a backend that ends the
// goroutine with runtime.Goexit (rmp #4150).
func TestPublisherContainsABackendPanic(t *testing.T) {
	t.Run("panic", func(t *testing.T) { publisherEnds(t, false, "injected backend panic") })
	t.Run("Goexit", func(t *testing.T) { publisherEnds(t, true, "runtime.Goexit") })
}

func publisherEnds(t *testing.T, exit bool, says string) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	b := &publisherPanicBackend{name: "t.d653.source", exit: exit}
	b.armed.Store(true)
	SetBackend(b)
	t.Cleanup(func() { SetBackend(nil) })
	fake := clock.NewFake(time.Unix(0, 0))
	var runs atomic.Int64
	p, err := NewPublisher(&PublisherConfig{
		Sources:  []func(){func() { runs.Add(1); IncCounter("t.d653.source", 1) }},
		Interval: time.Second,
		Label:    "d653",
		Clock:    fake,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	deadline := time.Now().Add(5 * time.Second)
	for p.Err() == nil {
		if time.Now().After(deadline) {
			t.Fatal("the panicking publication was never contained")
		}
		fake.Advance(time.Second)
		time.Sleep(time.Millisecond)
	}
	if err := p.Err(); !errors.Is(err, ErrPublisherPanicked) || !strings.Contains(err.Error(), says) {
		t.Fatalf("Err() = %v, want ErrPublisherPanicked carrying the panic", err)
	}
	// The goroutine has exited: further ticks publish nothing.
	n := runs.Load()
	for range 5 {
		fake.Advance(time.Second)
		time.Sleep(time.Millisecond)
	}
	if runs.Load() != n {
		t.Fatalf("sources ran %d more times after the panic, want 0", runs.Load()-n)
	}
	done := make(chan struct{})
	go func() { p.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
	if runs.Load() != n {
		t.Fatal("Close ran a final publication through the backend that panicked")
	}
}
