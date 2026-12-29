package metrics

import (
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync/atomic"
	"time"
)

// containedReportGap is the least time between two reports of a [contained] backend.
const containedReportGap = int64(time.Minute)

// contained is the backend of a host whose panics end in it; see [Contain].
type contained struct {
	b        Backend
	labelled LabelledBackend // b, or nil when it takes no labels
	reported atomic.Int64    // the time of the last report, in Unix nanoseconds
}

// Contain returns b with every panic of its methods recovered: the event is lost and the caller goes
// on. A metrics event is an observation, and the engine emits them also behind a commit and with a
// transaction half open. A panic there would tell the caller that a committed write failed, or leave
// open a transaction that nobody holds (rmp #4147).
//
// A panic is not hidden: it is logged with its stack through slog.Default at error level, at most
// once a minute, because a broken backend panics at every event.
//
// The backend is as safe for concurrent use as b.
func Contain(b Backend) Backend {
	lb, _ := b.(LabelledBackend)
	return &contained{b: b, labelled: lb}
}

// caught ends a panic of the backend at the event name. Methods defer it directly.
func (c *contained) caught(name string) {
	r := recover()
	if r == nil {
		return
	}
	now, last := time.Now().UnixNano(), c.reported.Load()
	if last != 0 && now-last < containedReportGap || !c.reported.CompareAndSwap(last, now) {
		return
	}
	stack := debug.Stack()
	stack = stack[:min(len(stack), maxPanicStack)]
	discardPanic(func() {
		slog.Default().Error("gograph: the metrics backend panicked; the event is lost",
			slog.String("metric", name), slog.String("panic", fmt.Sprint(r)), slog.String("stack", string(stack)))
	})
}

func (c *contained) IncCounter(name string, delta uint64) {
	defer c.caught(name)
	c.b.IncCounter(name, delta)
}

func (c *contained) ObserveLatency(name string, d time.Duration) {
	defer c.caught(name)
	c.b.ObserveLatency(name, d)
}

func (c *contained) SetGauge(name string, v float64) {
	defer c.caught(name)
	c.b.SetGauge(name, v)
}

func (c *contained) IncCounterLabelled(name string, labels Labels, delta uint64) {
	defer c.caught(name)
	if c.labelled == nil {
		c.b.IncCounter(name, delta)
		return
	}
	c.labelled.IncCounterLabelled(name, labels, delta)
}

func (c *contained) ObserveLatencyLabelled(name string, labels Labels, d time.Duration) {
	defer c.caught(name)
	if c.labelled == nil {
		c.b.ObserveLatency(name, d)
		return
	}
	c.labelled.ObserveLatencyLabelled(name, labels, d)
}

func (c *contained) SetGaugeLabelled(name string, labels Labels, v float64) {
	defer c.caught(name)
	if c.labelled == nil {
		c.b.SetGauge(name, v)
		return
	}
	c.labelled.SetGaugeLabelled(name, labels, v)
}
