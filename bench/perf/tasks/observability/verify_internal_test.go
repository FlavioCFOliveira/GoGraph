package observability

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/contention"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/metrics"
)

// populated returns a registry holding one counter, one gauge and one
// histogram.
func populated() *metrics.Registry {
	reg := metrics.NewPrometheusRegistry()
	reg.IncCounter("a.count", 3)
	reg.SetGauge("a.gauge", 2)
	reg.ObserveLatency("a.lat", 1500)
	return reg
}

// scrapeOnce runs one MetricsScrape Do over reg and returns the task.
func scrapeOnce(t *testing.T, reg *metrics.Registry) *scrapeTask {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "/metrics", http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	tk := &scrapeTask{reg: reg, h: reg.Handler(), req: req, w: scrapeWriter{h: make(http.Header, 1)}}
	if _, err := tk.Do(context.Background(), nil, perf.Worker{}); err != nil {
		t.Fatal(err)
	}
	return tk
}

// TestScrapeVerify: a scrape verifies against the registry and digests its
// structure, not its values; a body corrupted after the render, a registry
// that changed shape, a non-200 status and an undeclared or unparsable sample
// all fail.
func TestScrapeVerify(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	reg := populated()
	tk := scrapeOnce(t, reg)
	d1, err := tk.Verify(ctx, nil, perf.Worker{}, perf.Result{})
	if err != nil || d1 == 0 {
		t.Fatalf("Verify = %x, %v", d1, err)
	}
	// A value change keeps the structure, so the digest.
	reg.IncCounter("a.count", 1)
	tk = scrapeOnce(t, reg)
	if d2, err := tk.Verify(ctx, nil, perf.Worker{}, perf.Result{}); err != nil || d2 != d1 {
		t.Fatalf("after a value change Verify = %x, %v; want %x", d2, err, d1)
	}

	// A series dropped from the scraped body.
	tk = scrapeOnce(t, reg)
	tk.w.body = []byte(strings.Replace(string(tk.w.body), "a_count 4\n", "", 1))
	if _, err := tk.Verify(ctx, nil, perf.Worker{}, perf.Result{}); !errors.Is(err, ErrMismatch) {
		t.Fatalf("a dropped series: %v", err)
	}
	// The registry gained a series the scrape did not see.
	tk = scrapeOnce(t, reg)
	reg.IncCounter("b.count", 1)
	if _, err := tk.Verify(ctx, nil, perf.Worker{}, perf.Result{}); !errors.Is(err, ErrMismatch) {
		t.Fatalf("a registry shape change: %v", err)
	}
	tk = scrapeOnce(t, reg)
	tk.w.status = http.StatusInternalServerError
	if _, err := tk.Verify(ctx, nil, perf.Worker{}, perf.Result{}); !errors.Is(err, ErrMismatch) {
		t.Fatalf("status 500: %v", err)
	}
	for _, bad := range []string{"# TYPE x counter\ny 1\n", "# TYPE x counter\nx one\n", "# TYPE x\n"} {
		if _, err := expositionStructure([]byte(bad)); err == nil {
			t.Fatalf("expositionStructure accepted %q", bad)
		}
	}
}

// TestEmitOpVerify: MetricsEmitOp's Verify hands the workload's Check the
// output Do produced, and fails on a corrupted one.
func TestEmitOpVerify(t *testing.T) {
	w, ok := contention.ByName(emitWorkload)
	if !ok {
		t.Fatal("no metrics-emit workload")
	}
	fx, err := w.Setup(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fx.Teardown() }()
	tk := &emitOpTask{s: &emitState{op: fx.Op, check: fx.Check}}
	ctx := context.Background()
	wk := perf.Worker{Index: 0, Width: 1, Iter: 0}
	res, err := tk.Do(ctx, nil, wk)
	if err != nil {
		t.Fatal(err)
	}
	if d, err := tk.Verify(ctx, nil, wk, res); err != nil || d == 0 {
		t.Fatalf("Verify = %x, %v", d, err)
	}
	wk.Iter = 1
	if _, err := tk.Do(ctx, nil, wk); err != nil {
		t.Fatal(err)
	}
	tk.out.Key ^= 1
	if _, err := tk.Verify(ctx, nil, wk, res); !errors.Is(err, ErrMismatch) {
		t.Fatalf("a corrupted emission set: %v", err)
	}
}
