package report

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/stats"
)

// Regression tests of the final verification audit of the report outputs
// (rmp #3284). Each oracle case is the shape the audit's harness measured
// (scratchpad final-audit s1, s2, s5, s8) with its known work; each test
// fails on the behaviour the audit found and passes on the corrected one.

// renderRows renders view v of recs and returns its data lines split into
// cells (two spaces or more separate cells; a cell never holds two spaces).
func renderRows(t *testing.T, recs []perf.Record, v View) map[string][]string {
	t.Helper()
	var b bytes.Buffer
	if err := Render(&b, recs, v, nil); err != nil {
		t.Fatal(err)
	}
	rows := map[string][]string{}
	lines := strings.Split(b.String(), "\n")
	for _, l := range lines[2:] {
		if l == "" || strings.HasPrefix(l, "note:") {
			continue
		}
		var cells []string
		for c := range strings.SplitSeq(strings.TrimSpace(l), "  ") {
			if c = strings.TrimSpace(c); c != "" {
				cells = append(cells, c)
			}
		}
		rows[cells[0]] = cells
	}
	return rows
}

// Column indexes of a view line (cells split as renderRows does).
const (
	colCount    = 4
	colRate     = 7
	colWall     = 8
	colMean     = 9
	colP50      = 13
	colLatN     = 17
	colBop      = 18
	colLate     = 22
	rowsColumns = 23
)

// serialSeq builds the records of a serial sequence "S" whose n children of
// elapsed el ns each start gap ns apart (Setup time between them), as the
// engine emits them: children first, contiguous; the parent's window from
// the first Do start to the last Do end, its elapsed their sum.
func serialSeq(path, child string, n int, el, gap int64) []perf.Record {
	recs := make([]perf.Record, 0, n+1)
	for i := range n {
		recs = append(recs, perf.Record{Path: path + "/" + child, Task: child, Unit: "op", RunNum: int64(i + 1), Parent: 0,
			StartNs: int64(i) * (el + gap), WindowNs: el, ElapsedNs: el, Count: 1})
	}
	last := int64(n-1)*(el+gap) + el
	return append(recs, perf.Record{Path: path, Task: path, Unit: "op", RunNum: 0, Parent: -1,
		WindowNs: last, ElapsedNs: int64(n) * el, Count: int64(n)})
}

// TestWallRateUsesTheRowsOwnRecords covers D3 (audit s1: the children of a
// sequence whose Setup took 2 ms each showed a wall rate over the parent's
// span, 476 op/s, instead of 9,991.7 op/s): a row's wall rate is its count
// over the union of its own records' measured work.
func TestWallRateUsesTheRowsOwnRecords(t *testing.T) {
	t.Parallel()
	recs := serialSeq("SeqSetup", "OSpin", 20, 100_000, 2_000_000)
	rows := renderRows(t, recs, View{Kind: SumByName})
	if got := rows["SeqSetup/OSpin"][colWall]; got != "10000 op/s" {
		t.Fatalf("child wall rate %q, want 20 / 2 ms = 10000 op/s", got)
	}
	if got := rows["SeqSetup"][colWall]; got != "10000 op/s" {
		t.Fatalf("parent wall rate %q, want 20 / its elapsed 2 ms", got)
	}
}

// TestViewsKeyRowsByPathAndExcludeDisabledRates covers the report half of D4
// (audit s5: two "Seq_10/OSpin(ns: 200000)" rows merged into one of 400,179
// ns/op): rows are keyed and labelled by record path, and a disabled item's
// row shows no rate.
func TestViewsKeyRowsByPathAndExcludeDisabledRates(t *testing.T) {
	t.Parallel()
	a := serialSeq("Seq_10", "-OSpin", 10, 200_000, 0)
	for i := range a {
		if a[i].Task == "-OSpin" {
			a[i].Disabled, a[i].Count = true, 0
		} else {
			a[i].Count = 0
		}
	}
	b := serialSeq("Seq_10#2", "OSpin", 10, 200_000, 0)
	for i := range b {
		b[i].RunNum += 100
		if b[i].Parent >= 0 {
			b[i].Parent = 100
		}
		b[i].StartNs += 10_000_000
	}
	rows := renderRows(t, slices.Concat(a, b), View{Kind: SumByName})
	if len(rows) != 4 {
		t.Fatalf("%d rows, want one per path (4): %v", len(rows), rows)
	}
	if r := rows["Seq_10/-OSpin"]; r[colRate] != "-" || r[colWall] != "-" || r[colCount] != "0" {
		t.Fatalf("disabled row %v: rate and wall rate must be '-'", r)
	}
	if r := rows["Seq_10#2/OSpin"]; r[colCount] != "10" || r[colMean] != "200µs" || r[colWall] != "5000 op/s" {
		t.Fatalf("enabled row %v: want 10 ops of 200µs, 5000 op/s", r)
	}
}

