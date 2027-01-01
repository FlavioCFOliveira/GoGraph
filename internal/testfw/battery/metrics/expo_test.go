package metrics_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	internalmetrics "github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
	"github.com/FlavioCFOliveira/GoGraph/metrics"
)

// pagedTx is a write transaction of the battery's stores.
type pagedTx = paged.Tx[string, int64]

// installRegistry installs a fresh Prometheus registry as the process backend
// and restores the no-op backend at the test's end.
func installRegistry(t testing.TB) *metrics.Registry {
	t.Helper()
	reg := metrics.NewPrometheusRegistry()
	metrics.SetBackend(reg)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	return reg
}

// scrape renders reg and parses the exposition, failing t when it does not
// parse.
func scrape(t testing.TB, reg *metrics.Registry) exposition {
	t.Helper()
	var b bytes.Buffer
	if err := reg.WriteText(&b); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	e, err := parseExposition(b.String())
	if err != nil {
		t.Fatalf("the exposition is not valid text format 0.0.4: %v\n%s", err, clipText(b.String()))
	}
	return e
}

func clipText(s string) string {
	if len(s) > 4000 {
		return s[:4000] + "\n…"
	}
	return s
}

// swapMetric is the counter TestBackendSwap's emitters increment.
const swapMetric = "battery.metrics.swap"

// TestBackendSwap: eight goroutines (at every published level) emit a counter,
// a gauge and a latency through internal/metrics while swappers install fresh
// Prometheus registries through metrics.SetBackend. Every registry's
// exposition parses, and the counter's values across every registry that was
// ever installed sum to exactly the number of increments: a swap neither
// loses nor duplicates an emission.
func TestBackendSwap(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	t.Cleanup(func() { metrics.SetBackend(nil) })
	for _, level := range stress.Levels(env) {
		first := metrics.NewPrometheusRegistry()
		metrics.SetBackend(first)
		var emitted atomic.Uint64
		installed := make([][]*metrics.Registry, level) // goroutine i writes only [i]
		emitter := func(_ context.Context, g *stress.Goroutine) error {
			for i := range g.Ops {
				if g.Stopped() {
					return nil
				}
				internalmetrics.IncCounter(swapMetric, 1)
				emitted.Add(1)
				if i%16 == 0 {
					internalmetrics.SetGauge(swapMetric+".gauge", float64(i))
					internalmetrics.ObserveLatency(swapMetric+".latency", time.Duration(i)*time.Microsecond)
				}
			}
			return nil
		}
		swapper := func(_ context.Context, g *stress.Goroutine) error {
			for range g.Ops/32 + 1 {
				if g.Stopped() {
					return nil
				}
				reg := metrics.NewPrometheusRegistry()
				metrics.SetBackend(reg)
				installed[g.Index] = append(installed[g.Index], reg)
			}
			return nil
		}
		stress.Run(t, env, stress.Config{
			Workers: []stress.Worker{emitter, swapper, emitter, emitter},
			Ops:     testfw.AtLeast(r, 8000),
			Levels:  []int{level},
		})
		metrics.SetBackend(nil)
		regs := []*metrics.Registry{first}
		for _, rs := range installed {
			regs = append(regs, rs...)
		}
		var counted float64
		for _, reg := range regs {
			if v, ok := scrape(t, reg).value("battery_metrics_swap", nil); ok {
				counted += v
			}
		}
		if counted != float64(emitted.Load()) {
			t.Fatalf("level %d: %d increments emitted, %v counted across %d registries", level, emitted.Load(), counted, len(regs))
		}
	}
}

// populate opens a model-checked store, under the backend the caller
// installed, and drives a random workload and a checkpoint through it.
func populate(t *testing.T, env *testfw.Env) *storetest.Store[string, int64] {
	t.Helper()
	ctx := ctxFor(t)
	r := env.Rand()
	s := storetest.Open[string, int64](t, env, storetest.WithModel())
	d := storetest.Driver(s)
	w := randgen.Workload(r, randgen.WorkloadSpec{Txs: testfw.AtLeast(r, 40), RollbackProb: 0.2, DDLProb: 0.05, MaxValueBytes: 256})
	if err := d.Run(ctx, w); err != nil {
		t.Fatalf("workload: %v", err)
	}
	if err := s.Graph().Components().Checkpoint.RunOnce(ctx); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
	return s
}

