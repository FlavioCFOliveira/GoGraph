package metrics

import (
	"context"
	"errors"
	"fmt"
	"runtime/pprof"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/clock"
)

// Periodic publication (sprint 382 task 3472). Components whose events are
// counted with their own atomics — the page cache, full-page-image logging, the
// memory budget — emit nothing on their hot paths; each exposes a Publish
// method that reads its counters and emits them, counters as deltas and
// utilisation as gauges. A [Publisher] calls those methods on a timer, on one
// goroutine per store, so publication costs one goroutine whatever the number
// of sources.

// DefaultPublishInterval is the publication interval of a [Publisher] whose
// configuration leaves it zero.
const DefaultPublishInterval = 10 * time.Second

// MaxPublisherSources bounds the number of sources one [Publisher] runs.
const MaxPublisherSources = 64

// ErrPublisherClosed is returned by [Publisher.Start] after [Publisher.Close].
var ErrPublisherClosed = errors.New("metrics: publisher closed")

// ErrPublisherPanicked is the cause [Publisher.Err] wraps once a publication
// panicked (a source or the metrics backend raised it).
var ErrPublisherPanicked = errors.New("metrics: a publication panicked; the publisher has stopped")

// ErrInvalidPublisher reports a [PublisherConfig] that [NewPublisher] rejects.
var ErrInvalidPublisher = errors.New("metrics: invalid publisher configuration")

// PublisherConfig configures a [Publisher].
type PublisherConfig struct {
	// Sources are the publication functions run on every tick, in order. Each
	// must be safe to call from the publisher's goroutine concurrently with
	// the component's own use, must not block, and must not call back into
	// the Publisher. 1 to [MaxPublisherSources] entries, none nil.
	Sources []func()
	// Interval is the publication period; 0 selects [DefaultPublishInterval].
	Interval time.Duration
	// Label names the publisher's goroutine in pprof labels (for example the
	// store directory); empty selects "store".
	Label string
	// Clock is the ticker source; nil selects the real clock.
	Clock clock.Clock
}

// Publisher runs a fixed set of publication functions every interval on one
// owned goroutine, labelled "gograph"="metrics-publisher" in pprof.
//
// Publisher is safe for concurrent use: [Publisher.Start], [Publisher.PublishNow]
// and [Publisher.Close] may be called from any goroutine. Publications never
// overlap: the loop and PublishNow serialise on an internal mutex, so a source
// is never run by two goroutines at once.
type Publisher struct {
	sources  []func()
	interval time.Duration
	label    string
	clk      clock.Clock

	runMu sync.Mutex // serialises publications

	lifeMu  sync.Mutex
	started bool
	closed  bool
	cancel  context.CancelFunc
	done    chan struct{}

	// failed holds the error of the first publication that panicked; from
	// then on the publisher publishes nothing (publishContained).
	failed atomic.Pointer[error]
}

// NewPublisher returns a stopped Publisher of cfg. It fails with an error
// wrapping [ErrInvalidPublisher] when cfg has no source, more than
// [MaxPublisherSources] sources, a nil source, or a negative interval.
func NewPublisher(cfg *PublisherConfig) (*Publisher, error) {
	switch {
	case cfg == nil || len(cfg.Sources) == 0:
		return nil, fmt.Errorf("%w: no source", ErrInvalidPublisher)
	case len(cfg.Sources) > MaxPublisherSources:
		return nil, fmt.Errorf("%w: %d sources, at most %d", ErrInvalidPublisher, len(cfg.Sources), MaxPublisherSources)
	case cfg.Interval < 0:
		return nil, fmt.Errorf("%w: negative interval %s", ErrInvalidPublisher, cfg.Interval)
	}
	for i, s := range cfg.Sources {
		if s == nil {
			return nil, fmt.Errorf("%w: source %d is nil", ErrInvalidPublisher, i)
		}
	}
	p := &Publisher{
		sources:  append([]func(){}, cfg.Sources...),
		interval: cfg.Interval,
		label:    cfg.Label,
		clk:      cfg.Clock,
	}
	if p.interval == 0 {
		p.interval = DefaultPublishInterval
	}
	if p.label == "" {
		p.label = "store"
	}
	if p.clk == nil {
		p.clk = clock.Real()
	}
	return p, nil
}

// Start starts the publication goroutine. It is idempotent while running and
// returns [ErrPublisherClosed] after [Publisher.Close].
func (p *Publisher) Start() error {
	p.lifeMu.Lock()
	defer p.lifeMu.Unlock()
	if p.closed {
		return ErrPublisherClosed
	}
	if p.started {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	p.started, p.cancel, p.done = true, cancel, make(chan struct{})
	done := p.done
	labels := pprof.Labels("gograph", "metrics-publisher", "store", p.label)
	go pprof.Do(ctx, labels, func(ctx context.Context) {
		defer close(done)
		p.loop(ctx)
	})
	return nil
}

// PublishNow runs every source once on the calling goroutine, after any
// publication in progress.
func (p *Publisher) PublishNow() {
	p.runMu.Lock()
	defer p.runMu.Unlock()
	for _, s := range p.sources {
		s()
	}
}

// Close stops the publication goroutine, waits for it to exit, and runs a
// final publication on the caller so that the counts accumulated since the
// last tick are not lost. Later calls do nothing. Call it before closing the
// components the sources read.
func (p *Publisher) Close() {
	p.lifeMu.Lock()
	if p.closed {
		p.lifeMu.Unlock()
		return
	}
	p.closed = true
	cancel, done := p.cancel, p.done
	p.lifeMu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	p.publishContained()
}

// Err returns nil while the publisher is healthy, and an error wrapping
// [ErrPublisherPanicked] with the panic and its stack once a publication
// panicked. Safe for concurrent use.
func (p *Publisher) Err() error {
	if e := p.failed.Load(); e != nil {
		return *e
	}
	return nil
}

// publishContained is the publication of the publisher's goroutine and of
// Close. A panic — a source's or the metrics backend's — is contained as
// CLAUDE.md "Failure handling" allows for a goroutine the library owns
// (sprint 382 D653): it is logged and counted ([Contained], counter
// metrics.publisher.panics), recorded in [Publisher.Err], and the publisher
// stops: it reports false, its goroutine exits, and no later publication
// runs, Close's final one included, so Close never re-enters a backend that
// panicked. A runtime.Goexit is reported in the same way. Publishing nothing more after a panic is a loss of metrics only;
// the store's data paths are unaffected.
func (p *Publisher) publishContained() (ok bool) {
	if p.failed.Load() != nil {
		return false
	}
	defer func() {
		if r := Ended(recover(), ok); r != nil {
			err := Contained(r, "metrics.publisher.panics", ErrPublisherPanicked)
			p.failed.CompareAndSwap(nil, &err)
			ok = false
		}
	}()
	p.PublishNow()
	return true
}

// loop publishes on every tick until ctx is cancelled.
func (p *Publisher) loop(ctx context.Context) {
	t := p.clk.NewTicker(p.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C():
			if !p.publishContained() {
				return
			}
		}
	}
}
