package quality_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

const (
	graphalyticsScript = "../../scripts/quality/graphalytics.bench"
	examplesScript     = "../../scripts/quality/graphalytics-examples.bench"
)

// graphalyticsRoot returns the dataset cache root of the soak checks:
// $GOGRAPH_GRAPHALYTICS_DIR, which must point at the artefact disk (for
// example /Volumes/DataAUX/cache/graphalytics), never the home cache.
func graphalyticsRoot(t *testing.T) string {
	t.Helper()
	testlayers.RequireSoak(t)
	dir := os.Getenv("GOGRAPH_GRAPHALYTICS_DIR")
	if dir == "" {
		t.Skip("GOGRAPH_GRAPHALYTICS_DIR is not set: point it at the Graphalytics dataset cache on the artefact disk")
	}
	return dir
}

// annotations returns the run header's annotations.
func annotations(t *testing.T, out string) map[string]json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(out, report.HeaderFile)) //nolint:gosec // G304: the test's own run output
	if err != nil {
		t.Fatal(err)
	}
	var h struct {
		Status      string                     `json:"status"`
		Annotations map[string]json.RawMessage `json:"annotations"`
	}
	if err := json.Unmarshal(b, &h); err != nil {
		t.Fatal(err)
	}
	if h.Status != string(report.StatusOK) {
		t.Fatalf("run status %q", h.Status)
	}
	return h.Annotations
}

func requireChecks(t *testing.T, ann map[string]json.RawMessage, graph string, algs ...string) {
	t.Helper()
	for _, alg := range algs {
		if _, ok := ann["quality/graphalytics/"+graph+"/"+alg]; !ok {
			t.Errorf("no verified %s check on %s", alg, graph)
		}
	}
}

// TestGraphalyticsKGSSoak runs graphalytics.bench at scale=large: BFS, SSSP,
// WCC, PR, CDLP and LCC on kgs, each matching the reference output within
// the specification's rule (a mismatch fails the run).
func TestGraphalyticsKGSSoak(t *testing.T) {
	root := graphalyticsRoot(t)
	out := perftest.Run(t, graphalyticsScript, "graphalytics.dir="+root)
	ann := annotations(t, out)
	requireChecks(t, ann, "kgs", "BFS", "SSSP", "WCC", "PR", "CDLP", "LCC")
	for _, alg := range []string{"BFS", "SSSP", "WCC", "PR", "CDLP", "LCC"} {
		t.Logf("kgs %s: %s", alg, ann["quality/graphalytics/kgs/"+alg])
	}
	b, err := os.ReadFile(filepath.Join(out, "quality.tsv")) //nolint:gosec // G304: the test's own run output
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "PageRankError\tkgs\tl1-error") {
		t.Errorf("quality.tsv has no kgs PageRank error:\n%s", b)
	}
	t.Logf("quality.tsv:\n%s", b)
}

// TestGraphalyticsExamplesSoak runs graphalytics-examples.bench: every check
// on the specification's directed and undirected example graphs.
func TestGraphalyticsExamplesSoak(t *testing.T) {
	root := graphalyticsRoot(t)
	ann := annotations(t, perftest.Run(t, examplesScript, "graphalytics.dir="+root))
	requireChecks(t, ann, "example-directed", "BFS", "SSSP", "WCC", "PR", "CDLP")
	requireChecks(t, ann, "example-undirected", "BFS", "SSSP", "WCC", "PR", "CDLP", "LCC")
}

// copyDataset copies a fetched dataset (archive and extracted directory) from
// one cache root to another.
func copyDataset(t *testing.T, from, to, name string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(to, name), 0o750); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(from, name))
	if err != nil {
		t.Fatal(err)
	}
	files := make([]string, 0, 1+len(entries))
	files = append(files, name+".tar.zst")
	for _, e := range entries {
		files = append(files, filepath.Join(name, e.Name()))
	}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(from, f)) //nolint:gosec // G304: the test's dataset cache
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(to, f), b, 0o600); err != nil { //nolint:gosec // G703: the test's private dataset copy
			t.Fatal(err)
		}
	}
}

// corrupt rewrites the value of the reference file's first line: a depth or
// label becomes a value no vertex has, a number is doubled (or set to 1 when
// it is 0 or infinity).
func corrupt(t *testing.T, path string) {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's copy of the dataset
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitN(string(b), "\n", 2)
	id, v, _ := strings.Cut(lines[0], " ")
	switch {
	case !strings.ContainsAny(v, ".e") && v != "infinity":
		v = "987654321"
	case v == "infinity" || strings.Trim(v, "0.e+-") == "":
		v = "1"
	default:
		v = "2" + v // a leading digit multiplies the mantissa by at least 1.2
	}
	lines[0] = id + " " + v
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil { //nolint:gosec // G703: the test's private dataset copy
		t.Fatal(err)
	}
}

// TestGraphalyticsCorruptReferenceSoak corrupts each of the six reference
// files of example-undirected in a private copy of the cache: every run must
// fail with exit 1 and a reference mismatch.
func TestGraphalyticsCorruptReferenceSoak(t *testing.T) {
	root := graphalyticsRoot(t)
	// Make sure both example datasets are fetched and extracted.
	perftest.Run(t, examplesScript, "graphalytics.dir="+root)
	for _, alg := range []string{"BFS", "SSSP", "WCC", "PR", "CDLP", "LCC"} {
		t.Run(alg, func(t *testing.T) {
			priv := t.TempDir()
			copyDataset(t, root, priv, "example-directed")
			copyDataset(t, root, priv, "example-undirected")
			corrupt(t, filepath.Join(priv, "example-undirected", "example-undirected-"+alg))
			out := filepath.Join(testbin.TempDir(t), "out")
			var stdout, stderr bytes.Buffer
			code := cli.Main(context.Background(), []string{"run", "-data", t.TempDir(), "-out", out,
				"-set", "graphalytics.dir=" + priv, examplesScript}, &stdout, &stderr)
			if code != cli.ExitFailure || !strings.Contains(stderr.String(), "differs from its reference") {
				t.Fatalf("corrupted %s reference: exit %d, want %d with a reference mismatch:\n%s", alg, code, cli.ExitFailure, stderr.String())
			}
			t.Logf("%s: %s", alg, strings.TrimSpace(stderr.String()))
		})
	}
}