// TestExposition: the exposition of a registry populated by a store workload
// parses as text format 0.0.4; after more work, every counter and histogram
// count of the first scrape is present and not smaller in the second; at
// quiescence the page-cache gauges equal the frame table's census, the budget
// gauges equal the store's budget, and the checkpoint's redo-distance gauge
// equals the WAL written past the last completed checkpoint's redo point.
func TestExposition(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	reg := installRegistry(t)
	s := populate(t, env)
	c := s.Graph().Components()
	c.Publisher.PublishNow()
	first := scrape(t, reg)
	// More work, mirrored in the model the storetest epilogue checks.
	mtx := s.Model().Begin()
	tx, err := s.Graph().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for range 64 {
		id, err := tx.CreateNode(ctx, []string{"More"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := mtx.CreateNode(id, []string{"More"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	s.Ack(mtx.Commit())
	c.Publisher.PublishNow()
	second := scrape(t, reg)
	monotone := 0
	for name, f := range first {
		if f.typ != "counter" && f.typ != "histogram" {
			continue
		}
		for _, smp := range f.samples {
			if f.typ == "histogram" && smp.name == name+"_sum" {
				continue
			}
			v, ok := second.value(smp.name, smp.labels)
			if !ok {
				t.Errorf("series %s{%s} of the first scrape is absent from the second", smp.name, seriesKey(smp.labels))
				continue
			}
			if v < smp.value {
				t.Errorf("series %s{%s} decreased from %v to %v", smp.name, seriesKey(smp.labels), smp.value, v)
			}
			monotone++
		}
	}
	if monotone == 0 {
		t.Fatal("the workload exposed no counter")
	}

	// Gauges at quiescence: the census and the publication must agree on a
	// quiet store; a background worker moving a frame in between is retried.
	matched := false
	for attempt := 0; attempt < 50 && !matched; attempt++ {
		before := c.Frames.Census()
		c.Publisher.PublishNow()
		e := scrape(t, reg)
		after := c.Frames.Census()
		if before != after {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		for name, want := range map[string]float64{
			"store_pagecache_capacity": float64(after.Frames),
			"store_pagecache_size":     float64(after.Resident),
			"store_pagecache_dirty":    float64(after.Dirty),
			"store_pagecache_pinned":   float64(after.Pinned),
		} {
			if got, ok := e.value(name, nil); !ok || got != want {
				t.Fatalf("gauge %s = %v (present %v), census %v", name, got, ok, want)
			}
		}
		b := s.Graph().SharedMemoryBudget()
		for _, g := range []struct {
			name   string
			labels map[string]string
			want   int64
		}{
			{"memtrack_budget_total_bytes", nil, b.Total()},
			{"memtrack_budget_shared_bytes", nil, b.Shared()},
			{"memtrack_budget_reserved_bytes", map[string]string{"consumer": "page_cache"}, b.PageCacheBytes()},
		} {
			if got, ok := e.value(g.name, g.labels); !ok || got != float64(g.want) {
				t.Fatalf("gauge %s{%s} = %v (present %v), budget %d", g.name, seriesKey(g.labels), got, ok, g.want)
			}
		}
		matched = true
	}
	if !matched {
		t.Fatal("the frame census never held still across a publication in 50 attempts")
	}
	redoMatched := false
	for attempt := 0; attempt < 20 && !redoMatched; attempt++ {
		if err := c.Checkpoint.RunOnce(ctx); err != nil {
			t.Fatalf("checkpoint: %v", err)
		}
		p1 := c.WAL.InsertPos()
		st := c.Checkpoint.Stats()
		got, ok := scrape(t, reg).value("store_checkpoint_paged_redo_distance_bytes", nil)
		if p2 := c.WAL.InsertPos(); p1 != p2 {
			continue
		}
		if !ok || got != float64(uint64(p1)-st.RedoLSN) {
			t.Fatalf("redo-distance gauge %v (present %v), WAL insert position %d minus redo point %d = %d", got, ok, p1, st.RedoLSN, uint64(p1)-st.RedoLSN)
		}
		redoMatched = true
	}
	if !redoMatched {
		t.Fatal("the WAL insert position never held still across a checkpoint in 20 attempts")
	}
	env.AddNote(fmt.Sprintf("metrics.families=%d monotone=%d", len(second), monotone))
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// docScope is the sanitized name prefixes of the docs/metrics.md sections
// whose names the document states were checked against the source (rmp task
// 3495): store/*, graph/lpg/paged, internal/memtrack, the MVCC write side and
// the metrics publisher.
var docScope = []string{
	"store_pagecache_", "pagecache_", "store_wal_", "store_checkpoint_", "store_recovery_paged_",
	"store_Open", "store_DB_", "undo_", "memtrack_budget_", "paged_", "lpg_mvcc_", "metrics_publisher_",
}

// knownDocGaps are the exposed storage families docs/metrics.md omits, each
// gated on the rmp task that records it. Empty while the document is complete.
var knownDocGaps = map[string]string{}

// docMetric is one metric name documented in docs/metrics.md.
type docMetric struct {
	raw    string
	re     *regexp.Regexp
	labels []string // sorted label names; nil for an unlabelled series
}

// sanitize maps a metric name onto the Prometheus name grammar exactly as
// internal/metrics/prometheus does.
func sanitize(name string) string {
	var b strings.Builder
	for i, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_', c == ':':
			b.WriteRune(c)
		case c >= '0' && c <= '9':
			if i == 0 {
				b.WriteByte('_')
			}
			b.WriteRune(c)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

var (
	backticked  = regexp.MustCompile("`([^`]+)`")
	placeholder = regexp.MustCompile(`<[^>]+>`)
)

// documentedMetrics parses the metric names of the first column of every
// table of docs/metrics.md: "a.b.c / .d" abbreviates "a.b.c" and "a.b.d"
// (the suffix replaces as many trailing segments as it has), "{l1,l2}" names
// a series' labels and "<x>" one variable segment.
func documentedMetrics(t testing.TB) []docMetric {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "docs", "metrics.md"))
	if err != nil {
		t.Fatalf("read docs/metrics.md: %v", err)
	}
	var out []docMetric
	for _, line := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(line, "| `") {
			continue
		}
		cells := strings.Split(line, "|")
		var base string
		for _, m := range backticked.FindAllStringSubmatch(cells[1], -1) {
			name := m[1]
			var labels []string
			if i := strings.IndexByte(name, '{'); i >= 0 && strings.HasSuffix(name, "}") {
				labels = strings.Split(name[i+1:len(name)-1], ",")
				slices.Sort(labels)
				name = name[:i]
			}
			if suf, ok := strings.CutPrefix(name, "."); ok && base != "" {
				segs, bsegs := strings.Split(suf, "."), strings.Split(base, ".")
				if len(segs) < len(bsegs) {
					name = strings.Join(append(slices.Clone(bsegs[:len(bsegs)-len(segs)]), segs...), ".")
				}
			} else {
				base = name
			}
			var pat strings.Builder
			pat.WriteString("^")
			pieces := placeholder.Split(name, -1)
			for i, p := range pieces {
				if i > 0 {
					pat.WriteString("[a-zA-Z0-9_]+")
				}
				pat.WriteString(regexp.QuoteMeta(sanitize(p)))
			}
			pat.WriteString("$")
			out = append(out, docMetric{raw: m[1], re: regexp.MustCompile(pat.String()), labels: labels})
		}
	}
	if len(out) < 100 {
		t.Fatalf("parsed %d metric names from docs/metrics.md: the table format changed", len(out))
	}
	return out
}

// TestMetricsDocumented: every metric family the storage engine exposes
// during a workload, a checkpoint, a crash and recovery, and a close —
// restricted to the sections of docs/metrics.md whose names the document
// states were verified against the source — is listed in docs/metrics.md
// (or is the .errors sibling of a listed metric), and every series carries
// exactly the label names the document gives it.
func TestMetricsDocumented(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	reg := installRegistry(t)
	docs := documentedMetrics(t)
	s := populate(t, env)
	s.Graph().Components().Publisher.PublishNow()
	s.Crash(storetest.CrashProcess)
	if err := s.Reopen(ctx); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := s.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	e := scrape(t, reg)
	inScope := 0
	for _, name := range slices.Sorted(maps.Keys(e)) {
		if !slices.ContainsFunc(docScope, func(p string) bool { return strings.HasPrefix(name, p) }) {
			continue
		}
		inScope++
		t.Run(name, func(t *testing.T) {
			if ref, gap := knownDocGaps[name]; gap {
				testfw.AwaitsFix(t, ref)
			}
			var doc *docMetric
			for i := range docs {
				if docs[i].re.MatchString(name) || docs[i].re.MatchString(strings.TrimSuffix(name, "_errors")) {
					doc = &docs[i]
					break
				}
			}
			if doc == nil {
				t.Fatalf("exposed family %s (%s) is not listed in docs/metrics.md", name, e[name].typ)
			}
			for _, smp := range e[name].samples {
				var keys []string
				for k := range smp.labels {
					if k != "le" {
						keys = append(keys, k)
					}
				}
				slices.Sort(keys)
				if !slices.Equal(keys, doc.labels) {
					t.Errorf("series %s{%s} carries labels %v; docs/metrics.md lists %s with %v", smp.name, seriesKey(smp.labels), keys, doc.raw, doc.labels)
				}
			}
		})
	}
	if inScope == 0 {
		t.Fatal("the workload exposed no storage-engine family")
	}
	env.AddNote(fmt.Sprintf("metrics.documented inScope=%d docNames=%d", inScope, len(docs)))
}
