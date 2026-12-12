package memtrack

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// Sprint 382 task 3489 ("Test goroutine leaks and metrics"), proving the
// budget metrics of task 3472 (Export storage metrics): Budget.Publish reports
// each consumer's bytes and counts each consumer's refusals, as deltas.

// t3489Backend records counter totals and the last value of every gauge,
// labelled series keyed name{key}.
type t3489Backend struct {
	mu       sync.Mutex
	counters map[string]uint64
	gauges   map[string]float64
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

func (*t3489Backend) ObserveLatency(string, time.Duration) {}

func (b *t3489Backend) IncCounterLabelled(name string, l metrics.Labels, d uint64) {
	b.IncCounter(name+"{"+l.Key()+"}", d)
}

func (b *t3489Backend) SetGaugeLabelled(name string, l metrics.Labels, v float64) {
	b.SetGauge(name+"{"+l.Key()+"}", v)
}

func (*t3489Backend) ObserveLatencyLabelled(string, metrics.Labels, time.Duration) {}

func (b *t3489Backend) counter(name string) uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.counters[name]
}

func (b *t3489Backend) gauge(name string) (float64, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	v, ok := b.gauges[name]
	return v, ok
}

// TestT3489BudgetPublish: after a workload that reserves metadata, runs a
// statement past its local slack and is refused once per consumer, every
// memtrack.budget.* series reports it; an idle publication emits no refusal
// again, and a release lowers the account's gauge.
func TestT3489BudgetPublish(t *testing.T) {
	const total, pageCache = 64 << 20, 16 << 20
	b, err := NewBudget(total, pageCache)
	if err != nil {
		t.Fatal(err)
	}
	acct, err := b.Account("t3489.table")
	if err != nil {
		t.Fatal(err)
	}
	rb := &t3489Backend{counters: map[string]uint64{}, gauges: map[string]float64{}}
	metrics.SetBackend(rb)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	key := func(name, consumer string) string { return name + "{" + consumerLabels(consumer).Key() + "}" }
	reservedAcct := key(metricBudgetReserved, "t3489.table")
	refusedAcct, refusedQuery := key(metricBudgetRefused, "t3489.table"), key(metricBudgetRefused, ConsumerQuery)

	b.Publish() // baseline
	if v, _ := rb.gauge(reservedAcct); v != 0 {
		t.Fatalf("account gauge %v before any reservation", v)
	}

	// Workload: metadata, one statement's memory, one refusal per consumer.
	const meta = 1 << 20
	if err := acct.Reserve(meta); err != nil {
		t.Fatal(err)
	}
	_, s, err := b.Pool().Begin(context.Background(), 0, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var l Local
	l.Bind(s)
	if err := l.Grow(LocalSlack + 1); err != nil {
		t.Fatal(err)
	}
	if err := acct.Reserve(total); !errors.Is(err, ErrPoolExhausted) {
		t.Fatalf("over-budget account reservation = %v, want ErrPoolExhausted", err)
	}
	if err := acct.Reserve(b.Shared() - b.Pool().Used()); err != nil { // fill the pool
		t.Fatal(err)
	}
	if _, _, err := b.Pool().Begin(context.Background(), 1<<20, 0, 0); !errors.Is(err, ErrPoolExhausted) {
		t.Fatalf("admission on a full pool = %v, want ErrPoolExhausted", err)
	}

	b.Publish()
	for name, want := range map[string]float64{
		metricBudgetTotal:  total,
		metricBudgetShared: total - pageCache,
		key(metricBudgetReserved, ConsumerPageCache): pageCache,
		reservedAcct:                             float64(acct.Used()),
		key(metricBudgetReserved, ConsumerQuery): float64(b.QueryUsed()),
	} {
		if v, ok := rb.gauge(name); !ok || v != want {
			t.Errorf("gauge %s = %v (%v), want %v", name, v, ok, want)
		}
	}
	if v, _ := rb.gauge(key(metricBudgetReserved, ConsumerQuery)); v <= 0 {
		t.Errorf("query gauge %v with a statement holding memory", v)
	}
	if rb.counter(refusedAcct) != 1 || rb.counter(refusedQuery) != 1 {
		t.Fatalf("refusals account %d query %d, want 1 and 1", rb.counter(refusedAcct), rb.counter(refusedQuery))
	}

	b.Publish() // idle: refusals are deltas
	if rb.counter(refusedAcct) != 1 || rb.counter(refusedQuery) != 1 {
		t.Fatalf("idle Publish re-emitted refusals: account %d query %d", rb.counter(refusedAcct), rb.counter(refusedQuery))
	}
	l.Close()
	s.Close()
	acct.Release(acct.Used())
	b.Publish()
	if v, _ := rb.gauge(reservedAcct); v != 0 {
		t.Fatalf("account gauge %v after release, want 0", v)
	}
	if v, _ := rb.gauge(key(metricBudgetReserved, ConsumerQuery)); v != 0 {
		t.Fatalf("query gauge %v after the statement closed, want 0", v)
	}
}
