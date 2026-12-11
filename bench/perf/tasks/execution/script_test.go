package execution_test

import (
	"bufio"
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
)

const (
	readScript     = "../../scripts/execution/ldbc-read.bench"
	writeScript    = "../../scripts/execution/ldbc-write.bench"
	builtinsScript = "../../scripts/execution/builtins.bench"
)

// run runs a script through gograph-bench run and returns its exit code,
// stderr and out directory.
func run(t *testing.T, script string, sets ...string) (int, string, string) {
	t.Helper()
	out := filepath.Join(testbin.TempDir(t), "out")
	args := make([]string, 0, 6+2*len(sets))
	args = append(args, "run", "-data", t.TempDir(), "-out", out)
	for _, s := range sets {
		args = append(args, "-set", s)
	}
	args = append(args, script)
	var stdout, stderr bytes.Buffer
	code := cli.Main(context.Background(), args, &stdout, &stderr)
	return code, stderr.String(), out
}

// rawRecords reads every record line of a run with its expected-error count.
type rawRecord struct {
	Type     string `json:"type"`
	Task     string `json:"task"`
	Round    int    `json:"round"`
	Count    int64  `json:"count"`
	Expected int64  `json:"expected"`
}

func rawRecords(t *testing.T, out string) []rawRecord {
	t.Helper()
	f, err := os.Open(filepath.Join(out, report.RecordsFile)) //nolint:gosec // G304: the test's own run output
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var recs []rawRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var r rawRecord
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatal(err)
		}
		if r.Type == "record" {
			recs = append(recs, r)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return recs
}

