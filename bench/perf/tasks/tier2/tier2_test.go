package tier2_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// TestScriptIdenticalWork runs tier2.bench at scale=tiny twice: each execution
// verifies its result against the in-memory counterpart in Teardown (a
// mismatch fails the run), the two runs must record identical work, and the
// header must state the medium and the csrfile size.
func TestScriptIdenticalWork(t *testing.T) {
	const script = "../../scripts/tier2/tier2.bench"
	a := perftest.Run(t, script, "scale=tiny")
	b := perftest.Run(t, script, "scale=tiny")
	perftest.RequireIdenticalWork(t, a, b)

	raw, err := os.ReadFile(filepath.Join(a, report.HeaderFile)) //nolint:gosec // G304: the test run's own output directory
	if err != nil {
		t.Fatal(err)
	}
	var h report.Header
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.Annotations["tier2/medium"]; !ok {
		t.Error("header has no tier2/medium annotation")
	}
	if n, ok := h.Annotations["tier2/disk-bytes"].(float64); !ok || n <= 0 {
		t.Errorf("header tier2/disk-bytes = %v, want a positive size", h.Annotations["tier2/disk-bytes"])
	}
}
