package execution_test

import (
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

// loadtestReads is the shipped load test's reads per block.
const loadtestReads = 9

// loadtestWidths are the shipped load test's levels, in round order.
var loadtestWidths = []int{1, 8, 64, 256, 1024}

// loadtestSweep is the script line that declares loadtestWidths.
const loadtestSweep = "workers = sweep(w: 1, 8, 64, 256, 1024)"

// shortBlocks is the blocks per level of the short-layer load test. Every
// published level keeps its width; 64 blocks fill every worker of the
// width-64 level, give each width-8 worker eight blocks (the Index+Width
// stride) and leave 64 writers concurrent with the background checkpoint at
// widths 64, 256 and 1024. The shipped 1024 blocks run in the soak layer
// (TestLoadTestScriptFull).
const shortBlocks = 64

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
// to shortBlocks blocks per level, at scale tiny with the seeded fsync latency
// on; see checkLoadTest for what it proves.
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

// checkLoadTest runs script at scale tiny twice: run A as shipped, at the
// loadtestWidths levels, and run B with every level at width 1. Every run
// verifies each read against loadtest.golden and ends every level with
// StoreOpen's reopen check (a failure exits non-zero, failing perftest.Run).
// Every level of both runs executes blocks*loadtestReads reads and blocks
// writes. Every level does the same work: each worker w of a width-W level
// executes blocks w, w+W, … in order, and its read and write records (path,
// count, digest) are those of the same blocks at width 1 (run B's levels and
// level 0 of run A). Run A's level 0 equals run B's, so two runs do identical
// work at every level. The background checkpoint count varies and is only
// reported.
func checkLoadTest(t *testing.T, script string, blocks int) {
	t.Helper()
	if !strings.Contains(mustRead(t, script), loadtestSweep) {
		t.Fatalf("%s lacks %q", script, loadtestSweep)
	}
	// The two runs execute concurrently. Records are read inside each
	// subtest: its output directory is removed when the subtest ends.
	var ops [2]map[string][]perftest.Record
	sets := [2][]string{{"scale=tiny"}, {"scale=tiny", "workers=1"}}
	t.Run("runs", func(t *testing.T) {
		for i := range ops {
			t.Run(string(rune('A'+i)), func(t *testing.T) {
				t.Parallel()
				ops[i] = mixedOps(t, perftest.Run(t, script, sets[i]...))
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
			if len(got) != len(loadtestWidths) {
				t.Fatalf("%s records in %d levels, want %d: %v", kind, len(got), len(loadtestWidths), got)
			}
			for round, c := range got {
				if c != n {
					t.Fatalf("level %d: %d %s records, want %d", round, c, kind, n)
				}
			}
		}
	}
	serial := make([]int, len(loadtestWidths))
	for i := range serial {
		serial[i] = 1
	}
	for kind, per := range map[string]int{"Read": loadtestReads, "Write": 1} {
		// Level 0 of run A: width 1, so one worker runs the blocks in order.
		ref := slices.DeleteFunc(slices.Clone(a[kind]), func(r perftest.Record) bool { return r.Round != 0 })
		requireStride(t, "run A "+kind, a[kind], ref, loadtestWidths, blocks, per)
		requireStride(t, "run B "+kind, b[kind], ref, serial, blocks, per)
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

// requireStride fails the test unless, at every level (round) r of width
// widths[r], recs holds for each worker w < min(width, blocks) exactly the
// records of blocks w, w+width, … in that order, block k's being
// ref[k*per:(k+1)*per] (path, count and digest compared), and none for any
// other worker.
func requireStride(t *testing.T, what string, recs, ref []perftest.Record, widths []int, blocks, per int) {
	t.Helper()
	byLevel := map[int]map[int][]perftest.Record{}
	for _, r := range recs {
		if byLevel[r.Round] == nil {
			byLevel[r.Round] = map[int][]perftest.Record{}
		}
		byLevel[r.Round][r.Worker] = append(byLevel[r.Round][r.Worker], r)
	}
	if len(ref) != blocks*per || len(byLevel) != len(widths) {
		t.Fatalf("%s: %d reference records for %d blocks, %d levels for %d widths", what, len(ref), blocks, len(byLevel), len(widths))
	}
	for round, width := range widths {
		workers := byLevel[round]
		if len(workers) != min(width, blocks) {
			t.Fatalf("%s: level %d (width %d): %d workers recorded, want %d", what, round, width, len(workers), min(width, blocks))
		}
		for w, got := range workers {
			var exp []perftest.Record
			for k := w; k < blocks; k += width {
				exp = append(exp, ref[k*per:(k+1)*per]...)
			}
			if len(got) != len(exp) {
				t.Fatalf("%s: level %d (width %d) worker %d: %d records, want %d", what, round, width, w, len(got), len(exp))
			}
			for i := range got {
				if got[i].Path != exp[i].Path || got[i].Count != exp[i].Count || got[i].Digest != exp[i].Digest {
					t.Fatalf("%s: level %d (width %d) worker %d record %d is not block %d's at width 1:\n%+v\n%+v",
						what, round, width, w, i, w+(i/per)*width, got[i], exp[i])
				}
			}
		}
	}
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
