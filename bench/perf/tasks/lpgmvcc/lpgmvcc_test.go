package lpgmvcc_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

const scripts = "../../scripts/lpgmvcc/"

// TestDisjointScriptsDoIdenticalWork: every disjoint-key script runs at tiny
// scale across the full worker sweep with its invariants verified (MVCCVerify,
// SnapshotCheck), and two runs record identical count and digest columns.
func TestDisjointScriptsDoIdenticalWork(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"disjoint", "snapshot", "schema"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			script := scripts + name + ".bench"
			a := perftest.Run(t, script, "scale=tiny")
			b := perftest.Run(t, script, "scale=tiny")
			perftest.RequireIdenticalWork(t, a, b)
		})
	}
}

// expectedSum returns the sum of the "expected" column over the run's records.
func expectedSum(t *testing.T, out string) int64 {
	t.Helper()
	f, err := os.Open(filepath.Join(out, "records.jsonl")) //nolint:gosec // G304: this test's own run output
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var sum int64
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var r struct {
			Type     string `json:"type"`
			Expected int64  `json:"expected"`
		}
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		if r.Type == "record" {
			sum += r.Expected
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return sum
}

// TestHotKeysCountConflicts: under hot keys serialization conflicts are
// expected outcomes; the run exits 0 and records them. A loaded host can
// serialise the workers, so the run is repeated a bounded number of times
// until a conflict is observed.
func TestHotKeysCountConflicts(t *testing.T) {
	t.Parallel()
	for attempt := range 3 {
		out := perftest.Run(t, scripts+"hot.bench", "scale=tiny")
		if n := expectedSum(t, out); n > 0 {
			return
		}
		t.Logf("attempt %d: no conflict observed", attempt)
	}
	t.Fatal("three hot-key runs recorded no expected conflict")
}

// TestUnexpectedErrorFailsRun: an error that is not listed as expected fails
// the run with exit code 1, also under hot keys.
func TestUnexpectedErrorFailsRun(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	args := []string{"run", "-data", t.TempDir(), "-out", filepath.Join(testbin.TempDir(t), "out"),
		"-set", "scale=tiny", "-set", "lpgmvcc.fail.round=1", scripts + "hot.bench"}
	if code := cli.Main(context.Background(), args, &stdout, &stderr); code != cli.ExitFailure {
		t.Fatalf("exit %d, want %d:\n%s", code, cli.ExitFailure, stderr.String())
	}
	if !strings.Contains(stderr.String(), "injected failure") {
		t.Fatalf("stderr does not name the injected failure:\n%s", stderr.String())
	}
}
