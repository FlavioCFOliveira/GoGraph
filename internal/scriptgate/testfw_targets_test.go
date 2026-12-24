package scriptgate

import (
	"fmt"
	"go/build/constraint"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// makeList returns the words of a Makefile variable, its continuation lines
// joined and each package path without "./" and a trailing slash.
func makeList(t *testing.T, name string) []string {
	t.Helper()
	joined := strings.ReplaceAll(readRepoFile(t, "Makefile"), "\\\n", " ")
	m := regexp.MustCompile(`(?m)^` + name + `\s*[:?]?=(.*)$`).FindStringSubmatch(joined)
	if m == nil {
		t.Fatalf("the Makefile does not assign %s", name)
	}
	fields := strings.Fields(m[1])
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, strings.Trim(strings.TrimPrefix(f, "."), "/"))
	}
	slices.Sort(out)
	return out
}

// goFiles calls visit with the slash path, relative to the module root, and the
// text of every Go file of the module.
func goFiles(t *testing.T, visit func(path, text string)) {
	t.Helper()
	root := repoRoot(t)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// A nested module and a dot or testdata directory are not packages
			// of this module.
			_, nested := os.Stat(filepath.Join(p, "go.mod"))
			if p != root && (nested == nil || strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		b, err := os.ReadFile(p) //nolint:gosec // G304: a Go source under the module root
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		visit(filepath.ToSlash(rel), string(b))
		return err
	})
	if err != nil {
		t.Fatalf("walk the module: %v", err)
	}
}

// needsTag reports whether a file is compiled only when tag is set: its build
// constraint, on the first line, is false without tag whatever the other tags are.
func needsTag(text, tag string) bool {
	line, _, _ := strings.Cut(text, "\n")
	expr, err := constraint.Parse(line)
	if err != nil || !strings.Contains(line, tag) {
		return false
	}
	var others []string
	for _, s := range regexp.MustCompile(`\w+`).FindAllString(strings.TrimPrefix(line, "//go:build"), -1) {
		if s != tag && !slices.Contains(others, s) {
			others = append(others, s)
		}
	}
	for set := range 1 << len(others) {
		if expr.Eval(func(s string) bool { i := slices.Index(others, s); return i >= 0 && set>>i&1 == 1 }) {
			return false
		}
	}
	return true
}

// TestTestfwPackageLists requires the package lists of the test-framework targets
// to follow the tree. go test skips a package whose files all need an absent tag
// without a word, so a package missing from a list is a set of tests nothing runs.
func TestTestfwPackageLists(t *testing.T) {
	testfw.Begin(t)
	conform := map[string]bool{}
	tagged := map[string]map[string]bool{"gograph_invariants": {}, "gograph_testpoint": {}}
	goFiles(t, func(path, text string) {
		dir, name := filepath.ToSlash(filepath.Dir(path)), filepath.Base(path)
		if name == "conform_test.go" && !strings.HasPrefix(dir, "internal/testfw/") {
			conform[dir] = true
		}
		// The root package only reports its build tags; test-fw runs its tests.
		if dir == "internal/testfw" {
			return
		}
		// The tagged file of package cypher only switches its allocation gates off
		// (rmp #3764); the whole package takes 49 minutes with the tag and -race.
		if dir == "cypher" {
			return
		}
		for tag, dirs := range tagged {
			if needsTag(text, tag) {
				dirs[dir] = true
			}
		}
	})
	sorted := func(m map[string]bool) []string {
		return slices.Sorted(maps.Keys(m))
	}
	if got, want := makeList(t, "TESTFW_CONFORM_PKGS"), sorted(conform); len(want) == 0 || !slices.Equal(got, want) {
		t.Errorf("TESTFW_CONFORM_PKGS = %v\nthe packages with a conform_test.go are %v", got, want)
	}
	for tag, list := range map[string]string{"gograph_invariants": "TESTFW_INVARIANTS_PKGS", "gograph_testpoint": "TESTFW_TESTPOINT_PKGS"} {
		got, want := makeList(t, list), sorted(tagged[tag])
		if len(want) == 0 {
			t.Errorf("no file needs the tag %s: the scan is broken", tag)
		}
		for _, dir := range want {
			if !slices.Contains(got, dir) {
				t.Errorf("%s does not hold %s, whose files need -tags=%s: no target runs them", list, dir, tag)
			}
		}
	}
}

