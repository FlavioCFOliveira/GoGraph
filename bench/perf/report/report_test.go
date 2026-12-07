package report

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/stats"
	"github.com/FlavioCFOliveira/GoGraph/internal/goldens"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func hist(vals ...int64) *stats.Histogram {
	h := new(stats.Histogram)
	for _, v := range vals {
		h.Record(v)
	}
	return h
}

// fixedRecords is one deterministic record set over two rounds: a ">" load
// sequence with a latency histogram, and a parallel block of four Search
// workers whose wall rate comes from the block's own record.
func fixedRecords() []perf.Record {
	ms := time.Millisecond.Nanoseconds()
	recs := make([]perf.Record, 0, 12)
	run := int64(0)
	for round := range 2 {
		f := int64(round + 1)
		recs = append(recs, perf.Record{Path: "Load", Task: "Load", Unit: "doc", Round: round, RunNum: run, Parent: -1,
			ElapsedNs: 10 * ms * f, Count: 1000, AllocBytes: 4096 * uint64(f), AllocObjects: 10, Latency: hist(5000, 7000, 9000, 120000)})
		run++
		par := run
		recs = append(recs, perf.Record{Path: "Par_4", Task: "Par_4", Unit: "query", Round: round, RunNum: par, Parent: -1,
			ElapsedNs: 4 * ms * f, Count: 40, Overlap: 0})
		run++
		for w := range 4 {
			recs = append(recs, perf.Record{Path: "Par_4/Search", Task: "Search", Unit: "query", Round: round, RunNum: run, Parent: par,
				Worker: w, StartNs: int64(w) * 1000, ElapsedNs: int64(w+1) * ms * f, Count: 10, AllocBytes: 512, AllocObjects: 4, Overlap: 3})
			run++
		}
	}
	return recs
}

var fixedProps = []perf.Property{
	{Name: "seed", Values: []string{"1"}, Set: true},
	{Name: "workers", Column: "w", Values: []string{"4", "8"}, Set: true},
}

func TestViewsGolden(t *testing.T) {
	t.Parallel()
	recs := fixedRecords()
	for _, c := range []struct {
		file string
		v    View
	}{
		{"rep_all", View{Kind: All}},
		{"rep_sum_by_name", View{Kind: SumByName}},
		{"rep_sum_by_name_round", View{Kind: SumByNameRound}},
		{"rep_sum_by_pref", View{Kind: SumByPrefix, Prefix: "Sea"}},
		{"rep_sum_by_pref_round", View{Kind: SumByPrefixRound, Prefix: "Sea"}},
		{"rep_select_by_pref", View{Kind: SelectByPrefix, Prefix: "Par"}},
	} {
		t.Run(c.file, func(t *testing.T) {
			t.Parallel()
			var b bytes.Buffer
			if err := Render(&b, recs, c.v, fixedProps); err != nil {
				t.Fatal(err)
			}
			goldens.Assert(t, "testdata/"+c.file+".golden", b.Bytes())
		})
	}
}

// TestWallRateUsesTheEnclosingRecord pins the §12 #6 fix: Search's wall rate
// is its count over the block's elapsed time, not over its summed elapsed.
func TestWallRateUsesTheEnclosingRecord(t *testing.T) {
	t.Parallel()
	recs := fixedRecords()[:6] // round 0
	var b bytes.Buffer
	if err := Render(&b, recs, View{Kind: SumByPrefix, Prefix: "Search"}, nil); err != nil {
		t.Fatal(err)
	}
	// 40 queries over the block's 4ms = 10000/s; the median per-record rate is
	// 10/2.5ms = 4000/s (median of 10000, 5000, 3333.3, 2500 = 4166.7).
	if !strings.Contains(b.String(), "10000.0 query/s") || !strings.Contains(b.String(), "4166.7 query/s") {
		t.Fatalf("wall or median rate wrong:\n%s", b.String())
	}
}

