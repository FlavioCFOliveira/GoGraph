package quality_test

import (
	"bytes"
	"encoding/csv"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/tasks/quality"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

const qualityScript = "../../scripts/quality/quality.bench"

// tsvRow is one parsed quality.tsv line.
type tsvRow struct {
	round                  int
	measure, subject, unit string
	value                  float64
}

func readTSV(t *testing.T, out string) ([]byte, []tsvRow) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(out, quality.TSVFile)) //nolint:gosec // G304: the test's own run output
	if err != nil {
		t.Fatal(err)
	}
	r := csv.NewReader(bytes.NewReader(b))
	r.Comma = '\t'
	recs, err := r.ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	rows := make([]tsvRow, 0, len(recs))
	for _, rec := range recs[1:] {
		round, err1 := strconv.Atoi(rec[0])
		v, err2 := strconv.ParseFloat(rec[4], 64)
		if err1 != nil || err2 != nil {
			t.Fatalf("quality.tsv line %v: %v %v", rec, err1, err2)
		}
		rows = append(rows, tsvRow{round, rec[1], rec[2], rec[3], v})
	}
	return b, rows
}

// TestQualityScript runs quality.bench twice with one seed and checks the
// task's acceptance criteria: Leiden on 4 disjoint 16-cliques has NMI 1 and
// modularity 0.75; every value is identical across the runs (quality.tsv and
// bench.txt's metric lines byte for byte, and the work records); bench.txt
// carries every quality unit and benchstat reads it without a warning; every
// q-error is finite and >= 1, and not every q-error is 1 (rmp #3270: the
// query set is estimable).
func TestQualityScript(t *testing.T) {
	a := perftest.Run(t, qualityScript)
	b := perftest.Run(t, qualityScript)
	perftest.RequireIdenticalWork(t, a, b)
	ta, rows := readTSV(t, a)
	tb, _ := readTSV(t, b)
	if !bytes.Equal(ta, tb) {
		t.Fatalf("quality.tsv differs between two runs with one seed:\n%s\n%s", ta, tb)
	}
	ma, mb := metricLines(t, a), metricLines(t, b)
	if len(ma) == 0 || !slices.Equal(ma, mb) {
		t.Fatalf("bench.txt metric lines differ between two runs with one seed, or are missing:\n%s\n%s", ma, mb)
	}
	for _, unit := range []string{" " + quality.UnitModularity, " " + quality.UnitNMI, " " + quality.UnitL1Error, " " + quality.UnitMaxError, " " + quality.UnitQErrorMedian, " " + quality.UnitQErrorMax} {
		if !slices.ContainsFunc(ma, func(l string) bool { return strings.Contains(l, unit) }) {
			t.Errorf("bench.txt has no metric line with unit%s", unit)
		}
	}
	requireBenchstatReads(t, filepath.Join(a, report.BenchFile))
	seen := map[string]float64{}
	qerrors, qerrorAbove1 := 0, 0
	for _, r := range rows {
		if r.round == 0 {
			seen[r.measure+"/"+r.subject+"/"+r.unit] = r.value
		}
		if r.unit == quality.UnitQErrorMedian || r.unit == quality.UnitQErrorMax {
			qerrors++
			if math.IsInf(r.value, 0) || math.IsNaN(r.value) || r.value < 1 {
				t.Errorf("%s %s %s = %v: not finite and >= 1", r.measure, r.subject, r.unit, r.value)
			}
			if r.value > 1 {
				qerrorAbove1++
			}
		}
	}
	if got := seen["Modularity/cliques/leiden/nmi"]; got != 1 {
		t.Errorf("Leiden NMI on 4 disjoint 16-cliques = %v, want 1", got)
	}
	if got := seen["Modularity/cliques/leiden/modularity"]; got != 0.75 {
		t.Errorf("Leiden modularity on 4 disjoint 16-cliques = %v, want 0.75", got)
	}
	if qerrors == 0 {
		t.Error("no q-error reported")
	}
	if qerrorAbove1 == 0 {
		t.Error("every q-error is 1: the planner estimated no operator inexactly, so the measure shows nothing")
	}
	for _, k := range []string{"PageRankError/rmat/l1-error", "PageRankError/rmat/max-error", "Modularity/lfr/leiden/nmi", "Modularity/sbm/labelpropagation/modularity"} {
		if _, ok := seen[k]; !ok {
			t.Errorf("quality.tsv has no %s", k)
		}
	}
}

// metricLines returns bench.txt's metric lines (report.MetricPrefix).
func metricLines(t *testing.T, out string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(out, report.BenchFile)) //nolint:gosec // G304: the test's own run output
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for l := range strings.SplitSeq(string(b), "\n") {
		if strings.HasPrefix(l, "BenchmarkPerf/quality/"+report.MetricPrefix+"/") {
			lines = append(lines, l)
		}
	}
	return lines
}

// requireBenchstatReads runs benchstat on path and fails on an error or a
// warning.
func requireBenchstatReads(t *testing.T, path string) {
	t.Helper()
	bin, err := exec.LookPath("benchstat")
	if err != nil {
		t.Log("benchstat is not installed: bench.txt not read by benchstat")
		return
	}
	cmd := exec.Command(bin, path) //nolint:gosec // G204: test runs the benchstat binary found in PATH
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || stderr.Len() > 0 || bytes.Contains(bytes.ToLower(out), []byte("warning")) {
		t.Fatalf("benchstat %s: %v\nstderr: %s\nstdout: %s", path, err, stderr.String(), out)
	}
	for _, unit := range []string{"modularity", "nmi", "l1-error", "q-error-max"} {
		if !bytes.Contains(out, []byte(unit)) {
			t.Errorf("benchstat output lacks %s:\n%s", unit, out)
		}
	}
}