// TestTestfwTargetsAreGated requires the tagged builds to be run by the gates and
// every target of the framework to appear in make help with its layer.
func TestTestfwTargetsAreGated(t *testing.T) {
	testfw.Begin(t)
	makefile := readRepoFile(t, "Makefile")
	if !prereqPresent(ciStages(makefile), "test-fw-invariants") {
		t.Error("CI_STAGES does not hold test-fw-invariants, the only run of the gograph_invariants build")
	}
	for _, gate := range []string{"ci-soak", "ci-nightly"} {
		if !regexp.MustCompile(`(?m)^` + gate + `:[^#]* test-fw-testpoint `).MatchString(makefile) {
			t.Errorf("%s does not run test-fw-testpoint", gate)
		}
	}
	if recipe, _ := makeRecipeFor(makefile, "test-short"); !strings.Contains(recipe, "testfw_seed") {
		t.Errorf("test-short sets no GOGRAPH_TEST_SEED, so its seed is one per package. Recipe:\n%s", recipe)
	}
	out := runTool(t, nil, 0, "make", "-C", repoRoot(t), "help")
	for _, target := range []string{
		"test-fw", "test-fw-soak", "test-fw-nightly", "test-fw-invariants", "test-fw-testpoint", "testfw-beast",
		"testfw-reproduce", "testfw-goldens", "testfw-neo4jdiff", "testfw-clean-kept",
	} {
		if !regexp.MustCompile(`(?m)^\W*(\[1m)?` + target + `\W.*\[layer: \w+\]`).MatchString(out) {
			t.Errorf("make help does not list %s with its layer", target)
		}
	}
}

// runTool runs a program with extra environment and requires its exit status.
func runTool(t *testing.T, env []string, want int, name string, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath(name); err != nil {
		t.Skipf("%s not available: %v", name, err)
	}
	cmd := exec.CommandContext(t.Context(), name, args...) //nolint:gosec // G204: fixed tools on paths this test resolved
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GOGRAPH_TEST_") && !strings.HasPrefix(kv, "TESTFW_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, env...)
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil {
		t.Fatalf("%s %v: %v", name, args, err)
	}
	if got := cmd.ProcessState.ExitCode(); got != want {
		t.Fatalf("%s %v: exit %d, want %d\n%s", name, args, got, want, out)
	}
	return string(out)
}

// recordingGo writes a go command that records its variables and arguments and then
// runs body.
func recordingGo(t *testing.T, dir, body string) (path, calls string) {
	t.Helper()
	path, calls = filepath.Join(dir, "go"), filepath.Join(dir, "calls")
	script := fmt.Sprintf("#!/bin/sh\n{ echo \"seed=$GOGRAPH_TEST_SEED pin=$GOGRAPH_TEST_PIN\"; for a in \"$@\"; do echo \"arg=$a\"; done; } >>'%s'\n%s\n", calls, body)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // G306: the stub must be executable by its owner
		t.Fatal(err)
	}
	return path, calls
}

const reproducePkg = "github.com/FlavioCFOliveira/GoGraph/internal/testfw"

