package metrics

import (
	"bytes"
	"errors"
	"runtime/pprof"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
)

// Sprint 382 task 3489 ("Test goroutine leaks and metrics"), proving the
// Publisher of task 3472 (Export storage metrics): it runs its sources on every
// tick of its clock, on one labelled goroutine that exits on Close, and Close
// publishes once more so nothing counted since the last tick is lost.

func TestT3489NewPublisherValidation(t *testing.T) {
	src := func() {}
	tooMany := make([]func(), MaxPublisherSources+1)
	for i := range tooMany {
		tooMany[i] = src
	}
	cases := []struct {
		name string
		cfg  *PublisherConfig
	}{
		{"nil config", nil},
		{"no source", &PublisherConfig{}},
		{"too many sources", &PublisherConfig{Sources: tooMany}},
		{"nil source", &PublisherConfig{Sources: []func(){src, nil}}},
		{"negative interval", &PublisherConfig{Sources: []func(){src}, Interval: -time.Second}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if p, err := NewPublisher(tc.cfg); !errors.Is(err, ErrInvalidPublisher) || p != nil {
				t.Fatalf("NewPublisher = %v, %v; want ErrInvalidPublisher", p, err)
			}
		})
	}
	p, err := NewPublisher(&PublisherConfig{Sources: tooMany[:MaxPublisherSources]})
	if err != nil {
		t.Fatalf("NewPublisher with %d sources: %v", MaxPublisherSources, err)
	}
	if p.interval != DefaultPublishInterval || p.label != "store" {
		t.Fatalf("defaults: interval %s label %q", p.interval, p.label)
	}
}

// TestT3489PublisherLifecycle drives the publication loop with a fake clock:
// no publication before the first tick, one per tick in source order, a
// labelled goroutine while running, and on Close the goroutine exits and a
// final publication runs; Close is idempotent and Start after Close fails.
func TestT3489PublisherLifecycle(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	fake := clock.NewFake(time.Unix(0, 0))
	var a, b atomic.Int64
	var order atomic.Value
	order.Store("")
	p, err := NewPublisher(&PublisherConfig{
		Sources: []func(){
			func() { a.Add(1); order.Store(order.Load().(string) + "a") },
			func() { b.Add(1); order.Store(order.Load().(string) + "b") },
		},
		Interval: time.Second,
		Label:    "t3489",
		Clock:    fake,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	if err := p.Start(); err != nil { // idempotent while running
		t.Fatalf("second Start: %v", err)
	}
	t.Cleanup(p.Close) // on an early failure: the goroutine never outlives the test
	// pprof.Do labels the goroutine once it runs: poll until it has.
	for wait := time.Now().Add(5 * time.Second); t3489PublisherGoroutines(t) != 1; time.Sleep(time.Millisecond) {
		if time.Now().After(wait) {
			t.Fatalf("%d goroutines labelled metrics-publisher/t3489, want 1", t3489PublisherGoroutines(t))
		}
	}
	if a.Load() != 0 {
		t.Fatal("published before the first tick")
	}
	// The loop registers its ticker after it starts: advance until the first
	// tick is consumed.
	deadline := time.Now().Add(5 * time.Second)
	for a.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no publication after the clock advanced")
		}
		fake.Advance(time.Second)
		time.Sleep(time.Millisecond)
	}
	for n := a.Load(); a.Load() < n+2; {
		if time.Now().After(deadline) {
			t.Fatal("ticks stopped publishing")
		}
		fake.Advance(time.Second)
		time.Sleep(time.Millisecond)
	}
	p.PublishNow()
	before := a.Load()
	p.Close()
	if a.Load() != before+1 || b.Load() != a.Load() {
		t.Fatalf("Close: sources ran a=%d b=%d, want one final publication after %d", a.Load(), b.Load(), before)
	}
	if s := order.Load().(string); strings.Contains(s, "aa") || strings.Contains(s, "bb") || !strings.HasPrefix(s, "ab") {
		t.Fatalf("sources ran out of order or overlapped: %q", s)
	}
	if n := t3489PublisherGoroutines(t); n != 0 {
		t.Fatalf("%d publisher goroutines after Close", n)
	}
	p.Close()
	if a.Load() != before+1 {
		t.Fatal("second Close published again")
	}
	if err := p.Start(); !errors.Is(err, ErrPublisherClosed) {
		t.Fatalf("Start after Close = %v, want ErrPublisherClosed", err)
	}
	fake.Advance(10 * time.Second)
	if a.Load() != before+1 {
		t.Fatal("a closed publisher published on a tick")
	}
}

// TestT3489PublisherCloseNeverStarted: Close of a publisher never started
// still runs the final publication and leaves no goroutine.
func TestT3489PublisherCloseNeverStarted(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	var n atomic.Int64
	p, err := NewPublisher(&PublisherConfig{Sources: []func(){func() { n.Add(1) }}})
	if err != nil {
		t.Fatal(err)
	}
	p.Close()
	if n.Load() != 1 {
		t.Fatalf("final publication ran %d times, want 1", n.Load())
	}
}

// t3489PublisherGoroutines counts the goroutines labelled as the t3489
// publisher in a debug=1 goroutine profile.
func t3489PublisherGoroutines(t *testing.T) int {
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
		if strings.HasPrefix(line, "# labels: ") && strings.Contains(line, `"gograph":"metrics-publisher"`) && strings.Contains(line, `"store":"t3489"`) {
			n += count
		}
	}
	return n
}
