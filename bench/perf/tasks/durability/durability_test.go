package durability_test

import (
	"bufio"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

func script(name string) string {
	return filepath.Join("..", "..", "scripts", "durability", name+".bench")
}

// commitSweep keeps the commit script's published levels to the two the
// acceptance criteria name, so the package stays under its time budget.
const commitSweep = "workers=sweep(w: 1, 64)"

// TestScriptsTiny runs every durability script twice at scale=tiny: each run
// ends with StoreOpen's reopen check (a failure exits non-zero, failing
// perftest.Run), and the two runs must do identical work.
func TestScriptsTiny(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"wal", "checkpoint", "recovery", "commit"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			set := []string{"scale=tiny"}
			if name == "commit" {
				set = append(set, commitSweep)
			}
			a := perftest.Run(t, script(name), set...)
			b := perftest.Run(t, script(name), set...)
			perftest.RequireIdenticalWork(t, a, b)
			if name == "commit" {
				requireGroupCommitP99(t, a)
			}
		})
	}
}

// requireGroupCommitP99 checks bench.txt: every width-64 GroupCommit parallel
// block ("[ GroupCommit > : ${workers}") carries a non-zero p99.
func requireGroupCommitP99(t *testing.T, out string) {
	t.Helper()
	f, err := os.Open(filepath.Join(out, report.BenchFile)) //nolint:gosec // G304: the test's own run output
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	found := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.Contains(line, "/GroupCommit/Par_") || !strings.Contains(line, "/w=64") {
			continue
		}
		found = true
		fields := strings.Fields(line)
		for i, fld := range fields {
			if fld == "p99-ns" {
				p99, err := strconv.ParseInt(fields[i-1], 10, 64)
				if err != nil || p99 <= 0 {
					t.Fatalf("GroupCommit at w=64: p99-ns %q, want > 0:\n%s", fields[i-1], line)
				}
			}
		}
		if !strings.Contains(line, "p99-ns") {
			t.Fatalf("GroupCommit at w=64 has no latency histogram:\n%s", line)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("no GroupCommit record at w=64 in bench.txt")
	}
}

// runExit runs a script through the CLI and returns its exit code and stderr.
func runExit(t *testing.T, path string, set ...string) (int, string) {
	t.Helper()
	args := make([]string, 0, 6+2*len(set))
	args = append(args, "run", "-data", t.TempDir(), "-out", filepath.Join(testbin.TempDir(t), "out"))
	for _, s := range set {
		args = append(args, "-set", s)
	}
	args = append(args, path)
	var stdout, stderr bytes.Buffer
	return cli.Main(context.Background(), args, &stdout, &stderr), stderr.String()
}

// TestDroppedCommitFailsRun proves the verifier: one acknowledged commit the
// store never received (the fault hook) must make the run exit 1.
func TestDroppedCommitFailsRun(t *testing.T) {
	t.Parallel()
	code, stderr := runExit(t, script("recovery"), "scale=tiny", "durability.fault.drop=7")
	if code != cli.ExitFailure || !strings.Contains(stderr, "acknowledged commit c/7 not recovered") {
		t.Fatalf("exit %d, want %d with the missing commit named:\n%s", code, cli.ExitFailure, stderr)
	}
}

// TestFsyncLatencyNeedsSeed proves the mandatory seed: fsync latency without
// fsync.seed fails the run before any commit.
func TestFsyncLatencyNeedsSeed(t *testing.T) {
	t.Parallel()
	code, stderr := runExit(t, script("commit"), "scale=tiny", "workers=1", "fsync.seed=0")
	if code != cli.ExitFailure || !strings.Contains(stderr, "needs a non-zero fsync.seed") {
		t.Fatalf("exit %d, want %d with the seed rule:\n%s", code, cli.ExitFailure, stderr)
	}
}
