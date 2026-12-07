package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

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
	const selftest = "../../bench/perf/scripts/selftest.bench"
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
