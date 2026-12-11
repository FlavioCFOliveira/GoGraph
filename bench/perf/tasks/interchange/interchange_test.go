package interchange_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// TestInterchangeScriptDoesIdenticalWork: interchange.bench runs at tiny scale
// with every write read back and every read checked against the source
// fingerprint, two runs record identical count and digest columns, and each
// task's bytes per execution reach the run header.
func TestInterchangeScriptDoesIdenticalWork(t *testing.T) {
	const script = "../../scripts/interchange/interchange.bench"
	a := perftest.Run(t, script, "scale=tiny")
	b := perftest.Run(t, script, "scale=tiny")
	perftest.RequireIdenticalWork(t, a, b)

	raw, err := os.ReadFile(filepath.Join(a, "header.json")) //nolint:gosec // G304: this test's own run output
	if err != nil {
		t.Fatal(err)
	}
	var h struct {
		Annotations map[string]struct {
			Bytes   int64 `json:"bytes"`
			Records int64 `json:"records"`
		} `json:"annotations"`
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"BulkImport", "CSVWrite", "CSVRead", "GraphMLWrite", "GraphMLRead", "JSONLWrite", "JSONLRead", "DOTWrite"} {
		if a := h.Annotations["interchange/"+name]; a.Bytes <= 0 || a.Records <= 0 {
			t.Errorf("%s: annotation %+v, want bytes and records > 0", name, a)
		}
	}
}
