package observability_test

// The metrics backend is process-global, so no test here runs in parallel:
// two overlapping runs would install their backends over each other.

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

const scripts = "../../scripts/observability/"

// run runs a script through gograph-bench run and returns its exit code and
// stderr.
func run(t *testing.T, script string, sets ...string) (int, string) {
	t.Helper()
	args := make([]string, 0, 6+2*len(sets))
	args = append(args, "run", "-data", t.TempDir(), "-out", filepath.Join(testbin.TempDir(t), "out"))
	for _, s := range sets {
		args = append(args, "-set", s)
	}
	args = append(args, script)
	var stdout, stderr bytes.Buffer
	code := cli.Main(context.Background(), args, &stdout, &stderr)
	return code, stderr.String()
}

// writeScript writes src to a fresh script file and returns its path.
func writeScript(t *testing.T, src string) string {
	t.Helper()
	path := filepath.Join(testbin.TempDir(t), "s.bench")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// checkCounts returns the counts of the MetricsCheck records of a run.
func checkCounts(t *testing.T, out string) []int64 {
	t.Helper()
	recs, err := perftest.ReadRecords(out)
	if err != nil {
		t.Fatal(err)
	}
	var counts []int64
	for _, r := range recs {
		if r.Type == "record" && strings.Contains(r.Path, "MetricsCheck(") {
			counts = append(counts, r.Count)
		}
	}
	return counts
}

// TestScripts runs every shipped script at scale tiny under each backend it
// supports, twice: both runs must succeed (every execution verified), do
// identical work with identical digests, every MetricsEmitOp and MetricsScrape
// record must carry a non-zero digest, and — under prometheus — every
// MetricsCheck must have verified a non-zero number of executions; under noop
// it verifies none.
func TestScripts(t *testing.T) {
	cases := []struct {
		script, backend string
		checks          bool
	}{
		{"cypher.bench", "noop", true},
		{"cypher.bench", "prometheus", true},
		{"emit.bench", "noop", true},
		{"emit.bench", "prometheus", true},
		{"scrape.bench", "prometheus", false},
	}
	for _, c := range cases {
		t.Run(strings.TrimSuffix(c.script, ".bench")+"/"+c.backend, func(t *testing.T) {
			path := scripts + c.script
			set := []string{"scale=tiny", "metrics.backend=" + c.backend}
			a := perftest.Run(t, path, set...)
			b := perftest.Run(t, path, set...)
			perftest.RequireIdenticalWork(t, a, b)
			requireOpDigests(t, a)
			counts := checkCounts(t, a)
			if c.checks && len(counts) == 0 {
				t.Fatal("no MetricsCheck record")
			}
			for _, n := range counts {
				if (c.backend == "prometheus") != (n > 0) {
					t.Fatalf("MetricsCheck verified %d executions under %s", n, c.backend)
				}
			}
		})
	}
}

// TestBackendFailsAtBind: the backend is set only in the header, to one
// known value, for a script that runs MetricsBackend. A body that tries to
// set it (as a task parameter or a property line), a sweep, an unknown value
// (in the header or through -set), and a set backend without MetricsBackend
// exit with the usage code before any task runs.
func TestBackendFailsAtBind(t *testing.T) {
	cases := []struct {
		name, src, want string
		sets            []string
	}{
		{"task parameter", "seed = 1\n---\nMetricsBackend(backend: \"prometheus\")\n", "unknown parameter", nil},
		{"property line", "seed = 1\n---\nMetricsBackend\nmetrics.backend = prometheus\n", "", nil},
		{"sweep", "seed = 1\nmetrics.backend = sweep(b: noop, prometheus)\n---\nMetricsBackend\n", "cannot be swept", nil},
		{"unknown", "seed = 1\nmetrics.backend = statsd\n---\nMetricsBackend\n", `"statsd" is not a backend`, nil},
		{"unknown by -set", "seed = 1\n---\nMetricsBackend\n", `"statsd" is not a backend`, []string{"metrics.backend=statsd"}},
		{"sweep by -set", "seed = 1\n---\nMetricsBackend\n", "cannot be swept", []string{"metrics.backend=sweep(b: noop, prometheus)"}},
		{"no MetricsBackend", "seed = 1\nmetrics.backend = prometheus\n---\nMetricsScrape\n", "runs no MetricsBackend task", nil},
		{"no MetricsBackend by -set", "seed = 1\n---\nMetricsScrape\n", "runs no MetricsBackend task", []string{"metrics.backend=noop"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, stderr := run(t, writeScript(t, c.src), c.sets...)
			if code != cli.ExitUsage || !strings.Contains(stderr, c.want) {
				t.Fatalf("exit %d, want %d with %q:\n%s", code, cli.ExitUsage, c.want, stderr)
			}
			if strings.Contains(stderr, "failed in") {
				t.Fatalf("a task ran:\n%s", stderr)
			}
		})
	}
}

// TestBackendNeededAtRun: MetricsScrape under noop, and MetricsScrape with no
// backend installed, fail the run before any measured task.
func TestBackendNeededAtRun(t *testing.T) {
	cases := []struct {
		name, src, want string
	}{
		{"scrape under noop", "seed = 1\n---\nMetricsBackend\nMetricsScrape\n", "needs prometheus"},
		{"no backend", "seed = 1\n---\nMetricsScrape\n", "run MetricsBackend first"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, stderr := run(t, writeScript(t, c.src))
			if code != cli.ExitFailure || !strings.Contains(stderr, c.want) {
				t.Fatalf("exit %d, want %d with %q:\n%s", code, cli.ExitFailure, c.want, stderr)
			}
		})
	}
}

// TestCheckDetectsMismatch: MetricsCheck fails when the counter delta does
// not equal the executions of the named task, so a passing check is evidence.
func TestCheckDetectsMismatch(t *testing.T) {
	const src = `seed = 1
metrics.backend = prometheus
---
MetricsBackend
MetricsEmitFixture
MetricsMark(counters: "bench.contention.ops", task: "MetricsEmitFixture")
{ MetricsEmitOp } : 3
MetricsCheck(counters: "bench.contention.ops", task: "MetricsEmitFixture")
`
	code, stderr := run(t, writeScript(t, src))
	if code != cli.ExitFailure || !strings.Contains(stderr, "grew by 3, but 0 MetricsEmitFixture executions") {
		t.Fatalf("exit %d, want %d with a mismatch:\n%s", code, cli.ExitFailure, stderr)
	}
}

// requireOpDigests fails unless every MetricsEmitOp and MetricsScrape record
// of the run in out carries a non-zero digest.
func requireOpDigests(t *testing.T, out string) {
	t.Helper()
	recs, err := perftest.ReadRecords(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if !strings.HasSuffix(r.Path, "/MetricsEmitOp") && !strings.HasSuffix(r.Path, "/MetricsScrape") {
			continue
		}
		if strings.Trim(r.Digest, "0x") == "" {
			t.Fatalf("%s (round %d, worker %d): zero digest", r.Path, r.Round, r.Worker)
		}
	}
}
