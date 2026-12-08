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
	"reflect"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/stats"
	"github.com/FlavioCFOliveira/GoGraph/internal/goldens"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func hist(vals ...int64) *stats.Samples { return stats.FromValues(vals) }

// fixedRecords is one deterministic record set over two rounds: a ">" load
// sequence with a latency set, marked as a fixture build (fixture column
// "yes"), and a parallel block of four Search workers that start together,
// so the union of their measured work is the longest one's.
func fixedRecords() []perf.Record {
	ms := time.Millisecond.Nanoseconds()
	recs := make([]perf.Record, 0, 12)
	run := int64(0)
	at := int64(0) // the run timeline: each record starts where the previous top-level one ended
	for round := range 2 {
		f := int64(round + 1)
		recs = append(recs, perf.Record{Path: "Load", Task: "Load", Unit: "doc", Round: round, RunNum: run, Parent: -1,
			StartNs: at, WindowNs: 10 * ms * f, ElapsedNs: 10 * ms * f, Count: 1000, Fixture: true, AllocMeasured: true, AllocBytes: 4096 * uint64(f), AllocObjects: 10, Latency: hist(5000, 7000, 9000, 120000)})
		run++
		at += 10 * ms * f
		par := run
		recs = append(recs, perf.Record{Path: "Par_4", Task: "Par_4", Unit: "query", Round: round, RunNum: par, Parent: -1,
			StartNs: at, WindowNs: 4 * ms * f, ElapsedNs: 4 * ms * f, Count: 40, Overlap: 0})
		run++
		for w := range 4 {
			recs = append(recs, perf.Record{Path: "Par_4/Search", Task: "Search", Unit: "query", Round: round, RunNum: run, Parent: par,
				Worker: w, StartNs: at, WindowNs: int64(w+1) * ms * f, ElapsedNs: int64(w+1) * ms * f, Count: 10, AllocMeasured: true, AllocBytes: 512, AllocObjects: 4, Overlap: 3})
			run++
		}
		at += 4 * ms * f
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

// TestWallRateOfConcurrentRecords pins the §12 #6 fix: Search's wall rate is
// its count over the union of its four concurrent records (4 ms), not over
// their summed elapsed time (10 ms).
func TestWallRateOfConcurrentRecords(t *testing.T) {
	t.Parallel()
	recs := fixedRecords()[:6] // round 0
	var b bytes.Buffer
	if err := Render(&b, recs, View{Kind: SumByPrefix, Prefix: "Search"}, nil); err != nil {
		t.Fatal(err)
	}
	// 40 queries over the union's 4ms = 10000/s; the median per-record rate is
	// the median of 10000, 5000, 3333.33…, 2500 = 4166.666666666667, written
	// exactly (audit C8).
	if !strings.Contains(b.String(), "10000 query/s") || !strings.Contains(b.String(), "4166.666666666667 query/s") {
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
	if err := reg.Register(&perf.TaskType{Name: "SetGOGC", Unit: "op", Params: []perf.ParamSpec{{Name: "p", Kind: perf.KindInt, Default: "100"}},
		New: func(ps perf.Params) (perf.Task, error) {
			p, _ := ps.Int("p")
			return &setGOGC{p: int(p)}, nil
		}}); err != nil {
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
		"BenchmarkPerf/demo/metric/quality/cliques/round=0\t1\t0.75 modularity\t0.0000001 l1-error",
		"BenchmarkPerf/demo/metric/quality/cliques/round=1\t1\t0.75 modularity\t0.0000001 l1-error",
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
	if err := reg.Register(&perf.TaskType{Name: "SetGOGC", Unit: "op", Params: []perf.ParamSpec{{Name: "p", Kind: perf.KindInt, Default: "100"}},
		New: func(ps perf.Params) (perf.Task, error) {
			p, _ := ps.Int("p")
			return &setGOGC{p: int(p)}, nil
		}}); err != nil {
		t.Fatal(err)
	}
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

// TestWallRateUnionOfConcurrentParents is the regression test of audit C5:
// four concurrent workers each running 100 children of count 1 over [0,
// 100ms] give a wall rate of 400 / 100ms = 4000/s, not 400 / 400ms.
func TestWallRateUnionOfConcurrentParents(t *testing.T) {
	t.Parallel()
	ms := time.Millisecond.Nanoseconds()
	recs := make([]perf.Record, 0, 404)
	run := int64(0)
	for w := range 4 {
		parent := run
		recs = append(recs, perf.Record{Path: "W", Task: "W", Unit: "op", RunNum: run, Parent: -1, Worker: w, ElapsedNs: 100 * ms, Count: 100})
		run++
		for i := range 100 {
			recs = append(recs, perf.Record{Path: "W/X", Task: "X", Unit: "op", RunNum: run, Parent: parent, Worker: w,
				StartNs: int64(i) * ms, WindowNs: ms, ElapsedNs: ms, Count: 1})
			run++
		}
	}
	var b bytes.Buffer
	if err := Render(&b, recs, View{Kind: SumByPrefix, Prefix: "X"}, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b.String(), " 4000 op/s") {
		t.Fatalf("wall rate is not 4000 op/s:\n%s", b.String())
	}
}

// TestRateAndValuesAreWrittenExactly is the regression test of audit C8 and
// C21: a slow record's rate survives in bench.txt and in the view, and a row
// without a latency histogram shows "-" in the latency columns.
func TestRateAndValuesAreWrittenExactly(t *testing.T) {
	t.Parallel()
	rec := perf.Record{Path: "Slow", Task: "Slow", Unit: "op", Parent: -1, Count: 1, ElapsedNs: 2_500_000_000_000}
	line := BenchLine("BenchmarkX", rec.Count, RecordMetrics(&rec))
	f := strings.Fields(line)
	if len(f) < 6 || f[4] != "0.0004" || f[5] != "op/s" {
		t.Fatalf("bench line %q: rate is not exactly 0.0004 op/s", line)
	}
	odd := perf.Record{Path: "Odd", Task: "Odd", Unit: "op", Parent: -1, Count: 3, ElapsedNs: 1_000_000_001}
	f = strings.Fields(BenchLine("BenchmarkX", odd.Count, RecordMetrics(&odd)))
	if v, err := strconv.ParseFloat(f[4], 64); err != nil || v != 3e9/1_000_000_001 {
		t.Fatalf("rate %q, want the exact float64 of 3e9/1000000001", f[4])
	}
	var b bytes.Buffer
	if err := Render(&b, []perf.Record{rec}, View{Kind: All}, nil); err != nil {
		t.Fatal(err)
	}
	rows := strings.Split(b.String(), "\n")
	if !strings.Contains(rows[2], "0.0004 op/s") {
		t.Fatalf("view rate is not exact:\n%s", b.String())
	}
	if cells := strings.Fields(rows[2]); cells[16] != "-" || cells[17] != "-" || cells[18] != "-" || cells[19] != "-" {
		t.Fatalf("latency columns without a histogram must be '-':\n%s", b.String())
	}
}

// TestZeroCountAndZeroElapsedRecordsPoolExactly is the regression test of
// audit C7: records (count 0, 1ms) and (count 10, 10ms) pool to 10 units in
// 11ms: 1.1e6 ns/op and 909.0909… /s; a count-0 record's own line carries
// its elapsed time and no per-unit value.
func TestZeroCountAndZeroElapsedRecordsPoolExactly(t *testing.T) {
	t.Parallel()
	recs := []perf.Record{
		{Path: "Mix", Task: "Mix", Unit: "hit", Count: 0, ElapsedNs: 1_000_000},
		{Path: "Mix", Task: "Mix", Unit: "hit", Count: 10, ElapsedNs: 10_000_000},
		{Path: "Mix", Task: "Mix", Unit: "hit", Count: 5, ElapsedNs: 0},
	}
	iters, m := PooledMetrics(recs)
	want := map[string]float64{"ns/op": 11e6 / 15, "hit/s": 15 * 1e9 / 11e6} // no expected/op: "hit" is not "execution"
	if iters != 15 || len(m) != len(want) {
		t.Fatalf("pooled %d iters %v", iters, m)
	}
	for _, v := range m {
		if w, ok := want[v.Unit]; !ok || v.Value != w {
			t.Fatalf("pooled %s = %v, want %v", v.Unit, v.Value, w)
		}
	}
	if line := BenchLine("BenchmarkMix", 0, RecordMetrics(&recs[0])); line != "BenchmarkMix\t0\t1000000 elapsed-ns" {
		t.Fatalf("count-0 line %q", line)
	}
	if f := strings.Fields(BenchLine("B", 5, RecordMetrics(&recs[2]))); slices.Contains(f, "hit/s") {
		t.Fatalf("a 0 ns record has no rate, got %v", f)
	}
}

// TestPooledLatencyMergesSampleSets is the regression test of audit C6: two
// records of one key with disjoint latency ranges pool to the exact p99 of
// their merged sample set, never to a mean of percentiles.
func TestPooledLatencyMergesSampleSets(t *testing.T) {
	t.Parallel()
	fast, slow := new(stats.Samples), new(stats.Samples)
	for i := range 40 {
		fast.Record(100_000 + int64(i))
		slow.Record(5_000_000 + int64(i))
	}
	merged := new(stats.Samples)
	merged.Merge(fast)
	merged.Merge(slow)
	recs := []perf.Record{
		{Path: "H", Task: "H", Unit: "op", Count: 40, ElapsedNs: 4e6, Latency: fast},
		{Path: "H", Task: "H", Unit: "op", Count: 40, ElapsedNs: 2e8, Latency: slow},
	}
	_, m := PooledMetrics(recs)
	for _, v := range m {
		if v.Unit == "p99-ns" && v.Value != 5_000_039 {
			t.Fatalf("pooled p99 %v, want the merged set's exact 5000039 (rank 80 of 80)", v.Value)
		}
		if v.Unit == "p50-ns" && v.Value != 100_039 {
			t.Fatalf("pooled p50 %v, want the merged set's exact 100039 (rank 40 of 80)", v.Value)
		}
	}
}

// TestRecordStreamRoundTrip pins that records.jsonl carries every Record
// field and the complete latency sample set (audit C18): ReadStream restores
// exactly what was emitted, an untimed record included.
func TestRecordStreamRoundTrip(t *testing.T) {
	t.Parallel()
	h := new(stats.Samples)
	for i := range 1000 {
		h.Record(int64((i*7919)%1000*(i%1000)) + 3)
	}
	recs := []perf.Record{
		{Path: "A/B", Task: "B", Unit: "op", Round: 2, RunNum: 7, Parent: 3, Worker: 5, OriginNs: 11, StartNs: 13, WindowNs: 29,
			ElapsedNs: 17, Count: 19, Background: 4, Expected: 23, Digest: 0xdeadbeefcafe, AllocMeasured: true, AllocBytes: 31,
			AllocObjects: 37, GCCycles: 41, Overlap: 43, PaceStarts: 47, PaceLateNs: 53, PaceLateMaxNs: 59, PaceSlackNs: 61,
			PaceLateStarts: 2, Latency: h, LatencyEvery: 3, Variable: true, Fixture: true, Disabled: true},
		{Path: "C", Task: "C", Unit: "doc", Parent: -1, Count: 0, ElapsedNs: 0, Digest: 0},
		{Path: "U", Task: "U", Unit: "", Parent: -1, Count: 0, Digest: 9, PaceStarts: 4, AllocMeasured: true, AllocBytes: 8, Untimed: true},
	}
	var b []byte
	for i := range recs {
		b = appendRecordJSON(b, &recs[i], 0)
	}
	st, err := ReadStream(bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Records) != 3 {
		t.Fatalf("%d records", len(st.Records))
	}
	got := st.Records[0]
	if !slices.Equal(got.Latency.Values(), h.Values()) || got.Latency.Sum() != h.Sum() || got.Latency.Min() != h.Min() || got.Latency.Max() != h.Max() {
		t.Fatal("latency sample set not restored exactly")
	}
	line := string(appendRecordJSON(nil, &recs[0], 0))
	got.Latency, recs[0].Latency = nil, nil
	if got != recs[0] || st.Records[1] != recs[1] || st.Records[2] != recs[2] {
		t.Fatalf("round trip:\n got %+v\nwant %+v", st.Records, recs)
	}
	if u := string(appendRecordJSON(nil, &recs[2], 0)); !strings.Contains(u, `"untimed":true`) || strings.Contains(u, "_ns") {
		t.Fatalf("untimed record line carries timing fields: %s", u)
	}
	// Every exported Record field must be written: a new field without an
	// output fails here.
	rt := reflect.TypeFor[perf.Record]()
	for i := range rt.NumField() {
		f := rt.Field(i)
		if f.Name == "Latency" || f.Name == "AllocMeasured" || f.Name == "Variable" || f.Name == "Untimed" {
			continue
		}
		key := map[string]string{"RunNum": "run", "Path": "path", "Task": "task", "Unit": "unit", "LatencyEvery": "every"}[f.Name]
		if key == "" {
			key = snake(f.Name)
		}
		if !strings.Contains(line, `"`+key+`"`) {
			t.Errorf("records.jsonl has no %q for Record.%s", key, f.Name)
		}
	}
}

// snake converts a Go field name to the records.jsonl key: OriginNs ->
// origin_ns, PaceLateMaxNs -> pace_late_max_ns, GCCycles -> gc_cycles.
func snake(s string) string {
	var b strings.Builder
	rs := []rune(s)
	for i, r := range rs {
		if unicode.IsUpper(r) && i > 0 && (unicode.IsLower(rs[i-1]) || (i+1 < len(rs) && unicode.IsLower(rs[i+1]))) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

// setGOGC changes the GC percentage in Do, as a task under test could.
type setGOGC struct{ p int }

func (*setGOGC) Setup(context.Context, *perf.RunContext) error { return nil }
func (s *setGOGC) Do(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
	debug.SetGCPercent(s.p)
	return perf.Result{Count: 1}, nil
}
func (*setGOGC) Teardown(context.Context, *perf.RunContext, perf.Result) error { return nil }

// TestHeaderProvenanceClockAndRuntime is the regression test of audit C14,
// C15, C20, R6 and R7: the header carries the measured clock resolution, the
// latency error bound, the load average at the start and at the close, and
// the effective GOGC at both ends, so a task that changes it is visible.
func TestHeaderProvenanceClockAndRuntime(t *testing.T) { //nolint:paralleltest // changes the process's GC percentage
	before := EffectiveGOGC()
	defer func() {
		p, _ := strconv.Atoi(before)
		debug.SetGCPercent(p)
	}()
	dir := t.TempDir()
	s := runSink(t, dir, "---\nSetGOGC(p: 37)\n")
	h := s.Header()
	if h.ClockResNs <= 0 || h.ClockReadNs <= 0 {
		t.Fatalf("clock resolution %d ns, read %v ns: want both > 0", h.ClockResNs, h.ClockReadNs)
	}
	if h.LatencyError != 0 {
		t.Fatalf("latency_rel_error %v, want 0: every quantile is exact", h.LatencyError)
	}
	if h.GOGC != before || h.GOGCEnd != "37" {
		t.Fatalf("gogc %q -> %q, want %q -> \"37\"", h.GOGC, h.GOGCEnd, before)
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		if len(h.LoadAvgStart) != 3 || len(h.LoadAvgEnd) != 3 {
			t.Fatalf("load average start %v end %v, want three values each", h.LoadAvgStart, h.LoadAvgEnd)
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, BenchFile)) //nolint:gosec // G304: the test's own temporary directory
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"clock-resolution-ns: " + strconv.FormatInt(h.ClockResNs, 10), "latency-rel-error: 0"} {
		if !bytes.Contains(b, []byte(want+"\n")) {
			t.Errorf("bench.txt lacks %q", want)
		}
	}
}

// TestCommitWithoutBuildInfo is the regression test of audit C15: without
// VCS build settings (go run), the commit and dirty state come from git in
// the working tree, and outside a git tree the dirty state is null, never a
// guessed false.
func TestCommitWithoutBuildInfo(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skipf("environment precondition: no git: %v", err)
	}
	rev, dirty, src := commitOf(nil, ".")
	if src != "git" || len(rev) < 40 || dirty == nil {
		t.Fatalf("inside the tree: commit %q dirty %v source %q, want a git revision and a known dirty state", rev, dirty, src)
	}
	rev, dirty, src = commitOf(nil, t.TempDir())
	if rev != "unknown" || dirty != nil || src != "unknown" {
		t.Fatalf("outside a tree: commit %q dirty %v source %q, want unknown and null", rev, dirty, src)
	}
	b, err := json.Marshal(Header{})
	if err != nil || !bytes.Contains(b, []byte(`"dirty":null`)) {
		t.Fatalf("unknown dirty state must marshal as null: %s", b)
	}
	tr := "true"
	rev, dirty, src = commitOf([]debug.BuildSetting{{Key: "vcs.revision", Value: "abc"}, {Key: "vcs.modified", Value: tr}}, ".")
	if rev != "abc" || dirty == nil || !*dirty || src != "buildinfo" {
		t.Fatalf("build settings: commit %q dirty %v source %q", rev, dirty, src)
	}
}

// TestTickLimitedRecordsAreFlagged is the regression test of audit C14: a
// record whose ElapsedNs is under TickLimit clock ticks is flagged.
func TestTickLimitedRecordsAreFlagged(t *testing.T) {
	t.Parallel()
	short := perf.Record{Path: "N", Task: "N", Unit: "op", Parent: -1, Count: 1, ElapsedNs: 41}
	long := perf.Record{Path: "N", Task: "N", Unit: "op", Parent: -1, Count: 1, ElapsedNs: 4167}
	if !bytes.Contains(appendRecordJSON(nil, &short, 41), []byte(`"tick_limited":true`)) {
		t.Fatal("a 41 ns record at a 41 ns resolution is not flagged")
	}
	if bytes.Contains(appendRecordJSON(nil, &long, 41), []byte(`"tick_limited"`)) {
		t.Fatal("a 4167 ns record at a 41 ns resolution is flagged")
	}
}