// TestTestfwReproduce requires testfw-reproduce to run the exact words of a
// REPRODUCE line, once per distinct line, to report each outcome, and to run
// nothing of a line that is not the framework's.
func TestTestfwReproduce(t *testing.T) {
	testfw.Begin(t)
	good := `REPRODUCE: GOGRAPH_TEST_SEED=AB:CD GOGRAPH_TEST_PIN='a=b c' go test -count=1 -race -tags=soak -run '^TestX$/^a\.b it'\''s$' ` + reproducePkg
	for _, c := range []struct {
		name, log, stub string
		exit            int
		want            string
		calls           string // the exact record of the stub, "" when it must not run
	}{
		{
			name: "passes", log: "noise\n    x_test.go:3: " + good + "\r\n" + good + "\nNOTE: env\n", stub: "echo ok", exit: 0,
			want:  "PASS: not reproduced\ntestfw-reproduce: 1 lines, 0 failed, 0 not run",
			calls: "seed=AB:CD pin=a=b c\narg=test\narg=-count=1\narg=-race\narg=-tags=soak\narg=-run\narg=^TestX$/^a\\.b it's$\narg=" + reproducePkg + "\n",
		},
		{
			name: "without the race detector", log: "REPRODUCE: GOGRAPH_TEST_SEED=1 go test -count=1 -run '^T$' " + reproducePkg, stub: "echo ok", exit: 0,
			want:  "PASS: not reproduced",
			calls: "seed=1 pin=\narg=test\narg=-count=1\narg=-run\narg=^T$\narg=" + reproducePkg + "\n",
		},
		{name: "fails", log: good, stub: "echo --- FAIL; exit 1", exit: 1, want: "FAIL (exit 1): reproduced", calls: "seed="},
		{name: "selects no test", log: good, stub: "echo 'ok [no tests to run]'", exit: 2, want: "NOT RUN", calls: "seed="},
		{name: "no line", log: "all good\n", exit: 2, want: "0 lines"},
		{name: "another variable", log: "REPRODUCE: PATH=/x GOGRAPH_TEST_SEED=1 go test -count=1 -race -run '^T$' " + reproducePkg, exit: 2, want: "REFUSED"},
		{name: "another command", log: "REPRODUCE: GOGRAPH_TEST_SEED=1 rm -rf -count=1 -race -run '^T$' " + reproducePkg, exit: 2, want: "REFUSED"},
		{name: "another flag", log: "REPRODUCE: GOGRAPH_TEST_SEED=1 go test -count=1 -race -exec=x -run '^T$' " + reproducePkg, exit: 2, want: "REFUSED"},
		{name: "another package", log: "REPRODUCE: GOGRAPH_TEST_SEED=1 go test -count=1 -race -run '^T$' example.com/x", exit: 2, want: "REFUSED"},
		{name: "shell syntax", log: good + "; touch /tmp/x", exit: 2, want: "REFUSED"},
		{name: "unbalanced quote", log: "REPRODUCE: GOGRAPH_TEST_SEED=1 go test -count=1 -race -run '^T$ " + reproducePkg, exit: 2, want: "REFUSED"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := testfw.Begin(t).TempDir()
			stub, calls := recordingGo(t, dir, c.stub)
			log := filepath.Join(dir, "log")
			if err := os.WriteFile(log, []byte(c.log), 0o600); err != nil {
				t.Fatal(err)
			}
			out := runTool(t, []string{"GO=" + stub, "TMPDIR=" + dir}, c.exit, "bash", filepath.Join(repoRoot(t), "scripts", "testfw-reproduce.sh"), log)
			if !strings.Contains(out, c.want) {
				t.Errorf("output lacks %q:\n%s", c.want, out)
			}
			got, err := os.ReadFile(calls) //nolint:gosec // G304: a file of this test's directory
			switch {
			case c.calls == "" && err == nil:
				t.Errorf("a refused line ran:\n%s", got)
			case c.calls != "" && !strings.HasPrefix(string(got), c.calls):
				t.Errorf("the go command received\n%swant\n%s", got, c.calls)
			case c.exit == 0 && string(got) != c.calls:
				t.Errorf("a duplicate line ran twice:\n%s", got)
			}
		})
	}
}

// TestTestfwRunRefusals requires the RAM volume, a valid seed and valid beast
// arguments before anything is built.
func TestTestfwRunRefusals(t *testing.T) {
	testfw.Begin(t)
	for _, c := range []struct {
		name, script string
		args, env    []string
		want         string
	}{
		{"run without TESTFW_RAM", "testfw-run.sh", []string{"n", "1m", "./p"}, nil, "hdiutil attach"},
		{"run with a relative directory", "testfw-run.sh", []string{"n", "1m", "./p"}, []string{"TESTFW_RAM=x"}, "hdiutil attach"},
		{"run with a disk directory", "testfw-run.sh", []string{"n", "1m", "./p"}, []string{"TESTFW_RAM=/usr"}, "hdiutil attach"},
		{"run with a bad seed", "testfw-run.sh", []string{"n", "1m", "./p"}, []string{"GOGRAPH_TEST_SEED=xyz"}, "is not hexadecimal"},
		{"run without packages", "testfw-run.sh", []string{"n", "1m"}, nil, "usage:"},
		{"beast without arguments", "testfw-beast.sh", nil, nil, "usage:"},
		{"beast with N=0", "testfw-beast.sh", nil, []string{"PKG=./p", "RUN=T", "N=0"}, "usage:"},
	} {
		t.Run(c.name, func(t *testing.T) {
			stub, calls := recordingGo(t, testfw.Begin(t).TempDir(), "")
			args := append([]string{filepath.Join(repoRoot(t), "scripts", c.script)}, c.args...)
			if out := runTool(t, append([]string{"GO=" + stub}, c.env...), 2, "bash", args...); !strings.Contains(out, c.want) {
				t.Errorf("output lacks %q:\n%s", c.want, out)
			}
			if _, err := os.Stat(calls); err == nil {
				t.Error("the go command ran")
			}
		})
	}
}
