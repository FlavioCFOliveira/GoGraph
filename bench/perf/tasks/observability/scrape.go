package observability

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
)

// typePrefix starts every non-empty exposition: the registry writes a family's
// "# TYPE" line before its samples.
const typePrefix = "# TYPE "

// scrapeWriter is the http.ResponseWriter of MetricsScrape: it discards the
// body as io.Discard does and keeps only what verification needs — the
// status, the byte count and the first bytes.
//
// It is owned by one task instance and never shared.
type scrapeWriter struct {
	h      http.Header
	status int
	n      int64
	head   [len(typePrefix)]byte
}

func (w *scrapeWriter) Header() http.Header { return w.h }

func (w *scrapeWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
}

func (w *scrapeWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.n < int64(len(w.head)) {
		copy(w.head[w.n:], p)
	}
	w.n += int64(len(p))
	return io.Discard.Write(p)
}

// reset prepares w for the next scrape, keeping its header map.
func (w *scrapeWriter) reset() {
	clear(w.h)
	w.status = 0
	w.n = 0
	w.head = [len(typePrefix)]byte{}
}

// newScrapeTask builds MetricsScrape: one exposition render through the
// registry's HTTP handler per execution, verified to answer 200 with a
// non-empty exposition. Its digest is zero: the exposition carries latency
// histograms and gauges whose values depend on timing.
func newScrapeTask(k keys) perf.Task {
	var (
		h   http.Handler
		req *http.Request
		w   = scrapeWriter{h: make(http.Header, 1)}
	)
	return &task{
		setup: func(ctx context.Context, rc *perf.RunContext) error {
			if h != nil {
				return nil
			}
			s, err := k.state(rc)
			if err != nil {
				return err
			}
			if s.reg == nil {
				return ErrNoRegistry
			}
			if req, err = http.NewRequestWithContext(ctx, http.MethodGet, "/metrics", http.NoBody); err != nil {
				return err
			}
			h = s.reg.Handler()
			return nil
		},
		do: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
			w.reset()
			h.ServeHTTP(&w, req)
			if w.status != http.StatusOK {
				return perf.Result{}, fmt.Errorf("%w: MetricsScrape: status %d", ErrMismatch, w.status)
			}
			if w.n < int64(len(typePrefix)) || string(w.head[:]) != typePrefix {
				return perf.Result{}, fmt.Errorf("%w: MetricsScrape: %d-byte exposition does not start with %q", ErrMismatch, w.n, typePrefix)
			}
			return perf.Result{Count: 1}, nil
		},
	}
}
