package observability

import (
	"bytes"
	"context"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/contention"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
)

// typePrefix starts every non-empty exposition: the registry writes a family's
// "# TYPE" line before its samples.
const typePrefix = "# TYPE "

// scrapeWriter is the http.ResponseWriter of MetricsScrape. It keeps the
// status and the body the handler rendered, in a buffer reused across scrapes,
// so the render's output can be verified and digested after the timed region
// instead of being discarded unseen.
//
// It is owned by one task instance and never shared.
type scrapeWriter struct {
	h      http.Header
	status int
	body   []byte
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
	w.body = append(w.body, p...)
	return len(p), nil
}

// reset prepares w for the next scrape, keeping its header map and buffer.
func (w *scrapeWriter) reset() {
	clear(w.h)
	w.status = 0
	w.body = w.body[:0]
}

// scrapeTask is MetricsScrape: one exposition render through the registry's
// HTTP handler per execution (Do, timed), verified and digested by Verify
// (perf.Verifier, untimed).
//
// Verify requires a 200 status and an exposition whose structure is well
// formed — every sample belongs to a family declared by a "# TYPE" line, and
// every value parses — and equal to the structure of an independent render of
// the same registry through Registry.WriteText. The structure is the sorted
// set of family declarations and series identities (name and labels).
// Sample values are not compared or digested: latency sums and gauges move
// with timing. Nothing in the scrape phase emits, so the series set is fixed
// and equal runs give equal digests.
type scrapeTask struct {
	k   keys
	reg interface{ WriteText(io.Writer) error }
	h   http.Handler
	req *http.Request
	w   scrapeWriter
	ref bytes.Buffer
}

func newScrapeTask(k keys) perf.Task {
	return &scrapeTask{k: k, w: scrapeWriter{h: make(http.Header, 1)}}
}

func (t *scrapeTask) Setup(ctx context.Context, rc *perf.RunContext) error {
	t.w.reset() // the response buffer is emptied before the clock starts
	if t.h != nil {
		return nil
	}
	s, err := t.k.state(rc)
	if err != nil {
		return err
	}
	if s.reg == nil {
		return ErrNoRegistry
	}
	if t.req, err = http.NewRequestWithContext(ctx, http.MethodGet, "/metrics", http.NoBody); err != nil {
		return err
	}
	t.reg, t.h = s.reg, s.reg.Handler()
	return nil
}

func (t *scrapeTask) Do(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
	t.h.ServeHTTP(&t.w, t.req)
	return perf.Result{Count: 1}, nil
}

func (t *scrapeTask) Verify(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
	if t.w.status != http.StatusOK {
		return 0, fmt.Errorf("%w: MetricsScrape: status %d", ErrMismatch, t.w.status)
	}
	if !bytes.HasPrefix(t.w.body, []byte(typePrefix)) {
		return 0, fmt.Errorf("%w: MetricsScrape: %d-byte exposition does not start with %q", ErrMismatch, len(t.w.body), typePrefix)
	}
	got, err := expositionStructure(t.w.body)
	if err != nil {
		return 0, fmt.Errorf("%w: MetricsScrape: %w", ErrMismatch, err)
	}
	t.ref.Reset()
	if err := t.reg.WriteText(&t.ref); err != nil {
		return 0, err
	}
	want, err := expositionStructure(t.ref.Bytes())
	if err != nil {
		return 0, fmt.Errorf("%w: MetricsScrape: reference render: %w", ErrMismatch, err)
	}
	if !slices.Equal(got, want) {
		return 0, fmt.Errorf("%w: MetricsScrape: scraped structure (%d entries) differs from the registry's (%d entries)", ErrMismatch, len(got), len(want))
	}
	parts := make([]uint64, len(got))
	for i, e := range got {
		h := fnv.New64a()
		_, _ = h.Write([]byte(e)) // hash.Hash.Write never returns an error
		parts[i] = h.Sum64()
	}
	return contention.Digest(parts...), nil
}

func (t *scrapeTask) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

// expositionStructure returns the sorted family declarations ("# TYPE name
// kind") and series identities (a sample line without its value) of a
// Prometheus text exposition. It fails on a sample whose family was not
// declared before it (a histogram's _bucket, _sum and _count samples belong to
// their family), on a value that does not parse, and on a malformed line.
func expositionStructure(text []byte) ([]string, error) {
	families := map[string]string{}
	var out []string
	for line := range strings.Lines(string(text)) {
		line = strings.TrimRight(line, "\n")
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, typePrefix):
			f := strings.Fields(line[len(typePrefix):])
			if len(f) != 2 {
				return nil, fmt.Errorf("malformed type line %q", line)
			}
			families[f[0]] = f[1]
			out = append(out, line)
			continue
		case line[0] == '#':
			continue
		}
		sp := strings.LastIndexByte(line, ' ')
		if sp <= 0 {
			return nil, fmt.Errorf("malformed sample %q", line)
		}
		if _, err := strconv.ParseFloat(line[sp+1:], 64); err != nil {
			return nil, fmt.Errorf("sample %q: value: %w", line, err)
		}
		id := line[:sp]
		name, _, _ := strings.Cut(id, "{")
		if _, ok := families[name]; !ok {
			base := name
			for _, sfx := range []string{"_bucket", "_sum", "_count"} {
				if b, ok := strings.CutSuffix(name, sfx); ok {
					base = b
					break
				}
			}
			if families[base] != "histogram" {
				return nil, fmt.Errorf("sample %q has no declared family", line)
			}
		}
		out = append(out, id)
	}
	slices.Sort(out)
	return out, nil
}
