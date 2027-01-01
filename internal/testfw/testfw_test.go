package testfw_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/internal/subsuite"
	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

func TestMain(m *testing.M) { testfw.Main(m) }

const (
	modulePath = "github.com/FlavioCFOliveira/GoGraph"
	// innerEnv selects the TestInner* tests; they run only in a child process
	// started by a parent test of this file.
	innerEnv = "GOGRAPH_TESTFW_INNER"
	// childTimeout bounds every child process.
	childTimeout = 2 * time.Minute
)

// ─── child process harness ───────────────────────────────────────────────────

// childEnv returns the parent environment without any variable that would
// change the framework's behaviour in the child, plus the inner-test switch,
// TMPDIR, the race-runtime exit setting and extra.
//
// A -race binary that exits with status 0 runs racefini, whose
// ThreadSanitizer default atexit_sleep_ms=1000 sleeps one second before
// exiting; atexit_sleep_ms=0 removes that sleep from every passing child.
// The parent's other GORACE options are kept, and race reports still fail
// the child.
func childEnv(tmp string, extra map[string]string) []string {
	var env []string
	goRace := "atexit_sleep_ms=0"
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if k == "GORACE" {
			if v = strings.TrimSpace(v); v != "" {
				goRace = v + " " + goRace
			}
			continue
		}
		if strings.HasPrefix(k, "GOGRAPH_TEST_") || k == "SOAK_FULL" || k == "GOGRAPH_NIGHTLY" || k == innerEnv || k == "TMPDIR" {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, innerEnv+"=1", "TMPDIR="+tmp, "GORACE="+goRace)
	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	return env
}

// childResult is the outcome of one child run.
type childResult struct {
	out  string // stdout and stderr, interleaved
	code int
}

// runChild runs this test binary selecting the tests matched by run, with the
// given extra environment and arguments; TMPDIR is tmp, or a fresh directory.
func runChild(t *testing.T, run, tmp string, env map[string]string, args ...string) childResult {
	t.Helper()
	if tmp == "" {
		tmp = t.TempDir()
	}
	ctx, cancel := context.WithTimeout(t.Context(), childTimeout)
	defer cancel()
	argv := append([]string{"-test.run=" + run, "-test.count=1", "-test.v"}, args...)
	cmd := exec.CommandContext(ctx, os.Args[0], argv...) //nolint:gosec // G204: re-executes this test binary
	cmd.Env = childEnv(tmp, env)
	return runCmd(t, cmd)
}

// runCmd runs cmd and returns its combined output and exit status.
func runCmd(t *testing.T, cmd *exec.Cmd) childResult {
	t.Helper()
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	err := cmd.Run()
	res := childResult{out: buf.String()}
	var exitErr *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &exitErr):
		res.code = exitErr.ExitCode()
	default:
		t.Fatalf("run %v: %v\n%s", cmd.Args, err, res.out)
	}
	return res
}

// lines returns the lines of out that start with prefix, prefix removed.
func lines(out, prefix string) []string {
	var got []string
	for _, l := range strings.Split(out, "\n") {
		if rest, ok := strings.CutPrefix(l, prefix); ok {
			got = append(got, rest)
		}
	}
	return got
}

// inner skips an inner test unless it runs as a child of its parent test.
func inner(t *testing.T) {
	t.Helper()
	if os.Getenv(innerEnv) != "1" {
		t.Skip("inner test: runs only as a child process of its parent test")
	}
}

// ─── inner tests (run only in a child) ───────────────────────────────────────

func TestInnerDraws(t *testing.T) {
	inner(t)
	env := testfw.Begin(t)
	var b strings.Builder
	for range 1000 {
		fmt.Fprintf(&b, "%016X,", env.Rand().Uint64())
	}
	fmt.Printf("DRAWS %s\n", b.String())
}

func printSeed(t *testing.T) {
	t.Helper()
	inner(t)
	env := testfw.Begin(t)
	fmt.Printf("SEED %s %016X\n", t.Name(), env.Seed())
}

func TestInnerSeedA(t *testing.T) { printSeed(t) }
func TestInnerSeedB(t *testing.T) { printSeed(t) }
func TestInnerSeedC(t *testing.T) { printSeed(t) }