// runSink runs src through the engine into a Sink in dir.
func runSink(t *testing.T, dir, src string) *Sink {
	t.Helper()
	reg := perf.NewRegistry()
	if err := Register(reg); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterProperty(perf.ParamSpec{Name: "fsync.latency", Kind: perf.KindBool, Default: "false"}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(&perf.TaskType{Name: "Work", Unit: "item", New: func(perf.Params) (perf.Task, error) { return &work{}, nil }}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register(&perf.TaskType{Name: "Score", Unit: "score", New: func(perf.Params) (perf.Task, error) { return &score{}, nil }}); err != nil {
		t.Fatal(err)
	}
	sc, err := script.Parse("demo.bench", strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	p, err := perf.Bind(sc, reg)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	s, err := NewSink(&Options{Dir: dir, Script: sc, Source: []byte(src), Plan: p, DataDir: t.TempDir(), Stdout: &out})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "script:") || !strings.Contains(out.String(), "---\n") {
		t.Fatalf("printed header:\n%s", out.String())
	}
	var e perf.Engine
	runErr := e.Run(context.Background(), p, s)
	status := StatusOK
	if runErr != nil {
		status = StatusFailed
	}
	if err := errors.Join(runErr, s.Close(status, runErr)); err != nil {
		t.Fatal(err)
	}
	return s
}

type work struct{}

func (*work) Setup(context.Context, *perf.RunContext) error { return nil }
func (*work) Do(_ context.Context, _ *perf.RunContext, w perf.Worker) (perf.Result, error) {
	buf := make([]byte, 64) // a few allocations to report
	return perf.Result{Count: int64(len(buf) / 8), Digest: uint64(w.Index)}, nil
}
func (*work) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

const demo = "seed = 3\nworkers = sweep(w: 2, 4)\n---\n" +
	"{ \"Warm\" Work } : 3\nClearStats\n" +
	"{ \"R\" { \"Load\" Work > : 20 [ { \"Q\" Work } : 5 ] : ${workers} NewRound } : 2\n" +
	"RepSumByName\nRepSumByPrefRound(prefix: \"Q\")\n"

var (
	configLine = regexp.MustCompile(`^[a-z][^\sA-Z]*: \S.*$`)
	benchLine  = regexp.MustCompile(`^Benchmark\S+\t[1-9]\d*(\t[-+0-9.eE]+ \S+)+$`)
)

func TestBenchFileMatchesTheGoBenchmarkGrammar(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runSink(t, dir, demo)
	f, err := os.Open(filepath.Join(dir, BenchFile)) //nolint:gosec // G304: the test's own temporary directory
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	var benches int
	for sc.Scan() {
		l := sc.Text()
		switch {
		case benchLine.MatchString(l):
			benches++
			if !strings.Contains(l, "/round=") || !strings.Contains(l, "/w=") || !strings.Contains(l, "ns/op") {
				t.Fatalf("benchmark line lacks round, sweep column or ns/op: %q", l)
			}
		case configLine.MatchString(l):
		default:
			t.Fatalf("line matches neither the configuration nor the benchmark grammar: %q", l)
		}
	}
	// Warm-up records are cleared: R, 2 Load, 2 Par, 2+4 Q sequences and
	// their 30 Work executions.
	if want := 1 + 2 + 2 + 6 + 30; benches != want {
		t.Fatalf("%d benchmark lines, want %d", benches, want)
	}
	t.Run("benchstat", func(t *testing.T) {
		bin, err := exec.LookPath("benchstat")
		if err != nil {
			t.Skip("benchstat is not installed (sanctioned precondition skip)")
		}
		cmd := exec.Command(bin, filepath.Join(dir, BenchFile)) //nolint:gosec // G204: test runs the benchstat binary found in PATH
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil || stderr.Len() > 0 || bytes.Contains(bytes.ToLower(out), []byte("warning")) {
			t.Fatalf("benchstat: %v\nstderr: %s\nstdout: %s", err, stderr.String(), out)
		}
		if !bytes.Contains(out, []byte("Perf/demo/R/round=0/w=2")) {
			t.Fatalf("benchstat output lacks the benchmark:\n%s", out)
		}
	})
}

func TestHeaderHasEveryKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := runSink(t, dir, "seed = 9\nfsync.latency = true\n---\nWork\n")
	b, err := os.ReadFile(filepath.Join(dir, HeaderFile)) //nolint:gosec // G304: the test's own temporary directory
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range HeaderKeys {
		if _, ok := m[k]; !ok {
			t.Errorf("header.json lacks %q", k)
		}
	}
	h := s.Header()
	if h.Status != string(StatusOK) || h.ScriptSHA256 == "" || !strings.Contains(h.Tree, "Work") ||
		!strings.Contains(h.FsyncLatency, "fsync.latency=true") || h.GOMAXPROCS < 1 || h.OutDir.FSID == "" {
		t.Fatalf("header %+v", h)
	}
}

func TestRecordStreamAndReport(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runSink(t, dir, demo)
	f, err := os.Open(filepath.Join(dir, RecordsFile)) //nolint:gosec // G304: the test's own temporary directory
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	types := map[string]int{}
	sc := bufio.NewScanner(f)
	var last map[string]any
	for sc.Scan() {
		last = nil
		if err := json.Unmarshal(sc.Bytes(), &last); err != nil {
			t.Fatalf("invalid JSON line %q: %v", sc.Text(), err)
		}
		typ, _ := last["type"].(string)
		types[typ]++
	}
	// 4 warm-up + 41 measured records, one clear, one end.
	if types["record"] != 45 || types["clear"] != 1 || types["end"] != 1 || last["status"] != "ok" {
		t.Fatalf("record stream types %v, last %v", types, last)
	}
	rep, err := os.ReadFile(filepath.Join(dir, ReportFile)) //nolint:gosec // G304: the test's own temporary directory
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"RepSumByName (", `RepSumByPrefRound("Q")`, AllocNote, "item/s"} {
		if !bytes.Contains(rep, []byte(want)) {
			t.Errorf("report.txt lacks %q:\n%s", want, rep)
		}
	}
	if _, err := NewSink(&Options{Dir: dir}); err == nil {
		t.Fatal("NewSink reused a directory that holds a run")
	}
}