// TestMixedUnitSequencesCarryNoCount covers D5 (audit s5 "Mix": 2,006 "op" =
// 2,000 op + 6 row): a mixed-unit record shows no count and no rate, and its
// bench.txt line carries its elapsed time only.
func TestMixedUnitSequencesCarryNoCount(t *testing.T) {
	t.Parallel()
	mix := perf.Record{Path: "Mix", Task: "Mix", Unit: "", Parent: -1, WindowNs: 200_000, ElapsedNs: 200_000}
	r := renderRows(t, []perf.Record{mix}, View{Kind: All})["Mix"]
	if r[colCount] != "-" || r[colRate] != "-" || r[colWall] != "-" {
		t.Fatalf("mixed row %v: count, rate and wall rate must be '-'", r)
	}
	if line := BenchLine("BenchmarkMix", mix.Count, RecordMetrics(&mix)); line != "BenchmarkMix\t0\t200000 elapsed-ns" {
		t.Fatalf("mixed bench line %q", line)
	}
}

// TestUntimedRecordsCarryNoTimings covers D7 (audit s8: alloc.exact roughly
// doubled timings that were still emitted): an untimed record has no timing
// in records.jsonl, bench.txt or the views, and keeps its allocation.
func TestUntimedRecordsCarryNoTimings(t *testing.T) {
	t.Parallel()
	rec := perf.Record{Path: "A", Task: "A", Unit: "op", Parent: -1, Count: 5000, Untimed: true,
		AllocMeasured: true, AllocBytes: 7_680_000, AllocObjects: 120_000}
	line := string(appendRecordJSON(nil, &rec, 41))
	for _, k := range []string{"origin_ns", "start_ns", "window_ns", "elapsed_ns", "tick_limited", "latency"} {
		if strings.Contains(line, `"`+k+`"`) {
			t.Fatalf("untimed record writes %q: %s", k, line)
		}
	}
	if !strings.Contains(line, `"untimed":true`) || !strings.Contains(line, `"alloc_bytes":7680000`) {
		t.Fatalf("untimed record line %s", line)
	}
	if got := BenchLine("BenchmarkA", rec.Count, RecordMetrics(&rec)); got != "BenchmarkA\t5000\t1536 B/op\t24 allocs/op\t0 gc/op" {
		t.Fatalf("untimed bench line %q", got)
	}
	r := renderRows(t, []perf.Record{rec}, View{Kind: All})["A"]
	if r[colRate] != "-" || r[colWall] != "-" || r[colMean] != "-" || r[colBop] != "1536" {
		t.Fatalf("untimed row %v: timing columns must be '-', B/op 1536", r)
	}
}