func TestInnerIterate(t *testing.T) {
	inner(t)
	testfw.Iterate(t, func(t *testing.T, env *testfw.Env) {
		fmt.Printf("ITERSEED %s %016X\n", t.Name(), env.Seed())
	})
}

func TestInner(t *testing.T) {
	inner(t)
	env := testfw.Begin(t)
	env.AddNote("note=xyz")
	t.Errorf("failing draw %016X", env.Rand().Uint64())
}

// TestInnerSuite fails in a subtest whose Env the subsuite package created,
// as a conform base suite does.
func TestInnerSuite(t *testing.T) {
	inner(t)
	testfw.Begin(t)
	subsuite.Run(t, func(t *testing.T, env *testfw.Env) {
		fmt.Printf("SUITESEED %s %016X\n", testfw.ImportPathOf(env), env.Seed())
		t.Errorf("suite failing draw %016X", env.Rand().Uint64())
	})
}

func TestInnerRarely(t *testing.T) {
	inner(t)
	env := testfw.Begin(t)
	r := env.Rand()
	const draws = 100_000
	hits, lo, hi := 0, int(^uint(0)>>1), 0
	for range draws {
		if testfw.Rarely(r) {
			hits++
		}
		n := testfw.AtLeast(r, 10)
		lo, hi = min(lo, n), max(hi, n)
	}
	fmt.Printf("RARELY %d %d layer=%d mult=%d\nATLEAST %d %d\n", hits, draws, testfw.Layer(), env.Config().Multiplier, lo, hi)
}

func TestInnerVerbose(t *testing.T) {
	inner(t)
	testfw.Begin(t).Logf("VERBOSE-MARK")
}

func innerTemp(t *testing.T, fail bool) {
	t.Helper()
	inner(t)
	env := testfw.Begin(t)
	dir := env.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "data"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if fail {
		t.Error("deliberate failure")
	}
}

func TestInnerTempFail(t *testing.T) { innerTemp(t, true) }
func TestInnerTempPass(t *testing.T) { innerTemp(t, false) }

func leakGoroutine() {
	ch := make(chan struct{})
	go func() { <-ch }()
}

func TestInnerLeak(t *testing.T) {
	inner(t)
	testfw.Begin(t)
	leakGoroutine()
}

func TestInnerLeakParallel(t *testing.T) {
	inner(t)
	env := testfw.Begin(t)
	env.Parallel()
	leakGoroutine()
}

func TestInnerRequireClosed(t *testing.T) {
	inner(t)
	testfw.Begin(t).RequireClosed("inner resource", func() bool { return false })
}

type failingCloser struct{}

func (failingCloser) Close() error { return errors.New("close refused") }

func TestInnerCloseAfterError(t *testing.T) {
	inner(t)
	testfw.Begin(t).CloseAfter(failingCloser{})
}

func innerBudget(t *testing.T) {
	t.Helper()
	inner(t)
	testfw.Begin(t)
	t.Error("deliberate failure")
}

func TestInnerBudgetA(t *testing.T) { innerBudget(t) }
func TestInnerBudgetB(t *testing.T) { innerBudget(t) }
func TestInnerBudgetC(t *testing.T) { innerBudget(t) }

// ─── F01: seeded randomness ──────────────────────────────────────────────────

func TestDrawsReproducibleFromSeed(t *testing.T) {
	testfw.Begin(t)
	tests := []struct {
		name     string
		a, b     map[string]string
		wantSame bool
	}{
		{"same seed, same draws", map[string]string{"GOGRAPH_TEST_SEED": "ABC"}, map[string]string{"GOGRAPH_TEST_SEED": "ABC"}, true},
		{"different seed, different draws", map[string]string{"GOGRAPH_TEST_SEED": "ABC"}, map[string]string{"GOGRAPH_TEST_SEED": "ABD"}, false},
		{"random seed, different draws", nil, nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ra := runChild(t, "^TestInnerDraws$", "", tc.a)
			rb := runChild(t, "^TestInnerDraws$", "", tc.b)
			da, db := lines(ra.out, "DRAWS "), lines(rb.out, "DRAWS ")
			if ra.code != 0 || rb.code != 0 || len(da) != 1 || len(db) != 1 || strings.Count(da[0], ",") != 1000 {
				t.Fatalf("child runs failed:\n%s\n%s", ra.out, rb.out)
			}
			if (da[0] == db[0]) != tc.wantSame {
				t.Errorf("draws equal = %v, want %v", da[0] == db[0], tc.wantSame)
			}
			if tc.a == nil && !strings.Contains(ra.out, "seed drawn at random; run with -count=1 or export GOGRAPH_TEST_SEED") {
				t.Errorf("random-seed warning missing:\n%s", ra.out)
			}
			if tc.a != nil && !strings.Contains(ra.out, "gograph test seed=0000000000000ABC\n") {
				t.Errorf("seed line missing:\n%s", ra.out)
			}
		})
	}
}

