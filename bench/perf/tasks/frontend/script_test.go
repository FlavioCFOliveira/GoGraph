package frontend_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

const corpusScript = "../../scripts/frontend/corpus.bench"

// TestCorpusScript: every stage runs verified against corpus.golden, and two
// runs do identical work.
func TestCorpusScript(t *testing.T) {
	t.Parallel()
	a := perftest.Run(t, corpusScript)
	b := perftest.Run(t, corpusScript)
	perftest.RequireIdenticalWork(t, a, b)
}

// TestPrepareColdRefusesWidth: a PrepareCold block of width > 1 fails at bind
// time with exit 2 (perf.TaskType.Serial).
func TestPrepareColdRefusesWidth(t *testing.T) {
	t.Parallel()
	dir := testbin.TempDir(t)
	script := filepath.Join(dir, "cold.bench")
	if err := os.WriteFile(script, []byte("seed = 1\n---\nFrontendCorpus(width: 2)\n[ { PrepareCold } : * ] : 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := cli.Main(context.Background(), []string{"run", "-data", t.TempDir(), "-out", filepath.Join(dir, "out"), script}, &stdout, &stderr)
	if code != cli.ExitUsage || !strings.Contains(stderr.String(), "task PrepareCold is serial") {
		t.Fatalf("exit %d, want %d refusing at bind:\n%s", code, cli.ExitUsage, stderr.String())
	}
}

// TestGoldenMismatchFails: a corpus.golden entry that differs from a stage's
// output fails the run with exit 1, naming the statement.
func TestGoldenMismatchFails(t *testing.T) {
	t.Parallel()
	dir := testbin.TempDir(t)
	src, err := os.ReadFile("../../scripts/frontend/corpus.golden")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(src), "\n")
	var id string
	for i, l := range lines {
		if f := strings.Fields(l); len(f) == 4 && !strings.HasPrefix(l, "#") {
			id, f[1] = f[0], "0123456789abcdef"
			lines[i] = strings.Join(f, " ")
			break
		}
	}
	golden := filepath.Join(dir, "edited.golden")
	if err := os.WriteFile(golden, []byte(strings.Join(lines, "\n")), 0o600); err != nil { //nolint:gosec // G703: a testbin temporary file
		t.Fatal(err)
	}
	script := filepath.Join(dir, "parse.bench")
	body := "seed = 1\n---\nFrontendCorpus(golden: \"" + golden + "\", width: 1)\n{ Parse } : *\n"
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := cli.Main(context.Background(), []string{"run", "-data", t.TempDir(), "-out", filepath.Join(dir, "out"), script}, &stdout, &stderr)
	if code != cli.ExitFailure || !strings.Contains(stderr.String(), "statement "+id+", stage parse") {
		t.Fatalf("exit %d, want %d naming %s:\n%s", code, cli.ExitFailure, id, stderr.String())
	}
}