// TestPercentilesAreExact covers D8 (audit: histogram percentiles up to 0.78 %
// off; p50 35,006,000 shown for an exact 35,006,000-ns value as a bucket
// midpoint): records.jsonl, bench.txt and the views print the exact
// nearest-rank value of the complete sample set, and say when latency.every
// sampled it.
func TestPercentilesAreExact(t *testing.T) {
	t.Parallel()
	vals := []int64{15000500, 20001000, 25001500, 30002000, 35006000, 40000000, 45000000, 50000000, 55000000, 60011624}
	rec := perf.Record{Path: "L", Task: "L", Unit: "op", Parent: -1, Count: 10, WindowNs: 375_022_624, ElapsedNs: 375_022_624,
		Latency: stats.FromValues(vals), LatencyEvery: 1}
	line := string(appendRecordJSON(nil, &rec, 41))
	if !strings.Contains(line, `"p50":35006000,"p99":60011624,"p999":60011624`) {
		t.Fatalf("records.jsonl quantiles not exact: %s", line)
	}
	m := RecordMetrics(&rec)
	if i := slices.IndexFunc(m, func(v MetricValue) bool { return v.Unit == "p50-ns" }); i < 0 || m[i].Value != 35006000 {
		t.Fatalf("bench.txt p50 %v", m)
	}
	if r := renderRows(t, []perf.Record{rec}, View{Kind: All})["L"]; r[colP50] != time.Duration(35006000).String() || r[colLatN] != "10" {
		t.Fatalf("view p50 %q n %q, want %s and 10", r[colP50], r[colLatN], time.Duration(35006000))
	}
	rec.LatencyEvery = 4
	if r := renderRows(t, []perf.Record{rec}, View{Kind: All})["L"]; r[colLatN] != "10 (1/4)" {
		t.Fatalf("sampled set labelled %q, want \"10 (1/4)\"", r[colLatN])
	}
	if m := RecordMetrics(&rec); !slices.ContainsFunc(m, func(v MetricValue) bool { return v.Unit == "sampled-p50-ns" }) {
		t.Fatalf("sampled bench.txt units %v", m)
	}
}

// TestPooledParallelRateIsTheCombinedThroughput covers R3 (audit: a pooled
// key of four concurrent worker records showed a per-worker rate labelled
// unit/s): the pooled rate is the total count over the union of the records'
// measured work.
func TestPooledParallelRateIsTheCombinedThroughput(t *testing.T) {
	t.Parallel()
	recs := make([]perf.Record, 4)
	for w := range recs {
		recs[w] = perf.Record{Path: "Par_4/OSpin", Task: "OSpin", Unit: "op", Worker: w, Count: 10,
			StartNs: int64(w) * 1000, WindowNs: 1_000_000, ElapsedNs: 1_000_000}
	}
	_, m := PooledMetrics(recs)
	want := map[string]float64{"ns/op": 4e6 / 40, "op/s": 40 * 1e9 / 1_003_000}
	if len(m) != len(want) {
		t.Fatalf("pooled metrics %v", m)
	}
	for _, v := range m {
		if want[v.Unit] != v.Value {
			t.Fatalf("pooled %s = %v, want %v (40 ops over the 1.003 ms union)", v.Unit, v.Value, want[v.Unit])
		}
	}
	recs[2].WindowNs = 1_500_000 // overlapping and non-contiguous: the union is not determinable
	if _, m := PooledMetrics(recs); slices.ContainsFunc(m, func(v MetricValue) bool { return v.Unit == "op/s" }) {
		t.Fatalf("an undeterminable union still yields a rate: %v", m)
	}
}

// TestExpectedPerOpOnlyForExecutionUnits covers R7: expected/op is a fraction
// of executions only when the count counts executions.
func TestExpectedPerOpOnlyForExecutionUnits(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		unit string
		want bool
	}{{"execution", true}, {"op", false}, {"row", false}} {
		rec := perf.Record{Path: "E", Task: "E", Unit: c.unit, Parent: -1, Count: 10, Expected: 2, WindowNs: 10, ElapsedNs: 10}
		got := slices.ContainsFunc(RecordMetrics(&rec), func(v MetricValue) bool { return v.Unit == "expected/op" })
		if got != c.want {
			t.Fatalf("unit %q: expected/op present %v, want %v", c.unit, got, c.want)
		}
	}
}

