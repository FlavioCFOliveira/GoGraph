package quality_test

import (
	"bytes"
	"encoding/csv"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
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
// quality.txt byte for byte, and the work records); every q-error is finite
// and >= 1.
func TestQualityScript(t *testing.T) {
	a := perftest.Run(t, qualityScript)
	b := perftest.Run(t, qualityScript)
	perftest.RequireIdenticalWork(t, a, b)
	ta, rows := readTSV(t, a)
	tb, _ := readTSV(t, b)
	if !bytes.Equal(ta, tb) {
		t.Fatalf("quality.tsv differs between two runs with one seed:\n%s\n%s", ta, tb)
	}
	ba, err1 := os.ReadFile(filepath.Join(a, quality.BenchFile)) //nolint:gosec // G304: the test's own run output
	bb, err2 := os.ReadFile(filepath.Join(b, quality.BenchFile)) //nolint:gosec // G304: the test's own run output
	if err1 != nil || err2 != nil {
		t.Fatal(err1, err2)
	}
	// The configuration lines name the script and commit, not the out dir,
	// so the two files are equal too.
	if !bytes.Equal(ba, bb) {
		t.Fatalf("quality.txt differs between two runs with one seed")
	}
	seen := map[string]float64{}
	qerrors := 0
	for _, r := range rows {
		if r.round == 0 {
			seen[r.measure+"/"+r.subject+"/"+r.unit] = r.value
		}
		if r.unit == quality.UnitQErrorMedian || r.unit == quality.UnitQErrorMax {
			qerrors++
			if math.IsInf(r.value, 0) || math.IsNaN(r.value) || r.value < 1 {
				t.Errorf("%s %s %s = %v: not finite and >= 1", r.measure, r.subject, r.unit, r.value)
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
	for _, k := range []string{"PageRankError/rmat/l1-error", "PageRankError/rmat/max-error", "Modularity/lfr/leiden/nmi", "Modularity/sbm/labelpropagation/modularity"} {
		if _, ok := seen[k]; !ok {
			t.Errorf("quality.tsv has no %s", k)
		}
	}
}
