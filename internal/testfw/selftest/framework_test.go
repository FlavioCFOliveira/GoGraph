package selftest_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// inChild returns the run of a row whose inner test is TestInner in mode kind.
func inChild(kind string, extra ...string) func(*testing.T, *testfw.Env, bool) outcome {
	return func(t *testing.T, _ *testfw.Env, isFaulty bool) outcome {
		return child(t, "", modeOf(kind, isFaulty), nil, extra...)
	}
}

// frameworkRows cover package testfw itself and the pins of engcfg.
func frameworkRows() []row {
	return []row{
		{name: "testfw/reproduce-line", run: reproduceRow, want: []string{"REPRODUCE: GOGRAPH_TEST_SEED=", "the reproduce command repeats the failing draw"}},
		{name: "testfw/same-seed-same-draws", run: sameSeedRow, want: []string{"two processes with one seed draw differently"}},
		{name: "testfw/seed-independent-of-order", run: shuffleRow, want: []string{"the seed of a test depends on the order of the run"}},
		{name: "testfw/goroutine-leak-per-test", run: inChild("goroutine"), want: []string{"--- FAIL: TestInner ", "found unexpected goroutines", "selftest_test.leak.func1"}},
		{
			name: "testfw/goroutine-leak-per-package", run: inChild("parallel-goroutine"),
			want: []string{"testfw: goroutines leaked by the package's tests", "selftest_test.leak.func1"},
		},
		{name: "testfw/unclosed-resource", run: inChild("resource"), want: []string{"the inner resource is still open at test end", "selftest_test.TestInner("}},
		{name: "testfw/tempdir-kept-on-failure", run: tempDirRow, want: []string{"KEPT: ", "left behind: data"}},
		{name: "testfw/failure-budget", run: budgetRow, want: []string{"failure budget 1 reached", "2 tests skipped"}},
		{name: "engcfg/pin-respected", run: func(t *testing.T, _ *testfw.Env, isFaulty bool) outcome {
			pin := "8MiB"
			if isFaulty {
				pin = "16MiB"
			}
			return child(t, "", modeOf("pagecache", isFaulty), nil, "GOGRAPH_TEST_PIN=pagecache="+pin)
		}, want: []string{"the page cache has 16777216 bytes, want 8 MiB"}},
		{name: "engcfg/unknown-pin", run: func(t *testing.T, _ *testfw.Env, isFaulty bool) outcome {
			pin := "pagecache=8MiB"
			if isFaulty {
				pin += ",bogus=1"
			}
			return child(t, "", modeOf("pagecache", isFaulty), nil, "GOGRAPH_TEST_PIN="+pin)
		}, want: []string{"--- FAIL: TestInner ", `unknown key "bogus"`}},
		{name: "golden/changed-generator", run: goldenRow, want: []string{"--- FAIL: TestGoldenCorpusDrift/mst", "corpus entry mst/", "drifted"}},
	}
}

// reproduceRow runs the command of the reproduce line and requires the same
// failing draw.
func reproduceRow(t *testing.T, _ *testfw.Env, isFaulty bool) outcome {
	mode := modeOf("draw", isFaulty)
	o := child(t, "", mode, nil)
	repro := lines(o.out, "REPRODUCE: ")
	if len(repro) != 1 {
		return o
	}
	var env []string
	cmd := strings.Fields(strings.ReplaceAll(repro[0], "'", "")) // no word of this line holds a space
	for len(cmd) > 0 && cmd[0] != "go" {
		env, cmd = append(env, cmd[0]), cmd[1:]
	}
	draw := lines(strings.ReplaceAll(o.out, "failing draw ", "\nfailing draw "), "failing draw ")
	if len(cmd) < 2 || len(draw) != 1 {
		return outcome{failed: true, out: fmt.Sprintf("no command or draw in:\n%s", o.out)}
	}
	again := command(t, "", append(env, innerEnv+"="+mode, "TMPDIR="+t.TempDir()), cmd[0], cmd[1:]...)
	o.out += "\n" + again.out
	if again.failed && strings.Contains(again.out, "failing draw "+draw[0]) {
		o.out += "\nthe reproduce command repeats the failing draw"
	}
	return o
}