// TestPaceLateStartsAreFlagged covers the report half of R2: a paced record
// with starts later than its slack is flagged in records.jsonl and counted in
// the views' late-starts column.
func TestPaceLateStartsAreFlagged(t *testing.T) {
	t.Parallel()
	rec := perf.Record{Path: "P", Task: "P", Unit: "op", Parent: -1, Count: 10, WindowNs: 100e6, ElapsedNs: 100e6,
		PaceStarts: 10, PaceLateNs: 2_000_000, PaceLateMaxNs: 1_040_000, PaceSlackNs: 1_000_000, PaceLateStarts: 1}
	if line := string(appendRecordJSON(nil, &rec, 41)); !strings.Contains(line, `"pace_slack_ns":1000000,"pace_late_starts":1,"pace_late":true`) {
		t.Fatalf("records.jsonl %s", line)
	}
	r := renderRows(t, []perf.Record{rec}, View{Kind: All})["P"]
	if len(r) != rowsColumns || r[colLate] != "1" {
		t.Fatalf("view row %v: late starts must be 1", r)
	}
	rec.PaceLateStarts = 0
	if line := string(appendRecordJSON(nil, &rec, 41)); strings.Contains(line, `"pace_late":`) {
		t.Fatalf("a record that held its schedule is flagged: %s", line)
	}
}

// TestHeaderCarriesCPUAndModuleCommit covers R4: the header and bench.txt
// carry the processor model on a "cpu:" line as go test writes it, and the
// commit fallback reads the module's own repository wherever the process
// runs.
func TestHeaderCarriesCPUAndModuleCommit(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := runSink(t, dir, "seed = 1\n---\nWork\n")
	h := s.Header()
	if h.CPU != cpuModel() || (runtime.GOOS == "darwin" && h.CPU == "") {
		t.Fatalf("header cpu %q, platform reports %q", h.CPU, cpuModel())
	}
	b, err := os.ReadFile(filepath.Join(dir, BenchFile)) //nolint:gosec // G304: the test's own temporary directory
	if err != nil {
		t.Fatal(err)
	}
	if has := bytes.Contains(b, []byte("\ncpu: "+h.CPU+"\n")); has != (h.CPU != "") {
		t.Fatalf("bench.txt cpu line present %v for model %q:\n%s", has, h.CPU, b)
	}
	root := moduleDir()
	mod, err := os.ReadFile(filepath.Join(root, "go.mod")) //nolint:gosec // G304: the module's own go.mod
	if err != nil || !bytes.HasPrefix(mod, []byte("module github.com/FlavioCFOliveira/GoGraph\n")) {
		t.Fatalf("moduleDir %q is not the module root: %v", root, err)
	}
}

// TestZeroElapsedRecordsAreDisclosedInTheRate is the regression test of rmp
// #3286 (final output audit: 14 of 800 SelfDraw records at 0 ns dropped from
// the rate median without notice): a record at 0 ns has no rate and stays
// excluded from the median, and the rate cell states how many were excluded;
// a row without one carries no disclosure, and a row whose every record is at
// 0 ns shows no rate but still states the exclusion.
func TestZeroElapsedRecordsAreDisclosedInTheRate(t *testing.T) {
	t.Parallel()
	rec := func(path string, count, el int64) perf.Record {
		return perf.Record{Path: path, Task: path, Unit: "op", Parent: -1, Count: count, ElapsedNs: el, WindowNs: el}
	}
	recs := []perf.Record{
		rec("Z", 1, 0), rec("Z", 1, 1000), rec("Z", 2, 1000), rec("Z", 1, 0),
		rec("N", 1, 1000), rec("N", 1, 2000),
		rec("A", 1, 0), rec("A", 1, 0),
	}
	rows := renderRows(t, recs, View{Kind: SumByName})
	want := map[string]string{
		"Z": "1500000 op/s (2 of 4 records at 0 ns excluded)", // median of 1e6 and 2e6
		"N": "750000 op/s",                                    // median of 1e6 and 5e5
		"A": "- (2 of 2 records at 0 ns excluded)",
	}
	for name, w := range want {
		r, ok := rows[name]
		if !ok || len(r) != rowsColumns || r[colRate] != w {
			t.Fatalf("%s rate cell %q, want %q (row %q)", name, cell(r, colRate), w, r)
		}
	}
}

func cell(r []string, i int) string {
	if i < len(r) {
		return r[i]
	}
	return ""
}
