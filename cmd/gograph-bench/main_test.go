package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// twoMounts skips a test that runs the command where the graph data and the artefacts of
// a test are on one file system: the command refuses to measure there.
func twoMounts(t *testing.T) {
	t.Helper()
	d, o := report.StatMount(t.TempDir()), report.StatMount(testbin.TempDir(t))
	if d.FSID != "" && d.FSID == o.FSID {
		t.Skipf("TMPDIR and the directory of the test binaries share the mount %s: point TMPDIR to another file system", d.MountPoint)
	}
}

// buildBench builds this command with internal/testbin, outside TMPDIR.
func buildBench(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(testbin.TempDir(t), "gograph-bench")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if _, stderr, err := testbin.Go(ctx, root, "build", "-o", bin, "./cmd/gograph-bench"); err != nil {
		t.Fatalf("go build: %v\n%s", err, stderr)
	}
	return bin
}

func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

// TestExitCodes builds the binary and checks exit 0, 1 and 2 for a valid, a
// failing and an unknown-property script, 2 for -out inside -data, and 0 for
// parse and list.
func TestExitCodes(t *testing.T) {
	twoMounts(t)
	t.Parallel()
	bin := buildBench(t)
	scripts := testbin.TempDir(t)
	unknown := filepath.Join(scripts, "unknown.bench")
	if err := os.WriteFile(unknown, []byte("seed = 1\nnope = 1\n---\nSelfWork\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	noSeed := filepath.Join(scripts, "noseed.bench")
	if err := os.WriteFile(noSeed, []byte("SelfWork\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const selftest = selftestScript
	data := t.TempDir()
	outs := testbin.TempDir(t)
	cases := []struct {
		name string
		args []string
		want int
	}{
		{"valid", []string{"run", "-data", data, "-out", filepath.Join(outs, "valid"), selftest}, 0},
		{"failing", []string{"run", "-data", data, "-out", filepath.Join(outs, "failing"), "-set", "selftest.fail.round=1", selftest}, 1},
		{"unknown property", []string{"run", "-data", data, "-out", filepath.Join(outs, "unknown"), unknown}, 2},
		{"unknown -set key", []string{"run", "-data", data, "-out", filepath.Join(outs, "set"), "-set", "nope=1", selftest}, 2},
		{"missing seed", []string{"parse", noSeed}, 2},
		{"out inside data", []string{"run", "-data", data, "-out", filepath.Join(data, "out"), selftest}, 2},
		{"missing -out", []string{"run", "-data", data, selftest}, 2},
		{"parse", []string{"parse", "-set", "workers=sweep(w: 1, 8)", selftest}, 0},
		{"list", []string{"list", "-markdown"}, 0},
		{"compare -n 3", []string{"compare", "-benchstat", "true", "-base", bin, "-cand", bin, "-n", "3", "-data", data, "-out", filepath.Join(outs, "n3"), selftest}, 2},
		{"micro two trees -n 3", []string{"micro", "-benchstat", "true", "-pkgs", "./x", "-base-src", data, "-cand-src", data, "-n", "3", "-data", data, "-out", filepath.Join(outs, "m3")}, 2},
	}
	for _, c := range cases {
		cmd := exec.Command(bin, c.args...) //nolint:gosec // G204: the test runs the binary it built
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if got := exitCode(cmd.Run()); got != c.want {
			t.Errorf("%s: exit %d, want %d\nstderr: %s", c.name, got, c.want, stderr.String())
			continue
		}
		switch c.name {
		case "failing":
			if !strings.Contains(stderr.String(), "injected failure") || !strings.Contains(stderr.String(), "round 1") {
				t.Errorf("failing run did not name the failure: %s", stderr.String())
			}
		case "out inside data":
			if _, err := os.Stat(filepath.Join(data, "out")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("a refused -out was created inside -data")
			}
		case "parse":
			if !strings.Contains(stdout.String(), "# workers = sweep(w: 1, 8)") {
				t.Errorf("parse output lacks the override:\n%s", stdout.String())
			}
		case "compare -n 3", "micro two trees -n 3":
			// Audit C16: with 3 processes per side benchstat's smallest p is
			// 0.1, so no change could ever be reported.
			if !strings.Contains(stderr.String(), "-n >= 4") {
				t.Errorf("%s was not refused for its sample count: %s", c.name, stderr.String())
			}
		case "list":
			if !strings.Contains(stdout.String(), "| `SelfWork` |") || !strings.Contains(stdout.String(), "| `seed` |") {
				t.Errorf("list output:\n%s", stdout.String())
			}
		}
	}
}

// TestInterruptFlushesAndExits130: SIGINT cancels the run, the records so far
// are flushed and the stream ends with status cancelled.
func TestInterruptFlushesAndExits130(t *testing.T) {
	twoMounts(t)
	t.Parallel()
	bin := buildBench(t)
	script := filepath.Join(testbin.TempDir(t), "long.bench")
	if err := os.WriteFile(script, []byte("seed = 1\n---\n{ \"Long\" { SelfWork(n: 10) } : 50 : 100/s } : 1000\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(testbin.TempDir(t), "out")
	cmd := exec.Command(bin, "run", "-data", t.TempDir(), "-out", out, script) //nolint:gosec // G204: the test runs the binary it built
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Wait until the run is under way: the header file exists.
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(out, "header.json")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatal("the run never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(700 * time.Millisecond) // past the first 500ms paced sequence
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	if got := exitCode(cmd.Wait()); got != 130 {
		t.Fatalf("exit %d after SIGINT, want 130", got)
	}
	recs, err := os.ReadFile(filepath.Join(out, "records.jsonl")) //nolint:gosec // G304: the test's own output directory
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(recs, []byte(`"type":"record"`)) || !bytes.Contains(recs, []byte(`{"type":"end","status":"cancelled"`)) {
		t.Fatalf("record stream does not end cancelled after records:\n%s", recs[max(0, len(recs)-300):])
	}
}

const selftestScript = "../../bench/perf/scripts/selftest.bench"

// requireBenchstat skips when the external benchstat binary is absent (an
// environment precondition of sample, compare and micro).
func requireBenchstat(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("benchstat"); err != nil {
		home, _ := os.UserHomeDir() // an empty home only fails the stat below
		if _, err := os.Stat(filepath.Join(home, "go", "bin", "benchstat")); err != nil {
			t.Skip("benchstat not installed: go install golang.org/x/perf/cmd/benchstat@latest")
		}
	}
}

// runBench runs bin with args in dir (empty: the package directory) and env
// (nil: inherited) and returns the exit code and stderr.
func runBench(t *testing.T, bin, dir string, env []string, args ...string) (int, string) {
	t.Helper()
	cmd := exec.Command(bin, args...) //nolint:gosec // G204: the test runs the binary it built
	cmd.Dir, cmd.Env = dir, env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	return exitCode(cmd.Run()), stderr.String()
}

// keysWithUnit returns the names of the benchmark lines of a sample file
// that carry unit.
func keysWithUnit(t *testing.T, path, unit string) map[string]bool {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own output
	if err != nil {
		t.Fatal(err)
	}
	keys := make(map[string]bool)
	for line := range strings.Lines(string(b)) {
		if f := strings.Fields(line); len(f) > 0 && strings.HasPrefix(line, "Benchmark") && slices.Contains(f, unit) {
			keys[f[0]] = true
		}
	}
	return keys
}

// linesPerKey counts the benchmark lines of a sample file per name.
func linesPerKey(t *testing.T, path string) map[string]int {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: the test's own output
	if err != nil {
		t.Fatal(err)
	}
	n := make(map[string]int)
	for line := range strings.Lines(string(b)) {
		if strings.HasPrefix(line, "Benchmark") {
			n[strings.Fields(line)[0]]++
		}
	}
	return n
}

// TestSample: three processes give three lines per key and one warm-up row
// per task and round; a child failing in process 2 and a digest differing in
// process 2 both exit 1.
func TestSample(t *testing.T) {
	twoMounts(t)
	t.Parallel()
	requireBenchstat(t)
	bin := buildBench(t)
	outs := testbin.TempDir(t)

	out := filepath.Join(outs, "ok")
	if code, stderr := runBench(t, bin, "", nil, "sample", "-n", "3", "-data", t.TempDir(), "-out", out, selftestScript); code != 0 {
		t.Fatalf("sample exited %d:\n%s", code, stderr)
	}
	keys := linesPerKey(t, filepath.Join(out, "samples.txt"))
	if len(keys) == 0 {
		t.Fatal("samples.txt holds no benchmark line")
	}
	// warmup.tsv has a row per task and round whose lines carry ns/op: a
	// mixed-unit sequence ("Selftest") has no count, so no time per op.
	perOp := keysWithUnit(t, filepath.Join(out, "samples.txt"), "ns/op")
	tasks := make(map[string]bool)
	for k, n := range keys {
		if n != 3 {
			t.Errorf("%s: %d lines, want 3", k, n)
		}
		task, round, ok := strings.Cut(k, "/round=")
		if !ok {
			t.Fatalf("key %s has no round", k)
		}
		if perOp[k] {
			tasks[task+" "+strings.Split(round, "/")[0]] = true
		}
	}
	warm, err := os.ReadFile(filepath.Join(out, "warmup.tsv")) //nolint:gosec // G304: the test's own output
	if err != nil {
		t.Fatal(err)
	}
	rows := strings.Split(strings.TrimSpace(string(warm)), "\n")[1:]
	if len(rows) != len(tasks) {
		t.Errorf("warmup.tsv has %d rows, want one per task and round (%d)", len(rows), len(tasks))
	}
	for _, r := range rows {
		f := strings.Split(r, "\t")
		if len(f) != 5 || !tasks[f[0]+" "+f[1]] || f[2] != "3" {
			t.Errorf("warmup.tsv row %q", r)
		}
	}
	for _, f := range []string{"summary.txt", "processes.tsv"} {
		if fi, err := os.Stat(filepath.Join(out, f)); err != nil || fi.Size() == 0 {
			t.Errorf("%s missing or empty: %v", f, err)
		}
	}

	for _, c := range []struct{ name, set, want string }{
		{"child failure", "2:selftest.fail.round=0", "p2 exited 1"},
		{"digest", "2:seed=7", "digest"},
	} {
		code, stderr := runBench(t, bin, "", nil, "sample", "-n", "3", "-data", t.TempDir(), "-out", filepath.Join(outs, c.name), "-proc-set", c.set, selftestScript)
		if code != 1 || !strings.Contains(stderr, c.want) || (c.name == "digest" && !strings.Contains(stderr, "key BenchmarkPerf/")) {
			t.Errorf("%s: exit %d, want 1 naming %q:\n%s", c.name, code, c.want, stderr)
		}
	}
}

// TestCompare: the same binary twice runs ABBAABBA and exits 0; a count change
// or a skipped key on the candidate exits 3 naming the key; a slowdown with
// -threshold 1 is marked and exits 0.
func TestCompare(t *testing.T) {
	twoMounts(t)
	t.Parallel()
	requireBenchstat(t)
	bin := buildBench(t)
	outs := testbin.TempDir(t)
	cases := []struct {
		name string
		args []string
		want int
		msg  string
	}{
		{"same", nil, 0, ""},
		{"count", []string{"-base-set", "workers=4", "-cand-set", "workers=8"}, 3, "count 2000 in base/p1, 4000 in cand/p1"},
		{"skipped key", []string{"-cand-set", "workers=sweep(w: 1, 8)"}, 3, "/round=1/w=4 ran in base/p1 but is absent from cand/p1"},
		{"threshold", []string{"-threshold", "1", "-cand-set", "fsync.latency=true"}, 0, ""},
	}
	for _, c := range cases {
		out := filepath.Join(outs, c.name)
		args := append([]string{"compare", "-base", bin, "-cand", bin, "-n", "4", "-data", t.TempDir(), "-out", out}, c.args...)
		code, stderr := runBench(t, bin, "", nil, append(args, selftestScript)...)
		if code != c.want || !strings.Contains(stderr, c.msg) {
			t.Errorf("%s: exit %d, want %d with %q:\n%s", c.name, code, c.want, c.msg, stderr)
			continue
		}
		switch c.name {
		case "same":
			order, err := os.ReadFile(filepath.Join(out, "order.txt")) //nolint:gosec // G304: the test's own output
			if err != nil || strings.TrimSpace(string(order)) != "ABBAABBA" {
				t.Errorf("order.txt = %q, %v; want ABBAABBA", order, err)
			}
			for _, f := range []string{"compare.txt", "compare.md", "base.txt", "cand.txt"} {
				if _, err := os.Stat(filepath.Join(out, f)); err != nil {
					t.Errorf("%s: %v", f, err)
				}
			}
		case "threshold":
			md, err := os.ReadFile(filepath.Join(out, "compare.md")) //nolint:gosec // G304: the test's own output
			if err != nil {
				t.Fatal(err)
			}
			var marked bool
			for line := range strings.Lines(string(md)) {
				if strings.Contains(line, "SelfFixture") && strings.Contains(line, "| ns/op |") && strings.Contains(line, "above threshold, worse") {
					marked = true
				}
			}
			if !marked {
				t.Errorf("compare.md marks no SelfFixture slowdown:\n%s", md)
			}
		}
	}
}

// microEnv is the environment of a micro run: TMPDIR and GOTMPDIR dropped so
// the go command builds with the machine's configured GOTMPDIR, never on the
// test's RAM-drive TMPDIR.
func microEnv() []string {
	return slices.DeleteFunc(os.Environ(), func(e string) bool {
		return strings.HasPrefix(e, "TMPDIR=") || strings.HasPrefix(e, "GOTMPDIR=")
	})
}

// writeModule writes a one-package module whose test file declares the named
// benchmarks.
func writeModule(t *testing.T, dir string, benches ...string) {
	t.Helper()
	var src strings.Builder
	src.WriteString("package m\n\nimport \"testing\"\n\nvar sink int\n")
	for _, b := range benches {
		fmt.Fprintf(&src, "\nfunc Benchmark%s(b *testing.B) {\n\tfor i := range b.N {\n\t\tsink += i\n\t}\n}\n", b)
	}
	for name, body := range map[string]string{
		"go.mod":    "module example.com/m\n\ngo 1.24\n",
		"m.go":      "package m\n",
		"m_test.go": src.String(),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestMicro: -pkgs ./ds/ gives three lines per benchmark for its three
// benchmarks; the same tree as base and candidate compares with exit 0; a
// benchmark missing from the candidate exits 3.
func TestMicro(t *testing.T) {
	twoMounts(t)
	t.Parallel()
	requireBenchstat(t)
	bin := buildBench(t)
	outs := testbin.TempDir(t)
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(outs, "ds")
	if code, stderr := runBench(t, bin, root, microEnv(), "micro", "-n", "3", "-pkgs", "./ds/", "-benchtime", "1x", "-data", t.TempDir(), "-out", out); code != 0 {
		t.Fatalf("micro exited %d:\n%s", code, stderr)
	}
	keys := linesPerKey(t, filepath.Join(out, "samples.txt"))
	if len(keys) != 3 {
		t.Errorf("samples.txt has %d benchmarks, want 3: %v", len(keys), keys)
	}
	for k, n := range keys {
		if n != 3 {
			t.Errorf("%s: %d lines, want 3", k, n)
		}
	}

	out = filepath.Join(outs, "same")
	if code, stderr := runBench(t, bin, root, microEnv(), "micro", "-n", "4", "-pkgs", "./ds/", "-bench", "Slice", "-benchtime", "1x",
		"-base-src", root, "-cand-src", root, "-data", t.TempDir(), "-out", out); code != 0 {
		t.Fatalf("micro on one tree twice exited %d:\n%s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(out, "compare.txt")); err != nil {
		t.Error(err)
	}

	srcs := testbin.TempDir(t)
	base, cand := filepath.Join(srcs, "base"), filepath.Join(srcs, "cand")
	for _, d := range []string{base, cand} {
		if err := os.Mkdir(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	writeModule(t, base, "Kept", "Dropped")
	writeModule(t, cand, "Kept")
	code, stderr := runBench(t, bin, root, microEnv(), "micro", "-n", "4", "-pkgs", "./...", "-benchtime", "1x",
		"-base-src", base, "-cand-src", cand, "-data", t.TempDir(), "-out", filepath.Join(outs, "missing"))
	if code != 3 || !strings.Contains(stderr, "BenchmarkDropped") {
		t.Errorf("missing benchmark: exit %d, want 3 naming BenchmarkDropped:\n%s", code, stderr)
	}
}