// seedsOf parses the SEED lines of a child into name -> seed.
func seedsOf(t *testing.T, res childResult) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, l := range lines(res.out, "SEED ") {
		name, seed, _ := strings.Cut(l, " ")
		m[name] = seed
	}
	if res.code != 0 {
		t.Fatalf("child failed (%d):\n%s", res.code, res.out)
	}
	return m
}

func TestSeedsIndependentOfOrderAndName(t *testing.T) {
	testfw.Begin(t)
	env := map[string]string{"GOGRAPH_TEST_SEED": "5EED"}
	s1 := seedsOf(t, runChild(t, "^TestInnerSeed[ABC]$", "", env, "-test.shuffle=1"))
	s2 := seedsOf(t, runChild(t, "^TestInnerSeed[ABC]$", "", env, "-test.shuffle=2"))
	only := seedsOf(t, runChild(t, "^TestInnerSeedB$", "", env))
	if len(s1) != 3 || fmt.Sprint(s1) != fmt.Sprint(s2) {
		t.Fatalf("per-test seeds differ between -shuffle=1 and -shuffle=2: %v vs %v", s1, s2)
	}
	if only["TestInnerSeedB"] != s1["TestInnerSeedB"] {
		t.Errorf("filtering changed the seed: %s vs %s", only["TestInnerSeedB"], s1["TestInnerSeedB"])
	}
	if s1["TestInnerSeedA"] == s1["TestInnerSeedB"] || s1["TestInnerSeedB"] == s1["TestInnerSeedC"] || s1["TestInnerSeedA"] == s1["TestInnerSeedC"] {
		t.Errorf("different test names share a seed: %v", s1)
	}
}

func TestSeedDependsOnImportPath(t *testing.T) {
	env := testfw.Begin(t)
	if got, want := testfw.ImportPathOf(env), modulePath+"/internal/testfw_test"; got != want {
		t.Fatalf("import path = %q, want %q", got, want)
	}
	if env.Config().SubPinned {
		t.Skip("GOGRAPH_TEST_SEED pins SUB; seeds are not derived")
	}
	if env.Seed() != testfw.SeedForPath(env, modulePath+"/internal/testfw_test") {
		t.Errorf("Seed %016X is not derived from the caller's import path", env.Seed())
	}
	if env.Seed() == testfw.SeedForPath(env, modulePath+"/internal/testfw") {
		t.Error("the external and in-package test packages derive the same seed")
	}
}

func TestPinnedSeedAndIterate(t *testing.T) {
	testfw.Begin(t)
	const sub = 0xDEADBEEF
	env := map[string]string{"GOGRAPH_TEST_SEED": "AB:DEADBEEF", "GOGRAPH_TEST_ITERS": "5"}
	res := runChild(t, "^(TestInnerSeedA|TestInnerIterate)$", "", env)
	seeds := seedsOf(t, res)
	if seeds["TestInnerSeedA"] != fmt.Sprintf("%016X", sub) {
		t.Errorf("pinned seed = %s, want %016X", seeds["TestInnerSeedA"], sub)
	}
	iters := lines(res.out, "ITERSEED ")
	if len(iters) != 5 {
		t.Fatalf("got %d iterations, want 5:\n%s", len(iters), res.out)
	}
	seen := map[string]bool{}
	for i, l := range iters {
		name, seed, _ := strings.Cut(l, " ")
		if want := fmt.Sprintf("TestInnerIterate/iter=%d", i); name != want {
			t.Errorf("iteration %d named %q, want %q", i, name, want)
		}
		if want := fmt.Sprintf("%016X", testfw.IterSeed(sub, i)); seed != want {
			t.Errorf("iteration %d seed %s, want %s", i, seed, want)
		}
		if seen[seed] {
			t.Errorf("iteration seed %s repeated", seed)
		}
		seen[seed] = true
	}
}

