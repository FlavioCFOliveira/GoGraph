package cli_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// profScript has serial records (one slice each), a two-execution trace
// target, a parallel block and a report view rendered through the sink.
const profScript = `seed = 1
---
{ "Serial" SelfWork(n: 200) } : 3
{ "Traced" SelfWork(n: 10) } : 2
[ SelfWork(n: 50) ] : 2
RepSumByName
`

func writeScript(t *testing.T) string {
	t.Helper()
	p := filepath.Join(testbin.TempDir(t), "prof.bench")
	if err := os.WriteFile(p, []byte(profScript), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func run(args ...string) (code int, stdout, stderr string) {
	var o, e bytes.Buffer
	code = cli.Main(context.Background(), append([]string{"run"}, args...), &o, &e)
	return code, o.String(), e.String()
}

func headerAnnotations(t *testing.T, out string) map[string]json.RawMessage {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(out, "header.json")) //nolint:gosec // G304: the test's own output
	if err != nil {
		t.Fatal(err)
	}
	var h struct {
		Annotations map[string]json.RawMessage `json:"annotations"`
	}
	if err := json.Unmarshal(b, &h); err != nil {
		t.Fatal(err)
	}
	return h.Annotations
}

// TestRunProfile: -prof writes one CPU, allocs, mutex and block profile per
// record plus the end slice, a slices.tsv row per slice naming the record in
// emission order, a trace per execution of the -trace target, and the
// header annotation; the report view still renders through the sink.
// Profiling is process-wide, so this test is not parallel.
func TestRunProfile(t *testing.T) {
	script := writeScript(t)
	out := filepath.Join(testbin.TempDir(t), "out")
	prof := filepath.Join(testbin.TempDir(t), "prof")
	code, stdout, stderr := run("-data", t.TempDir(), "-out", out, "-prof", prof,
		"-blockrate", "1", "-mutexfrac", "1", "-trace", `SelfWork(n: 10)`, script)
	if code != cli.ExitOK {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "RepSumByName") {
		t.Errorf("the report view did not render through the profiling sink:\n%s", stdout)
	}
	recs, err := perftest.ReadRecords(out)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(prof, "slices.tsv")) //nolint:gosec // G304: the test's own output
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var rows [][]string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		rows = append(rows, strings.Split(sc.Text(), "\t"))
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(recs)+2 {
		t.Fatalf("slices.tsv has %d lines, want header + %d records + end", len(rows), len(recs))
	}
	header := rows[0]
	for i, row := range rows[1:] {
		if len(row) != len(header) {
			t.Fatalf("slices.tsv row %d has %d fields, header %d", i, len(row), len(header))
		}
		want := "(end)"
		if i < len(recs) {
			want = recs[i].Path
		}
		if row[0] != strconv.Itoa(i) || row[3] != want {
			t.Errorf("slice %d path %q, want %q", i, row[3], want)
		}
		for _, kind := range []string{"cpu", "allocs", "mutex", "block"} {
			fi, err := os.Stat(filepath.Join(prof, kind+"_"+pad4(i)+".pb.gz"))
			if err != nil || fi.Size() == 0 {
				t.Errorf("slice %d %s profile: %v", i, kind, err)
			}
		}
	}
	traces, err := filepath.Glob(filepath.Join(prof, "trace_*.out"))
	if err != nil {
		t.Fatal(err)
	}
	if len(traces) != 2 {
		t.Errorf("%d trace files, want one per execution of the target: %v", len(traces), traces)
	}
	for _, tr := range traces {
		slice, _, _ := strings.Cut(strings.TrimPrefix(filepath.Base(tr), "trace_"), "_")
		if fi, err := os.Stat(tr); err != nil || fi.Size() == 0 {
			t.Errorf("trace %s: %v", tr, err)
		}
		i := atoi(t, slice)
		if p := recs[i].Path; !strings.HasSuffix(p, `SelfWork(n: 10)`) {
			t.Errorf("trace %s is in the slice of %s, not of the target", tr, p)
		}
	}
	if _, ok := headerAnnotations(t, out)["profile"]; !ok {
		t.Errorf("header.json lacks the profile annotation")
	}
}

