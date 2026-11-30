package prometheus

import (
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// Text exposition format 0.0.4 grammar, as far as WriteText uses it.
var (
	typeLine   = regexp.MustCompile(`^# TYPE ([a-zA-Z_:][a-zA-Z0-9_:]*) (counter|gauge|histogram)$`)
	sampleLine = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{(.*)\})? (\S+)$`)
	labelPair  = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\\n]|\\\\|\\"|\\n)*)"`)
)

// validateExposition parses text and fails t on any line that is not a valid
// TYPE comment or sample, on a family declared twice, on a sample whose family
// was not the most recently declared one, and on a duplicated label name.
func validateExposition(t *testing.T, text string) map[string]string {
	t.Helper()
	types := map[string]string{}
	current := ""
	for _, line := range strings.Split(strings.TrimSuffix(text, "\n"), "\n") {
		if m := typeLine.FindStringSubmatch(line); m != nil {
			if _, dup := types[m[1]]; dup {
				t.Errorf("family %s declared twice", m[1])
			}
			types[m[1]] = m[2]
			current = m[1]
			continue
		}
		m := sampleLine.FindStringSubmatch(line)
		if m == nil {
			t.Errorf("invalid exposition line %q", line)
			continue
		}
		name := m[1]
		fam := name
		if types[current] == "histogram" {
			for _, suf := range []string{"_bucket", "_sum", "_count"} {
				if s, ok := strings.CutSuffix(name, suf); ok && s == current {
					fam = s
				}
			}
		}
		if fam != current {
			t.Errorf("sample %q is outside its family block (current %q)", line, current)
		}
		seen := map[string]bool{}
		rest := m[3]
		for rest != "" {
			p := labelPair.FindStringSubmatch(rest)
			if p == nil {
				t.Errorf("invalid label block in %q", line)
				break
			}
			if seen[p[1]] {
				t.Errorf("label %s repeated in %q", p[1], line)
			}
			seen[p[1]] = true
			rest = strings.TrimPrefix(rest[len(p[0]):], ",")
		}
	}
	return types
}

func TestLabelled_ExpositionIsValidAndShared(t *testing.T) {
	t.Parallel()
	r := New()
	run := metrics.NewLabels(metrics.Label{Name: "api", Value: "run"})
	tx := metrics.NewLabels(metrics.Label{Name: "api", Value: "run_in_tx"})
	r.IncCounter("cypher.query.started", 1)
	r.IncCounterLabelled("cypher.query.started", run, 2)
	r.IncCounterLabelled("cypher.query.started", tx, 3)
	r.IncCounterLabelled("cypher.query.started", run, 4) // same series again
	r.SetGaugeLabelled("pool.in_use", run, 7)
	r.ObserveLatencyLabelled("cypher.query.latency", run, 2*time.Millisecond)
	r.ObserveLatency("cypher.query.latency", time.Millisecond)
	r.IncCounterLabelled("empty.labels", metrics.Labels{}, 9)

	var sb strings.Builder
	if err := r.WriteText(&sb); err != nil {
		t.Fatal(err)
	}
	text := sb.String()
	types := validateExposition(t, text)
	for fam, want := range map[string]string{
		"cypher_query_started": "counter", "pool_in_use": "gauge",
		"cypher_query_latency": "histogram", "empty_labels": "counter",
	} {
		if types[fam] != want {
			t.Errorf("family %s TYPE = %q, want %q", fam, types[fam], want)
		}
	}
	for _, want := range []string{
		"cypher_query_started 1\n",
		`cypher_query_started{api="run"} 6` + "\n",
		`cypher_query_started{api="run_in_tx"} 3` + "\n",
		`pool_in_use{api="run"} 7` + "\n",
		`cypher_query_latency_bucket{api="run",le="0.005"} 1` + "\n",
		`cypher_query_latency_bucket{api="run",le="+Inf"} 1` + "\n",
		`cypher_query_latency_count{api="run"} 1` + "\n",
		`cypher_query_latency_count 1` + "\n",
		"empty_labels 9\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("exposition lacks %q:\n%s", want, text)
		}
	}
}

func TestLabelled_HostileLabelsCannotBreakExposition(t *testing.T) {
	t.Parallel()
	r := New()
	hostile := metrics.NewLabels(
		metrics.Label{Name: "le", Value: "0"},
		metrics.Label{Name: "__name__", Value: "forged"},
		metrics.Label{Name: "9bad name", Value: "a\"b\\c\nforged_series 1"},
		metrics.Label{Name: "a.b", Value: "x"},
		metrics.Label{Name: "a_b", Value: "y"},
	)
	r.IncCounterLabelled("c", hostile, 1)
	r.ObserveLatencyLabelled("h", hostile, time.Millisecond)
	var sb strings.Builder
	if err := r.WriteText(&sb); err != nil {
		t.Fatal(err)
	}
	text := sb.String()
	validateExposition(t, text)
	if strings.Contains(text, "\nforged_series 1") {
		t.Errorf("a label value forged a sample line:\n%s", text)
	}
	if strings.Contains(text, `h_bucket{le="0"`) {
		t.Errorf("a caller label forged a histogram bucket bound:\n%s", text)
	}
}

func TestLabelled_ConcurrentEmission(t *testing.T) {
	t.Parallel()
	r := New()
	sets := []metrics.Labels{
		metrics.NewLabels(metrics.Label{Name: "k", Value: "a"}),
		metrics.NewLabels(metrics.Label{Name: "k", Value: "b"}),
	}
	const workers, per = 8, 500
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < per; i++ {
				r.IncCounterLabelled("c", sets[i%2], 1)
			}
		}()
	}
	var sb strings.Builder
	_ = r.WriteText(&sb) // a scrape racing the writers
	wg.Wait()
	sb.Reset()
	if err := r.WriteText(&sb); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"a", "b"} {
		want := `c{k="` + v + `"} 2000`
		if !strings.Contains(sb.String(), want) {
			t.Errorf("lost increments: want %q in\n%s", want, sb.String())
		}
	}
}

func TestLabelled_EstablishedSeriesAllocatesNothing(t *testing.T) {
	r := New()
	ls := metrics.NewLabels(metrics.Label{Name: "api", Value: "run"})
	r.IncCounterLabelled("c", ls, 1)
	r.ObserveLatencyLabelled("h", ls, time.Millisecond)
	if n := testing.AllocsPerRun(200, func() {
		r.IncCounterLabelled("c", ls, 1)
		r.ObserveLatencyLabelled("h", ls, time.Millisecond)
	}); n != 0 {
		t.Errorf("established labelled series allocates %.1f per emission, want 0", n)
	}
}