// shellFields splits a POSIX shell command line made of words and
// single-quoted strings (with '\” escapes), as printed on REPRODUCE.
func shellFields(s string) []string {
	var fields []string
	var cur strings.Builder
	inWord, quoted := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case quoted && c == '\'':
			quoted = false
		case quoted:
			cur.WriteByte(c)
		case c == '\'':
			quoted, inWord = true, true
		case c == '\\' && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
			inWord = true
		case c == ' ':
			if inWord {
				fields = append(fields, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(c)
			inWord = true
		}
	}
	if inWord {
		fields = append(fields, cur.String())
	}
	return fields
}

func TestReproduceLine(t *testing.T) {
	testfw.Begin(t)
	res := runChild(t, "^TestInner$", "", map[string]string{"GOGRAPH_TEST_SEED": "ABC"})
	if res.code == 0 {
		t.Fatalf("failing inner test exited 0:\n%s", res.out)
	}
	re := regexp.MustCompile(`^REPRODUCE: GOGRAPH_TEST_SEED=[0-9A-F]+:[0-9A-F]+ .*go test -count=1 ` + raceFlag() + `(-tags=\S+ )?-run '\^TestInner\$' github\.com/FlavioCFOliveira/GoGraph/internal/testfw$`)
	all := strings.Split(res.out, "\n")
	var repro string
	count := 0
	for i, l := range all {
		if !strings.HasPrefix(l, "REPRODUCE:") {
			continue
		}
		count++
		repro = l
		if !re.MatchString(l) {
			t.Errorf("REPRODUCE line does not match %s:\n%s", re, l)
		}
		if i+1 >= len(all) || !strings.HasPrefix(all[i+1], "NOTE: env "+runtime.Version()+" ") || !strings.HasSuffix(all[i+1], "| note=xyz") {
			t.Errorf("REPRODUCE not followed by the NOTE line with the note:\n%s", res.out)
		}
	}
	if count != 1 {
		t.Fatalf("got %d REPRODUCE lines, want 1:\n%s", count, res.out)
	}
	draw := regexp.MustCompile(`failing draw [0-9A-F]{16}`).FindString(res.out)
	if draw == "" {
		t.Fatalf("no failing draw in output:\n%s", res.out)
	}
	rep := runReproduce(t, repro)
	if rep.code == 0 || !strings.Contains(rep.out, draw) {
		t.Errorf("reproduce command (exit %d) did not reproduce %q:\n%s", rep.code, draw, rep.out)
	}
}