// TestReadScript: ldbc-read.bench at tiny verifies every execution against the
// golden file, two runs do identical work, every level returns the same rows,
// and the header declares the caches.
func TestReadScript(t *testing.T) {
	t.Parallel()
	a := perftest.Run(t, readScript)
	b := perftest.Run(t, readScript)
	perftest.RequireIdenticalWork(t, a, b)

	perRound := map[int]int64{}
	for _, r := range rawRecords(t, a) {
		if r.Task == "Q" {
			perRound[r.Round] += r.Count
		}
	}
	if len(perRound) != 5 {
		t.Fatalf("Q records in %d rounds, want 5 (one per level): %v", len(perRound), perRound)
	}
	for round, rows := range perRound {
		if rows == 0 || rows != perRound[0] {
			t.Fatalf("level %d returned %d rows, level 0 %d", round, rows, perRound[0])
		}
	}
	hdr, err := os.ReadFile(filepath.Join(a, report.HeaderFile)) //nolint:gosec // G304: the test's own run output
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"cypher/plan_cache"`, `"cypher/csr_pair_cache"`, `"state": "warm"`} {
		if !bytes.Contains(hdr, []byte(want)) && !bytes.Contains(hdr, []byte(strings.ReplaceAll(want, " ", ""))) {
			t.Fatalf("header lacks %s:\n%s", want, hdr)
		}
	}
}

// TestReadGoldenMismatch: one edited golden digest fails the run with exit 1,
// naming the query file.
func TestReadGoldenMismatch(t *testing.T) {
	t.Parallel()
	dir := testbin.TempDir(t)
	src, err := os.ReadFile("../../scripts/execution/ldbc-read.golden")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(src), "\n")
	edited := false
	for i, l := range lines {
		if f := strings.Fields(l); len(f) == 4 && f[0] == "ldbc-snb-n300-d4-s20261207" && strings.HasPrefix(f[1], "ic13@") {
			f[3] = "0123456789abcdef"
			lines[i], edited = strings.Join(f, " "), true
		}
	}
	if !edited {
		t.Fatal("no tiny ic13 line in the golden file")
	}
	golden := filepath.Join(dir, "edited.golden")
	if err := os.WriteFile(golden, []byte(strings.Join(lines, "\n")), 0o600); err != nil { //nolint:gosec // G703: a testbin temporary file
		t.Fatal(err)
	}
	script := filepath.Join(dir, "edited.bench")
	body := strings.Replace(mustRead(t, readScript), "  CypherQueries\n", "  CypherQueries(golden: \""+golden+"\", reps: 1)\n", 1)
	body = strings.Replace(body, "sweep(w: 1, 8, 64, 256, 1024)", "1", 1)
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stderr, _ := run(t, script)
	if code != cli.ExitFailure || !strings.Contains(stderr, "ic13.cypher") {
		t.Fatalf("exit %d, want %d naming ic13.cypher:\n%s", code, cli.ExitFailure, stderr)
	}
}

// TestPlanGoldenMismatch: an edited EXPLAIN or PROFILE golden digest — a
// changed plan — fails the run with exit 1 naming the rendering (rmp #3279,
// R4: the renderings were compared only between runs).
func TestPlanGoldenMismatch(t *testing.T) {
	t.Parallel()
	for _, stage := range []struct{ prefix, task string }{{"explain/", "CypherExplain"}, {"profile/", "CypherProfile"}} {
		t.Run(stage.task, func(t *testing.T) {
			t.Parallel()
			dir := testbin.TempDir(t)
			src, err := os.ReadFile("../../scripts/execution/builtins.golden")
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(string(src), "\n")
			edited := false
			for i, l := range lines {
				if f := strings.Fields(l); len(f) == 4 && f[0] == "ldbc-snb-n300-d4-s20261207" && strings.HasPrefix(f[1], stage.prefix+"ic1@") {
					f[3] = "0123456789abcdef"
					lines[i], edited = strings.Join(f, " "), true
				}
			}
			if !edited {
				t.Fatalf("no tiny %sic1 line in the golden file", stage.prefix)
			}
			golden := filepath.Join(dir, "edited.golden")
			if err := os.WriteFile(golden, []byte(strings.Join(lines, "\n")), 0o600); err != nil { //nolint:gosec // G703: a testbin temporary file
				t.Fatal(err)
			}
			script := filepath.Join(dir, "edited.bench")
			body := strings.Replace(mustRead(t, builtinsScript), "{ "+stage.task+" }", "{ "+stage.task+"(golden: \""+golden+"\") }", 1)
			body = strings.Replace(body, "sweep(w: 1, 8)", "1", 1)
			if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			code, stderr, _ := run(t, script)
			if code != cli.ExitFailure || !strings.Contains(stderr, stage.prefix+"ic1@") {
				t.Fatalf("exit %d, want %d naming %sic1:\n%s", code, cli.ExitFailure, stage.prefix, stderr)
			}
		})
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: a shipped script path
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestColdPlanCacheSerial: CypherQueryCold (plan cache cleared in setup) in
// a parallel block fails at bind time with exit 2; serially it runs, and a
// cold engine read by the warm CypherQuery is refused.
func TestColdPlanCacheSerial(t *testing.T) {
	t.Parallel()
	script := filepath.Join(testbin.TempDir(t), "cold.bench")
	write := func(body string) {
		if err := os.WriteFile(script, []byte("seed = 1\nscale = tiny\n---\nCypherEngine(plancache: \"cold\", target: \"memory\")\nCypherQueries(golden: \"\", width: 1, reps: 1)\n"+body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("[ { CypherQueryCold } : * ] : 2\n")
	if code, stderr, _ := run(t, script); code != cli.ExitUsage || !strings.Contains(stderr, "task CypherQueryCold is serial") {
		t.Fatalf("parallel: exit %d, want %d refusing at bind:\n%s", code, cli.ExitUsage, stderr)
	}
	write("{ CypherQueryCold } : *\n")
	if code, stderr, _ := run(t, script); code != cli.ExitOK {
		t.Fatalf("serial: exit %d:\n%s", code, stderr)
	}
	write("{ CypherQuery } : *\n")
	if code, stderr, _ := run(t, script); code != cli.ExitFailure || !strings.Contains(stderr, "is read with CypherQueryCold") {
		t.Fatalf("warm task on a cold engine: exit %d:\n%s", code, stderr)
	}
}

// TestBindChecksParams: an invalid parameter value fails at bind time.
func TestBindChecksParams(t *testing.T) {
	t.Parallel()
	script := filepath.Join(testbin.TempDir(t), "bad.bench")
	if err := os.WriteFile(script, []byte("seed = 1\n---\nCypherEngine(plancache: \"tepid\")\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, stderr, _ := run(t, script); code != cli.ExitUsage || !strings.Contains(stderr, "tepid") {
		t.Fatalf("exit %d, want %d:\n%s", code, cli.ExitUsage, stderr)
	}
}

// TestListShowsFamily: gograph-bench list shows the family's task types with
// their units and parameters.
func TestListShowsFamily(t *testing.T) {
	t.Parallel()
	var stdout, stderr bytes.Buffer
	if code := cli.Main(context.Background(), []string{"list"}, &stdout, &stderr); code != cli.ExitOK {
		t.Fatalf("list exited %d: %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"CypherEngine", "plancache: string = warm", "csrpaircache: string = on",
		"CypherQuery ", "rows", "CypherQueries", "CypherWrite", "CypherExplicitTx", "CypherVerifyWrites",
		"CypherExplain", "CypherProfile", "CypherFunction", "CypherProcedure", "FluentQuery", "CypherQueryCold", "cypher.keys",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("list lacks %q", want)
		}
	}
}

// TestWriteScriptDisjoint: ldbc-write.bench with disjoint keys verifies the
// graph counts and two runs do identical work.
func TestWriteScriptDisjoint(t *testing.T) {
	t.Parallel()
	a := perftest.Run(t, writeScript)
	b := perftest.Run(t, writeScript)
	perftest.RequireIdenticalWork(t, a, b)
}

// TestWriteScriptHot: with hot keys serialization conflicts are counted in
// Record.Expected and the run (including CypherVerifyWrites) exits 0.
func TestWriteScriptHot(t *testing.T) {
	t.Parallel()
	out := perftest.Run(t, writeScript, "cypher.keys=hot", "workers=8")
	var expected int64
	for _, r := range rawRecords(t, out) {
		if r.Task == "Tx" {
			expected += r.Expected
		}
	}
	if expected == 0 {
		t.Fatal("no serialization conflict counted under hot keys")
	}
}

// TestBuiltinsScript: explain, profile, functions, procedures and the fluent
// API run verified, and two runs do identical work.
func TestBuiltinsScript(t *testing.T) {
	t.Parallel()
	a := perftest.Run(t, builtinsScript)
	b := perftest.Run(t, builtinsScript)
	perftest.RequireIdenticalWork(t, a, b)
}