// score adds one metric per round and checks AddMetric's refusals.
type score struct{}

func (*score) Setup(context.Context, *perf.RunContext) error { return nil }
func (*score) Do(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
	m := Metric{Name: "quality/cliques", Round: rc.Round(), Values: []MetricValue{{0.75, "modularity"}, {1e-7, "l1-error"}}}
	if err := AddMetric(rc, m); err != nil {
		return perf.Result{}, err
	}
	if err := AddMetric(rc, m); !errors.Is(err, ErrDuplicateMetric) {
		return perf.Result{}, fmt.Errorf("duplicate metric: %w", err)
	}
	for _, bad := range []Metric{
		{Name: "a b", Values: []MetricValue{{1, "u"}}},
		{Name: "a", Values: []MetricValue{{math.NaN(), "u"}}},
		{Name: "a", Values: []MetricValue{{1, "u v"}}},
		{Name: "a"},
	} {
		if err := AddMetric(rc, bad); !errors.Is(err, ErrInvalidMetric) {
			return perf.Result{}, fmt.Errorf("invalid metric %+v: %w", bad, err)
		}
	}
	return perf.Result{Count: 1}, nil
}
func (*score) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

// TestMetricsInBenchFile: metrics added through AddMetric survive ClearStats
// and follow the record lines in bench.txt as benchmark lines with their own
// units, which benchstat reads without a warning; records.jsonl carries one
// metric line each.
func TestMetricsInBenchFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	runSink(t, dir, "seed = 3\n---\n{ \"R\" Score Work NewRound } : 2\nClearStats\nWork\n")
	b, err := os.ReadFile(filepath.Join(dir, BenchFile)) //nolint:gosec // G304: the test's own temporary directory
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for l := range strings.SplitSeq(strings.TrimSpace(string(b)), "\n") {
		if strings.HasPrefix(l, "Benchmark") {
			if !benchLine.MatchString(l) {
				t.Fatalf("not a benchmark line: %q", l)
			}
			lines = append(lines, l)
		}
	}
	want := []string{
		"BenchmarkPerf/demo/metric/quality/cliques/round=0\t1\t0.75 modularity\t1e-07 l1-error",
		"BenchmarkPerf/demo/metric/quality/cliques/round=1\t1\t0.75 modularity\t1e-07 l1-error",
	}
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "BenchmarkPerf/demo/Work/round=2\t") || lines[1] != want[0] || lines[2] != want[1] {
		t.Fatalf("benchmark lines:\n%s", strings.Join(lines, "\n"))
	}
	rb, err := os.ReadFile(filepath.Join(dir, RecordsFile)) //nolint:gosec // G304: the test's own temporary directory
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(rb), `{"type":"metric","name":"quality/cliques","round":`); n != 2 {
		t.Fatalf("%d metric lines in records.jsonl:\n%s", n, rb)
	}
	bin, err := exec.LookPath("benchstat")
	if err != nil {
		t.Skip("benchstat is not installed (sanctioned precondition skip)")
	}
	cmd := exec.Command(bin, filepath.Join(dir, BenchFile)) //nolint:gosec // G204: test runs the benchstat binary found in PATH
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || stderr.Len() > 0 || bytes.Contains(bytes.ToLower(out), []byte("warning")) {
		t.Fatalf("benchstat: %v\nstderr: %s\nstdout: %s", err, stderr.String(), out)
	}
	if !bytes.Contains(out, []byte("modularity")) || !bytes.Contains(out, []byte("l1-error")) {
		t.Fatalf("benchstat output lacks the metric units:\n%s", out)
	}
}

// TestAddMetricNeedsReportSink: AddMetric on a run without a report sink
// fails with ErrNoReportSink.
func TestAddMetricNeedsReportSink(t *testing.T) {
	t.Parallel()
	reg := perf.NewRegistry()
	if err := reg.Register(&perf.TaskType{Name: "Score", Unit: "score", New: func(perf.Params) (perf.Task, error) { return &score{}, nil }}); err != nil {
		t.Fatal(err)
	}
	sc, err := script.Parse("t.bench", strings.NewReader("Score\n"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := perf.Bind(sc, reg)
	if err != nil {
		t.Fatal(err)
	}
	var e perf.Engine
	if err := e.Run(context.Background(), p, nopSink{}); !errors.Is(err, ErrNoReportSink) {
		t.Fatalf("Run = %v, want ErrNoReportSink", err)
	}
}

type nopSink struct{}

func (nopSink) Emit(perf.Record) error { return nil }
func (nopSink) ClearStats() error      { return nil }