// runReproduce runs the go test command of a REPRODUCE line, with the
// environment assignments the line prints, and returns its outcome.
func runReproduce(t *testing.T, repro string) childResult {
	t.Helper()
	fields := shellFields(strings.TrimPrefix(repro, "REPRODUCE: "))
	envs := map[string]string{}
	for len(fields) > 0 && fields[0] != "go" {
		k, v, _ := strings.Cut(fields[0], "=")
		envs[k] = v
		fields = fields[1:]
	}
	if len(fields) < 2 {
		t.Fatalf("no go command in %q", repro)
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("the go command is needed to run the reproduce line: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), childTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, goBin, fields[1:]...) //nolint:gosec // G204: arguments come from this package's own REPRODUCE line
	cmd.Env = childEnv(t.TempDir(), envs)
	return runCmd(t, cmd)
}

// TestSuiteSubtestSeedFromCallerPath proves that a subtest whose Env a helper
// package created keeps deriving its seed from that package's import path,
// as before task #3722 (only the reproduce target changed).
func TestSuiteSubtestSeedFromCallerPath(t *testing.T) {
	testfw.Begin(t)
	subsuite.Run(t, func(t *testing.T, env *testfw.Env) {
		path := modulePath + "/internal/testfw/internal/subsuite"
		if got := testfw.ImportPathOf(env); got != path {
			t.Fatalf("import path = %q, want %q", got, path)
		}
		if !env.Config().SubPinned && env.Seed() != testfw.SeedForPath(env, path) {
			t.Errorf("Seed %016X is not derived from the suite's import path", env.Seed())
		}
	})
}

// TestReproduceLineFromSuite proves that the reproduce line of a failing
// subtest whose Env a helper package created names the package of the
// top-level test, and that running it reruns that subtest with the same draw.
func TestReproduceLineFromSuite(t *testing.T) {
	testfw.Begin(t)
	res := runChild(t, "^TestInnerSuite$", "", map[string]string{"GOGRAPH_TEST_SEED": "ABC"})
	if res.code == 0 {
		t.Fatalf("failing inner test exited 0:\n%s", res.out)
	}
	suite := lines(res.out, "SUITESEED ")
	if len(suite) != 1 {
		t.Fatalf("got %d SUITESEED lines, want 1:\n%s", len(suite), res.out)
	}
	path, seed, _ := strings.Cut(suite[0], " ")
	if want := modulePath + "/internal/testfw/internal/subsuite"; path != want {
		t.Errorf("suite subtest seed path = %q, want %q", path, want)
	}
	draw := regexp.MustCompile(`suite failing draw [0-9A-F]{16}`).FindString(res.out)
	if draw == "" {
		t.Fatalf("no failing draw in output:\n%s", res.out)
	}

	const run = `'\^TestInnerSuite\$/\^` + subsuite.SubtestName + `\$'`
	re := regexp.MustCompile(`^REPRODUCE: GOGRAPH_TEST_SEED=0*ABC:([0-9A-F]{16}) .*go test -count=1 ` + raceFlag() + `(-tags=\S+ )?-run ` + run + ` (\S+)$`)
	var repro string
	for _, l := range lines(res.out, "REPRODUCE: ") {
		if strings.Contains(l, "/^"+subsuite.SubtestName+"$") {
			if repro != "" {
				t.Fatalf("more than one REPRODUCE line for the subtest:\n%s", res.out)
			}
			repro = "REPRODUCE: " + l
		}
	}
	m := re.FindStringSubmatch(repro)
	if m == nil {
		t.Fatalf("no subtest REPRODUCE line matching %s:\n%s", re, res.out)
	}
	if target, want := m[3], modulePath+"/internal/testfw"; target != want {
		t.Fatalf("REPRODUCE targets %q, want the package under test %q:\n%s", target, want, repro)
	}
	if seed != m[1] {
		t.Errorf("REPRODUCE pins SUB %s, want the subtest seed %s", m[1], seed)
	}

	rep := runReproduce(t, repro)
	if rep.code == 0 || !strings.Contains(rep.out, draw) || !strings.Contains(rep.out, "--- FAIL: TestInnerSuite/"+subsuite.SubtestName+" ") {
		t.Errorf("reproduce command (exit %d) did not rerun the subtest with %q:\n%s", rep.code, draw, rep.out)
	}
}

func TestRarelyAndAtLeastFrequency(t *testing.T) {
	testfw.Begin(t)
	tests := []struct {
		name           string
		env            map[string]string
		layer, mult    int
		minHit, maxHit int // of 100 000
	}{
		{"short M=1", nil, int(testfw.Short), 1, 800, 1200},
		{"nightly M=4", map[string]string{"GOGRAPH_NIGHTLY": "1"}, int(testfw.Nightly), 4, 10_000, 12_000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.layer == int(testfw.Short) && testlayers.IsSoak {
				t.Skip("binary built with a soak-family tag; the short layer is unreachable")
			}
			env := map[string]string{"GOGRAPH_TEST_SEED": "1234"}
			for k, v := range tc.env {
				env[k] = v
			}
			res := runChild(t, "^TestInnerRarely$", "", env)
			var hits, draws, layer, mult, lo, hi int
			r, a := lines(res.out, "RARELY "), lines(res.out, "ATLEAST ")
			if res.code != 0 || len(r) != 1 || len(a) != 1 {
				t.Fatalf("child failed:\n%s", res.out)
			}
			if _, err := fmt.Sscanf(r[0], "%d %d layer=%d mult=%d", &hits, &draws, &layer, &mult); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Sscanf(a[0], "%d %d", &lo, &hi); err != nil {
				t.Fatal(err)
			}
			if layer != tc.layer || mult != tc.mult {
				t.Fatalf("child layer=%d mult=%d, want %d %d", layer, mult, tc.layer, tc.mult)
			}
			if hits < tc.minHit || hits > tc.maxHit {
				t.Errorf("Rarely hit %d of %d, want [%d, %d]", hits, draws, tc.minHit, tc.maxHit)
			}
			if tc.mult == 1 && (lo < 10 || hi > 15) {
				t.Errorf("AtLeast(r, 10) at M=1 spans [%d, %d], want within [10, 15]", lo, hi)
			}
		})
	}
}

func TestInvalidConfigExitsTwo(t *testing.T) {
	testfw.Begin(t)
	tests := []struct{ name, value string }{
		{"GOGRAPH_TEST_SEED", "zz"},
		{"GOGRAPH_TEST_MULTIPLIER", "0"},
		{"GOGRAPH_TEST_ITERS", "many"},
		{"GOGRAPH_TEST_MAXFAILURES", "-2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := runChild(t, "^TestInnerSeedA$", "", map[string]string{tc.name: tc.value})
			if res.code != 2 || !strings.Contains(res.out, tc.name) {
				t.Errorf("exit %d, want 2 with a message naming %s:\n%s", res.code, tc.name, res.out)
			}
		})
	}
}

