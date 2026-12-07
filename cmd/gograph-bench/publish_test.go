package main

import (
	"bytes"
	"context"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/publish"
)

var updatePublish = flag.Bool("update-publish", false, "rewrite testdata/publish/golden.md")

// publishSamples is a real `gograph-bench sample -n 6` output of
// testdata/publish/loadtest-mini.bench (the mixed load-test script with 2
// blocks per level instead of 1024; rmp #3261). It is reduced to what publish
// reads: processes.tsv, every p<i>/header.json, and the CypherMixed, Par_*,
// clear and end lines of every p<i>/records.jsonl; machine paths in the
// headers and processes.tsv are neutralised.
const publishSamples = "testdata/publish/sample"

// runPublish runs the publish command in-process.
func runPublish(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var o, e bytes.Buffer
	code = cli.Main(context.Background(), append([]string{"publish"}, args...), &o, &e)
	return code, o.String(), e.String()
}

// TestPublishGolden: the section generated from the committed sample
// directory equals testdata/publish/golden.md (with the -out path replaced
// by OUT), and a second publish into a file that holds the section between
// other text replaces only the section.
func TestPublishGolden(t *testing.T) {
	t.Parallel()
	out := filepath.Join(t.TempDir(), "v9.9.9.md")
	code, _, stderr := runPublish(t, "-samples", publishSamples, "-release", "v9.9.9", "-out", out)
	if code != cli.ExitOK {
		t.Fatalf("publish exit %d, want 0\n%s", code, stderr)
	}
	b, err := os.ReadFile(out) //nolint:gosec // G304: the test's own temporary file
	if err != nil {
		t.Fatal(err)
	}
	got := strings.ReplaceAll(string(b), out, "OUT")
	golden := filepath.Join("testdata", "publish", "golden.md")
	if *updatePublish {
		if err := os.WriteFile(golden, []byte(got), 0o600); err != nil { //nolint:gosec // G703: the committed golden path, a constant
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden) //nolint:gosec // G304: the committed golden file
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("section differs from %s (rerun with -update-publish after checking):\n%s", golden, got)
	}
	for _, s := range []string{"| 1 |", "| 8 |", "| 64 |", "| 256 |", "| 1024 |", "#### Reads", "#### Writes", "± ", "p999", "Peak RSS", "RAM-drive medium"} {
		if !strings.Contains(got, s) {
			t.Errorf("section lacks %q", s)
		}
	}

	// Replace in place: text before and after the markers survives.
	const before, after = "# Benchmarks — v9.9.9\n\nIntro.\n\n", "\n## Reproduce\n\nText.\n"
	stale := publish.BeginMarker + "\nstale\n" + publish.EndMarker + "\n"
	if err := os.WriteFile(out, []byte(before+stale+after), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := runPublish(t, "-samples", publishSamples, "-release", "v9.9.9", "-out", out); code != cli.ExitOK {
		t.Fatalf("second publish exit %d\n%s", code, stderr)
	}
	b, err = os.ReadFile(out) //nolint:gosec // G304: the test's own temporary file
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(b), before) || !strings.HasSuffix(string(b), after) || len(b) < len(before)+len(after) {
		t.Fatalf("in-place replacement lost the surrounding text:\n%s", b)
	}
	if got2 := strings.ReplaceAll(string(b[len(before):len(b)-len(after)]), out, "OUT"); got2 != got {
		t.Fatalf("replaced section differs from the generated one:\n%s", got2)
	}
}

// TestPublishMissingLevel: a sample directory whose records lack one level
// (round 3, 256 goroutines) exits 1 naming the level.
func TestPublishMissingLevel(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(publishSamples)); err != nil {
		t.Fatal(err)
	}
	recs, err := filepath.Glob(filepath.Join(dir, "p*", "records.jsonl"))
	if err != nil || len(recs) != 6 {
		t.Fatalf("records files %v, %v", recs, err)
	}
	for _, r := range recs {
		b, err := os.ReadFile(r) //nolint:gosec // G304: the test's own copy
		if err != nil {
			t.Fatal(err)
		}
		var kept []string
		for l := range strings.Lines(string(b)) {
			if !strings.Contains(l, `"round":3,`) {
				kept = append(kept, l)
			}
		}
		if err := os.WriteFile(r, []byte(strings.Join(kept, "")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "v9.9.9.md")
	code, _, stderr := runPublish(t, "-samples", dir, "-release", "v9.9.9", "-out", out)
	if code != cli.ExitFailure {
		t.Fatalf("exit %d, want 1\n%s", code, stderr)
	}
	if !strings.Contains(stderr, "level 256 goroutines") {
		t.Fatalf("stderr does not name level 256: %s", stderr)
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatalf("a refused publish wrote %s", out)
	}
}

// TestPublishUsage: missing flags, a malformed release and a missing sample
// directory exit 2.
func TestPublishUsage(t *testing.T) {
	t.Parallel()
	out := filepath.Join(t.TempDir(), "x.md")
	for _, args := range [][]string{
		{"-samples", publishSamples, "-out", out},
		{"-samples", publishSamples, "-release", "1.2.3", "-out", out},
		{"-samples", filepath.Join(t.TempDir(), "absent"), "-release", "v1.2.3", "-out", out},
	} {
		if code, _, stderr := runPublish(t, args...); code != cli.ExitUsage {
			t.Errorf("%v: exit %d, want 2\n%s", args, code, stderr)
		}
	}
}