// sameSeedRow compares the draws of two processes with one seed; a third with
// another seed must differ, or the comparison would prove nothing.
func sameSeedRow(t *testing.T, _ *testfw.Env, isFaulty bool) outcome {
	draws := func(seed string) []string {
		o := child(t, "", modeOf("stream", isFaulty), nil, "GOGRAPH_TEST_SEED="+seed)
		d := lines(o.out, "DRAW ")
		if o.failed || len(d) != 100 {
			t.Fatalf("the child made %d draws, want 100:\n%s", len(d), o.out)
		}
		return d
	}
	a, b := draws("ABC"), draws("ABC")
	if slices.Equal(a, draws("ABD")) {
		t.Fatal("two seeds give the same draws")
	}
	if !slices.Equal(a, b) {
		return outcome{failed: true, out: "two processes with one seed draw differently"}
	}
	return outcome{}
}

// shuffleRow compares the seeds of four tests between two orders of the run.
func shuffleRow(t *testing.T, _ *testfw.Env, isFaulty bool) outcome {
	run := func(shuffle string) (order, seeds []string) {
		o := child(t, "^TestSeed[ABCD]$", modeOf("seed", isFaulty), []string{"-test.shuffle=" + shuffle})
		order = lines(o.out, "SEED ")
		if o.failed || len(order) != 4 {
			t.Fatalf("the child printed %d seeds, want 4:\n%s", len(order), o.out)
		}
		return order, slices.Sorted(slices.Values(order))
	}
	order1, seeds1 := run("1")
	order2, seeds2 := run("2")
	names := func(order []string) string {
		var b strings.Builder
		for _, l := range order {
			name, _, _ := strings.Cut(l, " ")
			b.WriteString(name)
		}
		return b.String()
	}
	if names(order1) == names(order2) {
		t.Fatalf("both shuffles run the tests in the order %s", names(order1))
	}
	if !slices.Equal(seeds1, seeds2) {
		return outcome{failed: true, out: fmt.Sprintf("the seed of a test depends on the order of the run: %v and %v", seeds1, seeds2)}
	}
	return outcome{}
}

// tempDirRow lists what the child left in its TMPDIR.
func tempDirRow(t *testing.T, _ *testfw.Env, isFaulty bool) outcome {
	tmp := t.TempDir()
	o := child(t, "", modeOf("tempdir", isFaulty), nil, "TMPDIR="+tmp)
	files, err := filepath.Glob(filepath.Join(tmp, "gograph-testfw-*", "*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		o.out += "\nleft behind: " + filepath.Base(f)
	}
	return o
}

// budgetRow runs three tests under a budget of one failure.
func budgetRow(t *testing.T, _ *testfw.Env, isFaulty bool) outcome {
	o := child(t, "^TestBudget[ABC]$", modeOf("budget", isFaulty), nil, "GOGRAPH_TEST_MAXFAILURES=1")
	o.out += fmt.Sprintf("\n%d tests skipped", len(lines(o.out, "--- SKIP: TestBudget")))
	return o
}

// goldenRow runs the drift test of package golden, with the stream constant of
// oracle.SeedRand changed in the faulty form: the smallest change that gives
// every generator other graphs.
func goldenRow(t *testing.T, _ *testfw.Env, isFaulty bool) outcome {
	args := []string{"test", "-count=1", "-v", "-run", "^TestGoldenCorpusDrift$/^mst$"}
	if isFaulty {
		const constant, file = "0x6f7261636c65", "../oracle/domains.go"
		source, err := filepath.Abs(file) // the overlay names files by absolute path
		if err != nil {
			t.Fatal(err)
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(string(src), constant) != 1 {
			t.Fatalf("%s holds the constant %s %d times, want once: adapt this row", source, constant, strings.Count(string(src), constant))
		}
		dir := t.TempDir()
		changed, overlay := filepath.Join(dir, "domains.go"), filepath.Join(dir, "overlay.json")
		if err := os.WriteFile(changed, []byte(strings.Replace(string(src), constant, "0x1", 1)), 0o600); err != nil { //nolint:gosec // G703: the path is a file of this test's own temporary directory
			t.Fatal(err)
		}
		if err := os.WriteFile(overlay, fmt.Appendf(nil, `{"Replace":{%q:%q}}`, source, changed), 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-overlay", overlay)
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("the go command runs the drift test: %v", err)
	}
	return command(t, "", nil, goBin, append(args, "../golden")...)
}