func TestVerboseLogf(t *testing.T) {
	testfw.Begin(t)
	for _, verbose := range []bool{false, true} {
		t.Run("verbose="+strconv.FormatBool(verbose), func(t *testing.T) {
			env := map[string]string{}
			if verbose {
				env["GOGRAPH_TEST_VERBOSE"] = "1"
			}
			res := runChild(t, "^TestInnerVerbose$", "", env)
			if res.code != 0 || strings.Contains(res.out, "VERBOSE-MARK") != verbose {
				t.Errorf("exit %d, VERBOSE-MARK logged = %v, want %v:\n%s", res.code, !verbose, verbose, res.out)
			}
		})
	}
}

func TestAwaitsFixAndMonster(t *testing.T) {
	env := testfw.Begin(t)
	cfg := env.Config()
	tests := []struct {
		name    string
		gate    func(testing.TB)
		enabled bool
		msg     string
	}{
		{"AwaitsFix", func(tb testing.TB) { testfw.AwaitsFix(tb, "#42") }, cfg.AwaitsFix, "awaits fix #42"},
		{"RequireMonster", func(tb testing.TB) { testfw.RequireMonster(tb, "1 TB graph") }, cfg.Monster, "GOGRAPH_TEST_MONSTER=1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := &skipRecorder{TB: t}
			tc.gate(rec)
			if rec.skipped == tc.enabled {
				t.Fatalf("skipped = %v with the gate enabled = %v", rec.skipped, tc.enabled)
			}
			if rec.skipped && !strings.Contains(rec.msg, tc.msg) {
				t.Errorf("skip message %q lacks %q", rec.msg, tc.msg)
			}
		})
	}
}

// skipRecorder records a Skipf instead of stopping the test.
type skipRecorder struct {
	testing.TB
	skipped bool
	msg     string
}

func (f *skipRecorder) Helper() {}

func (f *skipRecorder) Skipf(format string, args ...any) {
	f.skipped = true
	f.msg = fmt.Sprintf(format, args...)
}

// ─── F02: lifecycle and leak checks ──────────────────────────────────────────

// testfwDirs lists the framework's temporary directories in dir.
func testfwDirs(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "gograph-testfw-") {
			got = append(got, e.Name())
		}
	}
	return got
}

