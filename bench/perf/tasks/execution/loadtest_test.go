package execution_test

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/perftest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

const loadtestScript = "../../scripts/mixed/loadtest.bench"

// Shape of the shipped load test: levels, and reads per block.
const (
	loadtestLevels = 5
	loadtestReads  = 9
)

// shortBlocks is the blocks per level of the short-layer load test. Every
// published level keeps its width; 128 blocks still give each width-64 worker
// two blocks (the Index+Width stride) and leave 128 writers concurrent with
// the background checkpoint at widths 256 and 1024. The shipped 1024 blocks
// run in the soak layer (TestLoadTestScriptFull).
const shortBlocks = 128

// mixedOps returns the Read/CypherMixed and Write/CypherMixed records of a
// run, keyed by kind, in perftest work order (path, round, worker, then each
// worker's execution order).
func mixedOps(t *testing.T, out string) map[string][]perftest.Record {
	t.Helper()
	recs, err := perftest.ReadRecords(out)
	if err != nil {
		t.Fatal(err)
	}
	ops := map[string][]perftest.Record{}
	for _, r := range recs {
		// Task paths carry their parameters ("…/Read/CypherMixed(op: \"read\")");
		// "…/Read" alone is the per-block sequence record.
		switch {
		case strings.Contains(r.Path, "/Read/CypherMixed("):
			ops["Read"] = append(ops["Read"], r)
		case strings.Contains(r.Path, "/Write/CypherMixed("):
			ops["Write"] = append(ops["Write"], r)
		case strings.HasSuffix(r.Path, "/StoreOpen"):
			ops["StoreOpen"] = append(ops["StoreOpen"], r)
		case strings.HasSuffix(r.Path, "/Checkpoint"):
			ops["Checkpoint"] = append(ops["Checkpoint"], r)
		}
	}
	return ops
}

// perRound counts records per round.
func perRound(recs []perftest.Record) map[int]int {
	n := map[int]int{}
	for _, r := range recs {
		n[r.Round]++
	}
	return n
}

// TestLoadTestScript runs the shipped load test, with CypherMixedEngine cut
// to shortBlocks blocks per level, twice at scale tiny with the seeded fsync
// latency on; see checkLoadTest for what it proves.
func TestLoadTestScript(t *testing.T) {
	t.Parallel()
	body := mustRead(t, loadtestScript)
	edited := strings.Replace(body, "  CypherMixedEngine\n", "  CypherMixedEngine(blocks: "+strconv.Itoa(shortBlocks)+")\n", 1)
	if edited == body {
		t.Fatal("loadtest.bench has no bare CypherMixedEngine line to cut to shortBlocks")
	}
	script := filepath.Join(testbin.TempDir(t), "loadtest.bench")
	if err := os.WriteFile(script, []byte(edited), 0o600); err != nil {
		t.Fatal(err)
	}
	checkLoadTest(t, script, shortBlocks)
}

// checkLoadTest runs script twice at scale tiny. Every run verifies each read
// against loadtest.golden and ends every level with StoreOpen's reopen check
// (a failure exits non-zero, failing perftest.Run). Every one of the
// loadtestLevels levels executes blocks*loadtestReads reads and blocks writes,
// and the read and write records (counts and digests, per worker) are
// identical across the two runs. The background checkpoint count varies and
// is only reported.
func checkLoadTest(t *testing.T, script string, blocks int) {
	t.Helper()
	// The two runs execute concurrently: the width-1 level is serial, so
	// overlapping the runs halves the wall time. Each run's own work is
	// unchanged (the records compared are per worker). Records are read
	// inside each subtest: its output directory is removed when the subtest
	// ends.
	var ops [2]map[string][]perftest.Record
	t.Run("runs", func(t *testing.T) {
		for i := range ops {
			t.Run(string(rune('A'+i)), func(t *testing.T) {
				t.Parallel()
				ops[i] = mixedOps(t, perftest.Run(t, script, "scale=tiny"))
			})
		}
	})
	if t.Failed() {
		return
	}
	a, b := ops[0], ops[1]
	want := map[string]int{"Read": blocks * loadtestReads, "Write": blocks, "StoreOpen": 1}
	for kind, n := range want {
		for _, ops := range []map[string][]perftest.Record{a, b} {
			got := perRound(ops[kind])
			if len(got) != loadtestLevels {
				t.Fatalf("%s records in %d levels, want %d: %v", kind, len(got), loadtestLevels, got)
			}
			for round, c := range got {
				if c != n {
					t.Fatalf("level %d: %d %s records, want %d", round, c, kind, n)
				}
			}
		}
	}
	for _, kind := range []string{"Read", "Write"} {
		x, y := sortedWork(a[kind]), sortedWork(b[kind])
		for i := range x {
			if x[i].Path != y[i].Path || x[i].Round != y[i].Round || x[i].Worker != y[i].Worker || x[i].Count != y[i].Count || x[i].Digest != y[i].Digest {
				t.Fatalf("%s record %d differs between runs:\n%+v\n%+v", kind, i, x[i], y[i])
			}
		}
	}
	ckpt := func(recs []perftest.Record) []int64 {
		n := make([]int64, 0, len(recs))
		for _, r := range recs {
			n = append(n, r.Count)
		}
		return n
	}
	t.Logf("background checkpoints per level (reported, not asserted): run A %v, run B %v", ckpt(a["Checkpoint"]), ckpt(b["Checkpoint"]))
}

// sortedWork orders records by round and worker, keeping each worker's
// execution order (its file order), so the order does not depend on
// scheduling.
func sortedWork(recs []perftest.Record) []perftest.Record {
	out := slices.Clone(recs)
	slices.SortStableFunc(out, func(x, y perftest.Record) int {
		return cmp.Or(cmp.Compare(x.Round, y.Round), cmp.Compare(x.Worker, y.Worker))
	})
	return out
}

// TestLoadTestHeaderCommand: the script's header holds the full-scale
// sampling command.
func TestLoadTestHeaderCommand(t *testing.T) {
	t.Parallel()
	if body := mustRead(t, loadtestScript); !strings.Contains(body, "#   gograph-bench sample -n 6 ") {
		t.Fatal("loadtest.bench header lacks the full-scale 'gograph-bench sample -n 6' command")
	}
}

// TestLoadTestGoldenMismatch: one edited golden digest fails the run with
// exit 1, naming the query file, so the per-read check is live.
func TestLoadTestGoldenMismatch(t *testing.T) {
	t.Parallel()
	dir := testbin.TempDir(t)
	lines := strings.Split(mustRead(t, "../../scripts/mixed/loadtest.golden"), "\n")
	for i, l := range lines {
		if f := strings.Fields(l); len(f) == 4 && f[0] == "ldbc-n200-d4-s20261207" {
			f[3] = "0123456789abcdef"
			lines[i] = strings.Join(f, " ")
		}
	}
	golden := filepath.Join(dir, "edited.golden")
	if err := os.WriteFile(golden, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	body := strings.Replace(mustRead(t, loadtestScript), "  CypherMixedEngine\n", "  CypherMixedEngine(golden: \""+golden+"\", blocks: 2)\n", 1)
	body = strings.Replace(body, "sweep(w: 1, 8, 64, 256, 1024)", "1", 1)
	script := filepath.Join(dir, "edited.bench")
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stderr, _ := run(t, script, "scale=tiny")
	if code != cli.ExitFailure || !strings.Contains(stderr, ".cypher") {
		t.Fatalf("exit %d, want %d naming the query file:\n%s", code, cli.ExitFailure, stderr)
	}
}