// TestTraceParallelTask: a target that runs many times in one slice (a
// parallel block that emits no record per execution) gives one trace file per
// traced execution, up to the bound of the run, and the header accounts for
// every execution of the target. Profiling is process-wide, so this test is
// not parallel.
func TestTraceParallelTask(t *testing.T) {
	const maxTraces = 100 // the bound that docs/benchmark-framework.md § 6.1 states
	for _, tc := range []struct {
		name          string
		perWorker     int
		workers       int
		minFiles, max int
	}{
		{"several in one slice", 3, 2, 3, 6},
		{"above the bound", maxTraces + 20, 1, maxTraces, maxTraces},
	} {
		t.Run(tc.name, func(t *testing.T) {
			script := filepath.Join(testbin.TempDir(t), "par.bench")
			src := fmt.Sprintf("seed = 1\n---\n[ { \"T\" SelfWork(n: 10) > : %d ] : %d\n", tc.perWorker, tc.workers)
			if err := os.WriteFile(script, []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(testbin.TempDir(t), "out")
			prof := filepath.Join(testbin.TempDir(t), "prof")
			if code, _, stderr := run("-data", t.TempDir(), "-out", out, "-prof", prof, "-trace", "SelfWork(n: 10)", script); code != cli.ExitOK {
				t.Fatalf("exit %d: %s", code, stderr)
			}
			files, err := filepath.Glob(filepath.Join(prof, "trace_*.out"))
			if err != nil {
				t.Fatal(err)
			}
			if len(files) < tc.minFiles || len(files) > tc.max {
				t.Errorf("%d trace files, want %d to %d", len(files), tc.minFiles, tc.max)
			}
			for _, f := range files {
				if fi, err := os.Stat(f); err != nil || fi.Size() == 0 {
					t.Errorf("trace %s is empty or missing: %v", f, err)
				}
			}
			var a struct {
				Traced    int `json:"traced"`
				NotTraced int `json:"not_traced"`
				Max       int `json:"max"`
			}
			if err := json.Unmarshal(headerAnnotations(t, out)["profile/trace"], &a); err != nil {
				t.Fatal(err)
			}
			if a.Traced != len(files) || a.Traced+a.NotTraced != tc.perWorker*tc.workers || a.Max != maxTraces {
				t.Errorf("header says %+v for %d files and %d executions", a, len(files), tc.perWorker*tc.workers)
			}
		})
	}
}

// TestRunUnprofiled: without -prof a run carries no profile annotation and
// writes nothing but its own outputs.
func TestRunUnprofiled(t *testing.T) {
	t.Parallel()
	script := writeScript(t)
	out := filepath.Join(testbin.TempDir(t), "out")
	if code, _, stderr := run("-data", t.TempDir(), "-out", out, script); code != cli.ExitOK {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if _, ok := headerAnnotations(t, out)["profile"]; ok {
		t.Errorf("an unprofiled run carries the profile annotation")
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".pb.gz") || e.Name() == "slices.tsv" {
			t.Errorf("unprofiled run wrote %s", e.Name())
		}
	}
}

// TestRunProfileRefused: the profiling flags' usage errors (exit 2), and a
// trace target that never ran (exit 1). Not parallel: the last case
// profiles.
func TestRunProfileRefused(t *testing.T) {
	script := writeScript(t)
	// Named through a symbolic link, as every directory below /var is on macOS.
	data := filepath.Join(testbin.TempDir(t), "link")
	if err := os.Symlink(t.TempDir(), data); err != nil {
		t.Fatal(err)
	}
	nonEmpty := testbin.TempDir(t)
	if err := os.WriteFile(filepath.Join(nonEmpty, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fresh := func() string { return filepath.Join(testbin.TempDir(t), "p") }
	cases := []struct {
		name string
		args []string
		want int
		msg  string
	}{
		{"blockrate without -prof", []string{"-blockrate", "1"}, cli.ExitUsage, "need -prof"},
		{"trace without -prof", []string{"-trace", "SelfWork"}, cli.ExitUsage, "need -prof"},
		{"negative rate", []string{"-prof", fresh(), "-mutexfrac", "-1"}, cli.ExitUsage, "negative"},
		{"prof not empty", []string{"-prof", nonEmpty}, cli.ExitUsage, "not empty"},
		{"prof inside data", []string{"-prof", filepath.Join(data, "prof")}, cli.ExitUsage, "inside -data"},
		{"out inside data", []string{"-out", filepath.Join(data, "a", "out")}, cli.ExitUsage, "inside -data"},
		{"unknown task type", []string{"-prof", fresh(), "-trace", "Nope"}, cli.ExitUsage, "unknown task type"},
		{"undeclared parameter", []string{"-prof", fresh(), "-trace", "SelfWork(x: 1)"}, cli.ExitUsage, "no parameter"},
		{"wrong literal kind", []string{"-prof", fresh(), "-trace", `SelfWork(n: "a")`}, cli.ExitUsage, "SelfWork.n"},
		{"two invocations", []string{"-prof", fresh(), "-trace", "SelfWork SelfWork"}, cli.ExitUsage, "-trace"},
		{"target never ran", []string{"-prof", fresh(), "-trace", "SelfWork(n: 7)"}, cli.ExitFailure, "no execution of SelfWork(n: 7) ran"},
	}
	for _, c := range cases {
		out := filepath.Join(testbin.TempDir(t), "out")
		args := append(append([]string{"-data", data, "-out", out}, c.args...), script)
		code, _, stderr := run(args...)
		if code != c.want || !strings.Contains(stderr, c.msg) {
			t.Errorf("%s: exit %d, want %d; stderr %q lacks %q", c.name, code, c.want, stderr, c.msg)
		}
	}
	for _, name := range []string{"prof", "a"} {
		if _, err := os.Stat(filepath.Join(data, name)); err == nil {
			t.Errorf("the refused directory %s was created inside -data", name)
		}
	}
}

func pad4(i int) string { return fmt.Sprintf("%04d", i) }

func atoi(t *testing.T, s string) int {
	t.Helper()
	i, err := strconv.Atoi(s)
	if err != nil {
		t.Fatal(err)
	}
	return i
}