func TestTempDirKeptOnFailure(t *testing.T) {
	testfw.Begin(t)
	const seed = "00000000000000AB"
	tests := []struct {
		name     string
		run      string
		env      map[string]string
		wantKept bool
	}{
		{"failing test keeps its directory", "TestInnerTempFail", nil, true},
		{"passing test removes its directory", "TestInnerTempPass", nil, false},
		{"LEAVE_TEMP keeps it on pass", "TestInnerTempPass", map[string]string{"GOGRAPH_TEST_LEAVE_TEMP": "1"}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			env := map[string]string{"GOGRAPH_TEST_SEED": "1:" + seed}
			for k, v := range tc.env {
				env[k] = v
			}
			res := runChild(t, "^"+tc.run+"$", tmp, env)
			dirs := testfwDirs(t, tmp)
			if !tc.wantKept {
				if len(dirs) != 0 || res.code != 0 {
					t.Errorf("exit %d, left %v, want exit 0 and nothing left:\n%s", res.code, dirs, res.out)
				}
				return
			}
			if len(dirs) != 1 {
				t.Fatalf("left %v, want one directory:\n%s", dirs, res.out)
			}
			if want := "gograph-testfw-" + tc.run + "-" + seed + "-"; !strings.HasPrefix(dirs[0], want) {
				t.Errorf("directory %q does not start with %q", dirs[0], want)
			}
			if _, err := os.Stat(filepath.Join(tmp, dirs[0], "data")); err != nil {
				t.Errorf("kept directory lost its contents: %v", err)
			}
			if !strings.Contains(res.out, "KEPT: "+filepath.Join(tmp, dirs[0])) {
				t.Errorf("output lacks the KEPT line:\n%s", res.out)
			}
		})
	}
}

func TestGoroutineLeakChecks(t *testing.T) {
	testfw.Begin(t)
	tests := []struct {
		name string
		run  string
		want []string
	}{
		{"per-test check fails the test", "TestInnerLeak", []string{
			"--- FAIL: TestInnerLeak ", "found unexpected goroutines", "testfw_test.leakGoroutine.func1",
		}},
		{"parallel test skips it, Main fails the package", "TestInnerLeakParallel", []string{
			"--- PASS: TestInnerLeakParallel ", "testfw: goroutines leaked by the package's tests", "testfw_test.leakGoroutine.func1",
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := runChild(t, "^"+tc.run+"$", "", nil)
			if res.code != 1 {
				t.Errorf("exit %d, want 1", res.code)
			}
			for _, w := range tc.want {
				if !strings.Contains(res.out, w) {
					t.Errorf("output lacks %q:\n%s", w, res.out)
				}
			}
		})
	}
}

func TestTrackedResources(t *testing.T) {
	testfw.Begin(t)
	tests := []struct {
		run  string
		want []string
	}{
		{"TestInnerRequireClosed", []string{"inner resource is still open at test end", "testfw_test.TestInnerRequireClosed("}},
		{"TestInnerCloseAfterError", []string{"close refused", "testfw_test.TestInnerCloseAfterError("}},
	}
	for _, tc := range tests {
		t.Run(tc.run, func(t *testing.T) {
			res := runChild(t, "^"+tc.run+"$", "", nil)
			if res.code == 0 || !strings.Contains(res.out, "--- FAIL: "+tc.run+" ") {
				t.Errorf("exit %d, want a failed %s:\n%s", res.code, tc.run, res.out)
			}
			for _, w := range tc.want {
				if !strings.Contains(res.out, w) {
					t.Errorf("output lacks %q:\n%s", w, res.out)
				}
			}
		})
	}
}

type flagCloser struct{ closed bool }

func (c *flagCloser) Close() error { c.closed = true; return nil }

func TestCloseAfterClosesAfterTestCleanups(t *testing.T) {
	testfw.Begin(t)
	c := &flagCloser{}
	t.Run("register", func(t *testing.T) {
		env := testfw.Begin(t)
		// Tracked resources are processed in reverse order of registration,
		// so the closed-check registered first runs after CloseAfter closed.
		env.RequireClosed("flagCloser", func() bool { return c.closed })
		env.CloseAfter(c)
		t.Cleanup(func() {
			if c.closed {
				t.Error("CloseAfter closed before the test's own cleanup ran")
			}
		})
	})
	if !c.closed {
		t.Error("CloseAfter did not close the resource")
	}
}

func TestProcessGlobalsRestored(t *testing.T) {
	testfw.Begin(t)
	procs := runtime.GOMAXPROCS(0)
	gc := debug.SetGCPercent(100)
	debug.SetGCPercent(gc)
	mem := debug.SetMemoryLimit(-1)
	wantProcs, wantGC, wantMem := 1, gc+17, int64(1<<40)
	if procs == 1 {
		wantProcs = 2
	}
	if mem == wantMem {
		wantMem = 1 << 41
	}
	t.Run("set", func(t *testing.T) {
		env := testfw.Begin(t)
		env.SetGOMAXPROCS(wantProcs)
		env.SetGCPercent(wantGC)
		env.SetMemoryLimit(wantMem)
		if runtime.GOMAXPROCS(0) != wantProcs || debug.SetMemoryLimit(-1) != wantMem {
			t.Error("setters did not apply")
		}
		if got := debug.SetGCPercent(wantGC); got != wantGC {
			t.Errorf("GC percent = %d, want %d", got, wantGC)
		}
	})
	if got := runtime.GOMAXPROCS(0); got != procs {
		t.Errorf("GOMAXPROCS = %d after the test, want %d", got, procs)
	}
	if got := debug.SetGCPercent(gc); got != gc {
		t.Errorf("GC percent = %d after the test, want %d", got, gc)
	}
	if got := debug.SetMemoryLimit(-1); got != mem {
		t.Errorf("memory limit = %d after the test, want %d", got, mem)
	}
}

// mustPanic reports whether fn panics.
func mustPanic(fn func()) (panicked bool) {
	defer func() { panicked = recover() != nil }()
	fn()
	return false
}

func TestProcessGlobalsRefuseParallel(t *testing.T) {
	testfw.Begin(t)
	t.Run("setter after Parallel panics", func(t *testing.T) {
		env := testfw.Begin(t)
		env.Parallel()
		for name, set := range map[string]func(){
			"SetGOMAXPROCS":  func() { env.SetGOMAXPROCS(1) },
			"SetGCPercent":   func() { env.SetGCPercent(50) },
			"SetMemoryLimit": func() { env.SetMemoryLimit(1 << 40) },
		} {
			if !mustPanic(set) {
				t.Errorf("%s after Parallel did not panic", name)
			}
		}
	})
	t.Run("Parallel after setter panics", func(t *testing.T) {
		env := testfw.Begin(t)
		env.SetGOMAXPROCS(runtime.GOMAXPROCS(0))
		if !mustPanic(env.Parallel) {
			t.Error("Parallel after a setter did not panic")
		}
	})
}

func TestFailureBudget(t *testing.T) {
	testfw.Begin(t)
	res := runChild(t, "^TestInnerBudget[ABC]$", "", map[string]string{"GOGRAPH_TEST_MAXFAILURES": "1"})
	fails := len(lines(res.out, "--- FAIL: TestInnerBudget"))
	skips := len(lines(res.out, "--- SKIP: TestInnerBudget"))
	reached := strings.Count(res.out, "failure budget 1 reached")
	if res.code == 0 || fails != 1 || skips != 2 || reached != 2 {
		t.Errorf("exit %d, %d FAIL, %d SKIP, %d budget messages; want non-zero, 1, 2, 2:\n%s", res.code, fails, skips, reached, res.out)
	}
}

// raceFlag is what a reproduce line of this binary's build says of the race detector.
// The build information, not tagRace, tells it.
func raceFlag() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "-race" && s.Value == "true" {
				return "-race "
			}
		}
	}
	return ""
}

// TestTempDirsOfOneTest: a test that takes many directories gets a new one each time, and holds two of them in
// os.TempDir(). internal/tmphygiene took 813 of a running test for stranded ones.
func TestTempDirsOfOneTest(t *testing.T) {
	env := testfw.Begin(t)
	t.Setenv("TMPDIR", t.TempDir())
	seen := map[string]bool{}
	for range 200 {
		dir := env.TempDir()
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 0 || seen[dir] {
			t.Fatalf("%s: %d entries, %v, given before: %t; want a new empty directory", dir, len(entries), err, seen[dir])
		}
		seen[dir] = true
	}
	if n := len(testfwDirs(t, os.TempDir())); n > 2 {
		t.Errorf("%d directories in os.TempDir(), want 2 at most", n)
	}
}
